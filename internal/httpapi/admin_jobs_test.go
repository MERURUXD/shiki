package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/localcomic"
	"github.com/MERURUXD/shiki/internal/model"
)

func collectJobEventsUntilDone(t *testing.T, stream <-chan api.Event, jobID string) []api.Job {
	t.Helper()
	var got []api.Job
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-stream:
			if !ok {
				t.Fatalf("SSE stream closed before job %s finished (got %+v)", jobID, got)
			}
			if ev.Type != api.EventJob || ev.Job == nil || ev.Job.ID != jobID {
				continue
			}
			got = append(got, *ev.Job)
			if ev.Job.State != api.JobRunning {
				return got
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE job %s events (got %+v)", jobID, got)
		}
	}
}

func collectJobEventsBeforeMarker(t *testing.T, s *server, uid model.UserID, stream <-chan api.Event) []api.Job {
	t.Helper()
	const marker = "test-admin-jobs-marker"
	s.bus.Publish(uid, api.Event{Type: marker})
	var got []api.Job
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-stream:
			if !ok {
				t.Fatalf("SSE stream closed before marker for user %d", uid)
			}
			if ev.Type == marker {
				return got
			}
			if ev.Type == api.EventJob && ev.Job != nil {
				got = append(got, *ev.Job)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for marker event for user %d", uid)
		}
	}
}

func setupTwoAdminsAndReader(t *testing.T, e *env) (admin1Tok, admin2Tok, readerTok string, readerUID model.UserID) {
	t.Helper()
	admin1Tok = e.setupAdmin().AccessToken
	e.want(http.StatusCreated, "POST", "/api/v1/users", admin1Tok, api.CreateUserRequest{
		Name: "admin2", Password: "admin2-pass", Role: string(model.RoleAdmin),
	}, nil)
	admin2Tok = e.login("admin2", "admin2-pass").AccessToken
	var reader api.User
	e.want(http.StatusCreated, "POST", "/api/v1/users", admin1Tok, api.CreateUserRequest{
		Name: "reader", Password: "reader-pass", Role: string(model.RoleUser),
	}, &reader)
	readerTok = e.login("reader", "reader-pass").AccessToken
	return admin1Tok, admin2Tok, readerTok, model.UserID(reader.ID)
}

func TestSharedAdminMaintenanceJobsDownloadsVerify(t *testing.T) {
	t.Parallel()
	e, dlDir := newDownloadsEnv(t)
	admin1, admin2, reader, readerUID := setupTwoAdminsAndReader(t, e)

	_, chs := e.seedManga("Synthetic Verify Manga", 1)
	seedFinishedDownload(t, e.db, dlDir, chs[0], "verify-ch0.cbz")

	verifySharedAdminMaintenanceJob(t, e, admin1, admin2, reader, readerUID,
		"POST", "/api/v1/downloads/verify", struct{}{}, jobDownloadsVerify)
}

func TestSharedAdminMaintenanceJobsLocalScan(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	rootPath := filepath.Join(t.TempDir(), "SyntheticLocalShelf")
	chapterDir := filepath.Join(rootPath, "SyntheticBook", "Ch01")
	if err := os.MkdirAll(chapterDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chapterDir, "1.png"), testLocalPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}

	var lc *localcomic.Manager
	e := newEnv(t, func(cfg *Config) {
		var err error
		lc, err = localcomic.Open(cfg.DB, dataDir, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		cfg.LocalComics = lc
	})
	admin1, admin2, reader, readerUID := setupTwoAdminsAndReader(t, e)

	var root api.LocalRoot
	e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &root)

	verifySharedAdminMaintenanceJob(t, e, admin1, admin2, reader, readerUID,
		"POST", "/api/v1/local/roots/"+root.ID+"/scan", nil, jobLocalScan)
}

