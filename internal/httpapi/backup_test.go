package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
)

// fictionalBackup has one manga on a source no plugin serves.
func fictionalBackup() []byte {
	b := &mihon.Backup{
		Categories: []mihon.Category{{Name: "收藏", Order: 0}},
		Sources:    []mihon.Source{{Name: "虚构源", SourceID: 1234567}},
		Manga: []mihon.Manga{{
			Source: 1234567, URL: "/comic/fake", Title: "虚构漫画", Favorite: true, DateAdded: 1_700_000_000_000,
			Categories: []int64{0},
			Chapters: []mihon.Chapter{
				{URL: "/comic/fake/1", Name: "第1话", Read: true, ChapterNumber: 1, SourceOrder: 1},
				{URL: "/comic/fake/2", Name: "第2话", LastPageRead: 4, ChapterNumber: 2, SourceOrder: 0},
			},
			History: []mihon.History{{URL: "/comic/fake/1", LastRead: 1_700_000_100_000}},
		}},
	}
	var buf bytes.Buffer
	if err := mihon.Encode(&buf, b); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func (e *env) post(path, token string, body []byte) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.url+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func decode[T any](t *testing.T, r io.Reader) T {
	t.Helper()
	var v T
	if err := json.NewDecoder(r).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// sse subscribes to the user's events and returns a channel of them. The
// stream ends with the test.
func (e *env) sse(token string) <-chan api.Event {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", e.url+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		e.t.Fatalf("events: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || sc.Text() != ": ok" {
		e.t.Fatalf("stream did not open: %q", sc.Text())
	}
	out := make(chan api.Event, 64)
	go func() {
		defer close(out)
		var name string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				var ev api.Event
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil && ev.Type == name {
					out <- ev
				}
			}
		}
	}()
	e.t.Cleanup(func() { cancel(); resp.Body.Close() })
	return out
}

func TestBackupImportAndExport(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	file := fictionalBackup()

	resp := e.post("/api/v1/backup/validate", reader, file)
	v := decode[api.BackupValidation](t, resp.Body)
	if resp.StatusCode != 200 || len(v.MissingSources) != 1 || v.MissingSources[0].MihonID != 1234567 || v.MissingSources[0].Name != "虚构源" {
		t.Fatalf("validate: %d %+v", resp.StatusCode, v)
	}

	events := e.sse(reader)
	adminEvents := e.sse(admin)
	resp = e.post("/api/v1/backup/import", reader, file)
	job := decode[api.Job](t, resp.Body)
	if resp.StatusCode != 202 || job.Kind != "backup.import" || job.ID == "" {
		t.Fatalf("import: %d %+v", resp.StatusCode, job)
	}

	var final api.Job
	timeout := time.After(10 * time.Second)
	for final.State == "" || final.State == api.JobRunning {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event stream ended")
			}
			if ev.Job != nil && ev.Job.ID == job.ID {
				final = *ev.Job
			}
		case <-timeout:
			t.Fatal("no job completion event")
		}
	}
	if final.State != api.JobSucceeded {
		t.Fatalf("job = %+v", final)
	}
	var res api.ImportResult
	if err := json.Unmarshal(final.Result, &res); err != nil || res.Manga != 1 || res.Chapters != 2 || len(res.Failed) != 0 {
		t.Fatalf("result = %s (%v)", final.Result, err)
	}
	select {
	case ev := <-adminEvents:
		t.Fatalf("admin received reader's event: %+v", ev)
	default:
	}

	var got api.Job
	e.want(200, "GET", "/api/v1/jobs/"+job.ID, reader, nil, &got)
	if got.State != api.JobSucceeded {
		t.Fatalf("job = %+v", got)
	}
	e.want(404, "GET", "/api/v1/jobs/"+job.ID, admin, nil, nil)
	var list []api.Job
	e.want(200, "GET", "/api/v1/jobs", admin, nil, &list)
	if len(list) != 0 {
		t.Fatalf("admin jobs = %+v", list)
	}

	var lib api.Library
	e.want(200, "GET", "/api/v1/library", reader, nil, &lib)
	if len(lib.Entries) != 1 || lib.Entries[0].UnreadCount != 1 || len(lib.Entries[0].Categories) != 1 {
		t.Fatalf("library after import = %+v", lib)
	}

	// Export round-trips the user's data, not anyone else's.
	req, _ := http.NewRequest("GET", e.url+"/api/v1/backup/export", nil)
	req.Header.Set("Authorization", "Bearer "+reader)
	er, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer er.Body.Close()
	if er.StatusCode != 200 || !strings.Contains(er.Header.Get("Content-Disposition"), ".tachibk") || er.Header.Get("X-Shiki-Skipped") != "0" {
		t.Fatalf("export: %d %v", er.StatusCode, er.Header)
	}
	out, err := mihon.Decode(er.Body, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Manga) != 1 || out.Manga[0].Source != 1234567 || out.Manga[0].Title != "虚构漫画" || len(out.Categories) != 4 {
		t.Fatalf("exported = %+v", out)
	}
	read := map[string]bool{}
	for _, c := range out.Manga[0].Chapters {
		read[c.URL] = c.Read
	}
	if !read["/comic/fake/1"] || read["/comic/fake/2"] {
		t.Fatalf("exported read flags = %v", read)
	}
}