func verifySharedAdminMaintenanceJob(
	t *testing.T,
	e *env,
	admin1, admin2, reader string,
	readerUID model.UserID,
	method, path string,
	body any,
	wantKind string,
) {
	t.Helper()

	admin1Events := e.sse(admin1)
	admin2Events := e.sse(admin2)
	readerEvents := e.sse(reader)

	// Hold the first Running notification right after forwarding it so the job
	// stays Running deterministically while we assert conflict and visibility.
	origOnChange := e.s.jobs.OnChange
	started := make(chan string, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	var blocked atomic.Bool
	e.s.jobs.OnChange = func(j jobs.Job) {
		origOnChange(j)
		if j.Kind == wantKind && j.State == jobs.Running && blocked.CompareAndSwap(false, true) {
			started <- j.ID
			<-release
		}
	}

	type startRes struct {
		status int
		job    api.Job
	}
	firstDone := make(chan startRes, 1)
	go func() {
		var job api.Job
		status := e.call(method, path, admin1, body, &job)
		firstDone <- startRes{status: status, job: job}
	}()

	var jobID string
	select {
	case jobID = <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("job %s did not start", wantKind)
	}

	// While running, both admin1 and admin2 must receive 409 Conflict.
	var err1, err2 api.Error
	e.want(http.StatusConflict, method, path, admin1, body, &err1)
	if err1.Code != api.CodeConflict {
		t.Fatalf("admin1 concurrent trigger error = %+v, want conflict", err1)
	}
	e.want(http.StatusConflict, method, path, admin2, body, &err2)
	if err2.Code != api.CodeConflict {
		t.Fatalf("admin2 concurrent trigger error = %+v, want conflict", err2)
	}

	// Both admins can inspect the running job via GET /api/v1/jobs and GET /api/v1/jobs/{id}.
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"admin1", admin1},
		{"admin2", admin2},
	} {
		var listed []api.Job
		e.want(http.StatusOK, "GET", "/api/v1/jobs", tc.token, nil, &listed)
		var found bool
		for _, j := range listed {
			if j.ID == jobID {
				found = true
				if !j.Shared || j.Kind != wantKind {
					t.Fatalf("%s GET /api/v1/jobs entry = %+v, want shared %s", tc.name, j, wantKind)
				}
			}
		}
		if !found {
			t.Fatalf("%s GET /api/v1/jobs = %+v, missing job %s", tc.name, listed, jobID)
		}
		var got api.Job
		e.want(http.StatusOK, "GET", "/api/v1/jobs/"+jobID, tc.token, nil, &got)
		if !got.Shared || got.Kind != wantKind {
			t.Fatalf("%s GET /api/v1/jobs/%s = %+v, want shared %s", tc.name, jobID, got, wantKind)
		}
	}

	// Ordinary user must not see the job in list or by ID.
	var readerList []api.Job
	e.want(http.StatusOK, "GET", "/api/v1/jobs", reader, nil, &readerList)
	for _, j := range readerList {
		if j.ID == jobID || j.Kind == wantKind {
			t.Fatalf("reader GET /api/v1/jobs leaked admin job: %+v", j)
		}
	}
	e.want(http.StatusNotFound, "GET", "/api/v1/jobs/"+jobID, reader, nil, nil)

	// Release the held job so admin1's POST completes and the background job finishes.
	unblock()

	select {
	case res := <-firstDone:
		if res.status != http.StatusAccepted {
			t.Fatalf("admin1 start status = %d, want 202", res.status)
		}
		if res.job.ID != jobID || !res.job.Shared || res.job.Kind != wantKind {
			t.Fatalf("admin1 start job = %+v, want id=%s shared=true kind=%s", res.job, jobID, wantKind)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("admin1 start request did not return")
	}

	// Both admins receive SSE EventJob (running and terminal states).
	for _, tc := range []struct {
		name   string
		events <-chan api.Event
	}{
		{"admin1", admin1Events},
		{"admin2", admin2Events},
	} {
		evs := collectJobEventsUntilDone(t, tc.events, jobID)
		if len(evs) < 2 || evs[0].State != api.JobRunning || evs[len(evs)-1].State != api.JobSucceeded {
			t.Fatalf("%s SSE job events = %+v, want running..succeeded", tc.name, evs)
		}
		for _, ev := range evs {
			if !ev.Shared {
				t.Fatalf("%s SSE job event = %+v, want shared=true", tc.name, ev)
			}
		}
	}

	// Ordinary user receives zero EventJob frames for the admin maintenance job.
	if leaked := collectJobEventsBeforeMarker(t, e.s, readerUID, readerEvents); len(leaked) != 0 {
		t.Fatalf("reader SSE received admin job events: %+v", leaked)
	}

	// After completion, admin2 can start a new run cleanly.
	var next api.Job
	e.want(http.StatusAccepted, method, path, admin2, body, &next)
	if !next.Shared || next.Kind != wantKind {
		t.Fatalf("admin2 post-completion start = %+v, want shared %s", next, wantKind)
	}
	collectJobEventsUntilDone(t, admin1Events, next.ID)
	collectJobEventsUntilDone(t, admin2Events, next.ID)
}