func TestBackupValidateReportsMetaAccounts(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	tok := e.setupAdmin().AccessToken
	backupWith := func(metas ...map[string]string) []byte {
		m := mihon.Manga{Source: 42, URL: "/comic/甲", Title: "甲", Favorite: true}
		for i, meta := range metas {
			url := "/comic/甲/" + strconv.Itoa(i)
			m.Chapters = append(m.Chapters, mihon.Chapter{URL: url, Name: url, Meta: meta})
		}
		var buf bytes.Buffer
		if err := mihon.Encode(&buf, &mihon.Backup{Manga: []mihon.Manga{m}}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	var v api.BackupValidation
	resp := e.post("/api/v1/backup/validate", tok, backupWith(
		map[string]string{"sukimi.pageBookmarks.0": "[2]"},
		map[string]string{"sukimi.pageBookmarks.7": "[5]"},
	))
	if resp.StatusCode != 200 {
		t.Fatalf("validate: %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(v.MetaAccounts, []int64{0, 7}) {
		t.Fatalf("metaAccounts = %v", v.MetaAccounts)
	}

	// No numbered bookmarks: no account is offered, and nothing suggests a
	// bad login.
	resp = e.post("/api/v1/backup/validate", tok, backupWith(map[string]string{"reader.mode": "rtl"}))
	if resp.StatusCode != 200 {
		t.Fatalf("validate without accounts: %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if v.MetaAccounts == nil || len(v.MetaAccounts) != 0 {
		t.Fatalf("metaAccounts = %v, want an empty list", v.MetaAccounts)
	}

	events := e.sse(tok)
	wait := func(id string) api.Job {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					t.Fatal("event stream ended")
				}
				if ev.Job != nil && ev.Job.ID == id && ev.Job.State != api.JobRunning {
					return *ev.Job
				}
			case <-timeout:
				t.Fatal("no job completion event for", id)
			}
		}
	}

	// Naming one of the offered accounts still imports, without a warning.
	resp = e.post("/api/v1/backup/import?"+api.ImportMetaAccountParam+"=7", tok, backupWith(
		map[string]string{"sukimi.pageBookmarks.0": "[2]"},
		map[string]string{"sukimi.pageBookmarks.7": "[5]"},
	))
	if resp.StatusCode != 202 {
		t.Fatalf("import as 7: %d", resp.StatusCode)
	}
	j := decode[api.Job](t, resp.Body)
	final := wait(j.ID)
	if final.State != api.JobSucceeded {
		t.Fatalf("job = %+v", final)
	}
	var res api.ImportResult
	if err := json.Unmarshal(final.Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.MetaAccountWarning != "" || res.Manga != 1 {
		t.Fatalf("result = %s", final.Result)
	}

	// Naming an account the numbered keys do not have still succeeds, with
	// an explicit warning rather than a rejection.
	resp = e.post("/api/v1/backup/import?"+api.ImportMetaAccountParam+"=9", tok, backupWith(
		map[string]string{"sukimi.pageBookmarks.0": "[2]"},
		map[string]string{"sukimi.pageBookmarks.7": "[5]"},
	))
	if resp.StatusCode != 202 {
		t.Fatalf("import as 9: %d", resp.StatusCode)
	}
	j = decode[api.Job](t, resp.Body)
	final = wait(j.ID)
	if final.State != api.JobSucceeded || final.Error != "" {
		t.Fatalf("job = %+v", final)
	}
	res = api.ImportResult{}
	if err := json.Unmarshal(final.Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.MetaAccountWarning == "" || res.Manga != 1 || len(res.Failed) != 0 {
		t.Fatalf("result = %s", final.Result)
	}
}

func TestBackupRejectsBadUploads(t *testing.T) {
	e := newEnv(t, nil)
	tok := e.setupAdmin().AccessToken
	for _, path := range []string{"/api/v1/backup/validate", "/api/v1/backup/import"} {
		if resp := e.post(path, tok, nil); resp.StatusCode != 400 {
			t.Fatalf("%s empty: %d", path, resp.StatusCode)
		}
		if resp := e.post(path, tok, []byte("not a backup")); resp.StatusCode != 400 {
			t.Fatalf("%s garbage: %d", path, resp.StatusCode)
		}
	}
	for _, v := range []string{"-1", "x", "1.5"} {
		if resp := e.post("/api/v1/backup/import?"+api.ImportMetaAccountParam+"="+v, tok, fictionalBackup()); resp.StatusCode != 400 {
			t.Fatalf("account %q: %d", v, resp.StatusCode)
		}
	}

	old := maxBackupUpload
	maxBackupUpload = 64
	defer func() { maxBackupUpload = old }()
	if resp := e.post("/api/v1/backup/import", tok, fictionalBackup()); resp.StatusCode != 413 {
		t.Fatalf("oversized upload: %d", resp.StatusCode)
	}
	maxBackupUpload = old

	oldMemory := maxBackupMemory
	maxBackupMemory = 16
	defer func() { maxBackupMemory = oldMemory }()
	if resp := e.post("/api/v1/backup/validate", tok, fictionalBackup()); resp.StatusCode != 413 {
		t.Fatalf("oversized decoded backup: %d", resp.StatusCode)
	}
	var list []api.Job
	e.want(200, "GET", "/api/v1/jobs", tok, nil, &list)
	if len(list) != 0 {
		t.Fatalf("rejected uploads started jobs: %+v", list)
	}
}

func TestEmptyLibraryBackupRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	tok := e.setupAdmin().AccessToken
	req, err := http.NewRequest("GET", e.url+"/api/v1/backup/export", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || len(data) == 0 {
		t.Fatalf("empty library export: %d, %d bytes, %v", resp.StatusCode, len(data), err)
	}
	if resp := e.post("/api/v1/backup/validate", tok, data); resp.StatusCode != 200 {
		t.Fatalf("empty library validation: %d", resp.StatusCode)
	}
	if resp := e.post("/api/v1/backup/import", tok, data); resp.StatusCode != 202 {
		t.Fatalf("empty library import: %d", resp.StatusCode)
	}
}

func TestBackupExportRejectsOversizedLibrary(t *testing.T) {
	e := newEnv(t, nil)
	tok := e.setupAdmin().AccessToken
	manga, _ := e.seedManga("budget", 1)
	e.want(204, "PUT", "/api/v1/library/"+strconv.FormatInt(manga, 10), tok, nil, nil)
	old := maxBackupExport
	maxBackupExport = 1024
	defer func() { maxBackupExport = old }()
	e.want(413, "GET", "/api/v1/backup/export", tok, nil, nil)
}

// TestBackupsDecodeOneAtATime: a backup waits while another is held, so
// concurrent uploads cannot each take maxBackupMemory, and an import holds
// its backup only until its job ends.
func TestBackupsDecodeOneAtATime(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	tok := e.setupAdmin().AccessToken
	send := func(method, path string, wait time.Duration) (*http.Response, error) {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		t.Cleanup(cancel)
		req, _ := http.NewRequestWithContext(ctx, method, e.url+path, bytes.NewReader(fictionalBackup()))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			t.Cleanup(func() { resp.Body.Close() })
		}
		return resp, err
	}
	post := func(path string, wait time.Duration) (*http.Response, error) { return send("POST", path, wait) }

	e.s.backupSlot <- struct{}{}
	if _, err := post("/api/v1/backup/validate", 200*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("validate while another backup is held: %v, want it to wait", err)
	}
	if _, err := send("GET", "/api/v1/backup/export", 200*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("export while another backup is held: %v, want it to wait", err)
	}
	<-e.s.backupSlot

	resp, err := post("/api/v1/backup/import", 10*time.Second)
	if err != nil || resp.StatusCode != 202 {
		t.Fatalf("import: %v %v", resp, err)
	}
	// The import's job frees the slot when it ends; validate then runs.
	if resp, err := post("/api/v1/backup/validate", 10*time.Second); err != nil || resp.StatusCode != 200 {
		t.Fatalf("validate after import: %v %v", resp, err)
	}

	// Shutting down turns away a request waiting its turn, whose context
	// http.Server.Shutdown leaves alone.
	e.s.backupSlot <- struct{}{}
	defer func() { <-e.s.backupSlot }()
	waiting := make(chan *http.Response, 1)
	go func() {
		resp, _ := post("/api/v1/backup/validate", time.Minute)
		waiting <- resp
	}()
	(&Handler{s: e.s}).CloseStreams()
	select {
	case resp := <-waiting:
		if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("waiting request at shutdown: %v", resp)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown left a request waiting for a backup turn")
	}
}

// TestOneExportPerUser: a user's second export while the first is under
// way is refused, so exports held up in sending cannot pile up.
func TestOneExportPerUser(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin := e.setupAdmin()
	e.s.exporting[model.UserID(admin.User.ID)] = true
	e.want(409, "GET", "/api/v1/backup/export", admin.AccessToken, nil, nil)
	delete(e.s.exporting, model.UserID(admin.User.ID))
	if status := e.call("GET", "/api/v1/backup/export", admin.AccessToken, nil, nil); status != 200 {
		t.Fatalf("export after the first ended: %d", status)
	}
}

func TestEventsNeedAuth(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.want(401, "GET", "/api/v1/events", "", nil, nil)
}

// TestStalledBackupUploadFreesTheSlot: an upload that stops sending must not
// keep the server's one backup slot, which every user's imports and exports
// wait for.
func TestStalledBackupUploadFreesTheSlot(t *testing.T) {
	oldGrace := backupUploadGrace
	backupUploadGrace = 200 * time.Millisecond
	t.Cleanup(func() { backupUploadGrace = oldGrace })
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()

	conn, err := net.Dial("tcp", strings.TrimPrefix(e.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	file := fictionalBackup()
	fmt.Fprintf(conn, "POST /api/v1/backup/validate HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\n"+
		"Content-Length: %d\r\n\r\n%s", reader, len(file), file[:len(file)/2])
	// Wait until the stalled upload holds the slot.
	for i := 0; len(e.s.backupSlot) == 0; i++ {
		if i == 500 {
			t.Fatal("the stalled upload never took the backup slot")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", e.url+"/api/v1/backup/validate", bytes.NewReader(file))
	req.Header.Set("Authorization", "Bearer "+admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("another user's backup behind a stalled upload: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("validate: %d", resp.StatusCode)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	stalled, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to the stalled upload: %v", err)
	}
	stalled.Body.Close()
	if stalled.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled upload: %d, want 408", stalled.StatusCode)
	}
}

// blockingDeadlineWriter blocks on Write until its write deadline is set in
// the past, simulating a stalled TCP client.
type blockingDeadlineWriter struct {
	header      http.Header
	status      int
	expired     chan struct{}
	expiredOnce sync.Once
	writing     chan struct{}
	writingOnce sync.Once
}

func newBlockingDeadlineWriter() *blockingDeadlineWriter {
	return &blockingDeadlineWriter{
		header:  http.Header{},
		status:  http.StatusOK,
		expired: make(chan struct{}),
		writing: make(chan struct{}),
	}
}

func (w *blockingDeadlineWriter) Header() http.Header  { return w.header }
func (w *blockingDeadlineWriter) WriteHeader(code int) { w.status = code }
func (w *blockingDeadlineWriter) Flush()               {}
func (w *blockingDeadlineWriter) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		w.expiredOnce.Do(func() { close(w.expired) })
	}
	return nil
}
func (w *blockingDeadlineWriter) Write(p []byte) (int, error) {
	if w.status != http.StatusOK {
		return len(p), nil
	}
	w.writingOnce.Do(func() { close(w.writing) })
	<-w.expired
	return 0, os.ErrDeadlineExceeded
}

func TestBackupExportGlobalConcurrencyLimit(t *testing.T) {
	oldMax := maxConcurrentExports
	maxConcurrentExports = 2
	t.Cleanup(func() { maxConcurrentExports = oldMax })

	e := newEnv(t, nil)
	admin := e.setupAdmin().AccessToken
	var tokens []string
	tokens = append(tokens, admin)
	for i := 1; i <= 2; i++ {
		name := fmt.Sprintf("reader%d", i)
		pass := fmt.Sprintf("reader-pass-%d", i)
		e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: name, Password: pass, Role: "user"}, nil)
		tokens = append(tokens, e.login(name, pass).AccessToken)
	}

	// Hold 2 concurrent exports in the streaming phase.
	writers := []*blockingDeadlineWriter{newBlockingDeadlineWriter(), newBlockingDeadlineWriter()}
	done := make([]chan struct{}, 2)
	for i := 0; i < 2; i++ {
		done[i] = make(chan struct{})
		go func(idx int) {
			defer close(done[idx])
			req := httptest.NewRequest(http.MethodGet, "/api/v1/backup/export", nil)
			req.Header.Set("Authorization", "Bearer "+tokens[idx])
			e.h.ServeHTTP(writers[idx], req)
		}(i)
		select {
		case <-writers[i].writing:
		case <-time.After(5 * time.Second):
			t.Fatalf("export %d did not reach streaming write", i)
		}
	}

	// A 3rd user must be rejected with 429 and leave no extra temp file.
	var ae api.Error
	e.want(http.StatusTooManyRequests, "GET", "/api/v1/backup/export", tokens[2], nil, &ae)
	if ae.Code != api.CodeTooManyRequests {
		t.Fatalf("error code = %q, want %q", ae.Code, api.CodeTooManyRequests)
	}
	if files, _ := filepath.Glob(filepath.Join(e.s.ExportTempDir, "shiki-export-*.tachibk")); len(files) != 2 {
		t.Fatalf("active temp files = %v, want 2", files)
	}

	// Release the 2 active exports; counters and temp files must return to 0.
	for i := 0; i < 2; i++ {
		writers[i].SetWriteDeadline(time.Unix(1, 0))
		<-done[i]
	}
	e.s.exportMu.Lock()
	activeUsers, activeBytes := len(e.s.exporting), e.s.exportTempBytes
	e.s.exportMu.Unlock()
	if activeUsers != 0 || activeBytes != 0 {
		t.Fatalf("after release: activeUsers=%d activeBytes=%d, want 0, 0", activeUsers, activeBytes)
	}
	if files, _ := filepath.Glob(filepath.Join(e.s.ExportTempDir, "shiki-export-*.tachibk")); len(files) != 0 {
		t.Fatalf("leaked temp files after release: %v", files)
	}

	// Subsequent export succeeds.
	if status := e.call("GET", "/api/v1/backup/export", tokens[2], nil, nil); status != http.StatusOK {
		t.Fatalf("export after release = %d, want 200", status)
	}
}

// Not parallel: it lowers a limit every server in the process shares.
func TestBackupExportGlobalTempBytesLimit(t *testing.T) {
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()

	// Measure one export size synchronously so all defers finish before the next request.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/backup/export", nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	e.h.ServeHTTP(rec, req)
	sample := rec.Body.Bytes()
	if rec.Code != http.StatusOK || len(sample) == 0 {
		t.Fatalf("sample export: %d, %d bytes", rec.Code, len(sample))
	}

	// Set budget to allow 1 export but reject any 2nd concurrent export.
	oldBytes := maxExportTempBytes
	maxExportTempBytes = int64(len(sample)) + 1
	t.Cleanup(func() { maxExportTempBytes = oldBytes })

	w := newBlockingDeadlineWriter()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := httptest.NewRequest(http.MethodGet, "/api/v1/backup/export", nil)
		r.Header.Set("Authorization", "Bearer "+admin)
		e.h.ServeHTTP(w, r)
	}()
	select {
	case <-w.writing:
	case <-time.After(5 * time.Second):
		t.Fatal("first export did not reach streaming write")
	}

	var ae api.Error
	e.want(http.StatusTooManyRequests, "GET", "/api/v1/backup/export", reader, nil, &ae)
	if ae.Code != api.CodeTooManyRequests {
		t.Fatalf("error code = %q, want %q", ae.Code, api.CodeTooManyRequests)
	}
	if files, _ := filepath.Glob(filepath.Join(e.s.ExportTempDir, "shiki-export-*.tachibk")); len(files) != 1 {
		t.Fatalf("temp files after byte-limit rejection = %v, want 1", files)
	}

	w.SetWriteDeadline(time.Unix(1, 0))
	<-done

	e.s.exportMu.Lock()
	activeBytes := e.s.exportTempBytes
	e.s.exportMu.Unlock()
	if activeBytes != 0 {
		t.Fatalf("exportTempBytes after release = %d, want 0", activeBytes)
	}
	if files, _ := filepath.Glob(filepath.Join(e.s.ExportTempDir, "shiki-export-*.tachibk")); len(files) != 0 {
		t.Fatalf("leaked temp files = %v", files)
	}
	if status := e.call("GET", "/api/v1/backup/export", reader, nil, nil); status != http.StatusOK {
		t.Fatalf("reader export after release = %d, want 200", status)
	}
}

func TestBackupExportShutdownInterruptsStreaming(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	tok := e.setupAdmin().AccessToken

	w := newBlockingDeadlineWriter()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := httptest.NewRequest(http.MethodGet, "/api/v1/backup/export", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		e.h.ServeHTTP(w, r)
	}()
	select {
	case <-w.writing:
	case <-time.After(5 * time.Second):
		t.Fatal("export did not reach streaming write")
	}

	e.h.CloseStreams()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("CloseStreams did not interrupt blocked export stream")
	}
	if files, _ := filepath.Glob(filepath.Join(e.s.ExportTempDir, "shiki-export-*.tachibk")); len(files) != 0 {
		t.Fatalf("temp files left after shutdown interruption: %v", files)
	}
	e.s.exportMu.Lock()
	activeUsers, activeBytes := len(e.s.exporting), e.s.exportTempBytes
	e.s.exportMu.Unlock()
	if activeUsers != 0 || activeBytes != 0 {
		t.Fatalf("after shutdown: activeUsers=%d activeBytes=%d, want 0, 0", activeUsers, activeBytes)
	}

	// New export after CloseStreams is turned away with 503.
	e.want(http.StatusServiceUnavailable, "GET", "/api/v1/backup/export", tok, nil, nil)
}
