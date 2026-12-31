package tracking_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/tracking"
	"github.com/MERURUXD/shiki/internal/tracking/trackingtest"
)

func newMALEnv(t *testing.T) (*env, *trackingtest.MyAnimeList) {
	t.Helper()
	e := newEnv(t)
	mal := trackingtest.NewMyAnimeList(t)
	e.svc = tracking.New(e.db, nil, tracking.NewMyAnimeList(mal.Config()))
	return e, mal
}

func (e *env) loginMAL(t *testing.T, mal *trackingtest.MyAnimeList) {
	t.Helper()
	cb := mal.Authorize(t, e.state(t, model.TrackerMyAnimeList).AuthURL)
	st, err := e.svc.Login(e.ctx, e.user, model.TrackerMyAnimeList, cb, "")
	if err != nil || !st.LoggedIn || st.Username != "fictional_reader" || len(st.Scores) != 11 {
		t.Fatalf("login: %+v, %v", st, err)
	}
}

func TestMyAnimeListLoginBindAndUpdate(t *testing.T) {
	t.Parallel()
	e, mal := newMALEnv(t)
	mal.Authorize(t, e.state(t, model.TrackerMyAnimeList).AuthURL)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerMyAnimeList, "http://127.0.0.1:4581/tracker/myanimelist?code=stale", ""); err == nil {
		t.Fatal("a wrong code logged in")
	}
	e.loginMAL(t, mal)

	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerMyAnimeList, 3001, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := mal.Entry(3001)
	if entry.Get("status") != "reading" || entry.Get("num_chapters_read") != "3" || entry.Get("start_date") != "2024-03-02" || entry.Has("finish_date") {
		t.Fatalf("remote entry %v", entry)
	}
	if r.Status != 1 || r.LastChapterRead != 3 || r.TotalChapters != 20 || r.Title != "Kakuu no Tsuki" ||
		r.URL != "https://myanimelist.example/manga/3001" {
		t.Fatalf("record %+v", r)
	}

	eight, rereading := "8", 7
	r, err = e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{Score: &eight, Status: &rereading})
	entry, _ = mal.Entry(3001)
	if err != nil || r.DisplayScore != "8" || r.Status != rereading || entry.Get("score") != "8" ||
		entry.Get("status") != "reading" || entry.Get("is_rereading") != "true" {
		t.Fatalf("rereading: %+v, %v, remote %v", r, err, entry)
	}
	// Finished: no longer rereading, dated today, and the date cannot be
	// cleared there, so the record keeps showing it.
	completed, reading, zero := 2, 1, time.Time{}
	r, err = e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{Status: &completed})
	entry, _ = mal.Entry(3001)
	if err != nil || r.LastChapterRead != 20 || r.FinishedAt.IsZero() || entry.Get("status") != "completed" || entry.Get("is_rereading") != "false" {
		t.Fatalf("finished: %+v, %v, remote %v", r, err, entry)
	}
	finished := r.FinishedAt
	r, err = e.svc.Update(e.ctx, e.user, r.ID, tracking.Patch{Status: &reading, FinishedAt: &zero})
	if err != nil || !r.FinishedAt.Equal(finished) || r.Status != reading {
		t.Fatalf("record differs from the entry: %+v, %v", r, err)
	}

	// Changed on the site; refreshing takes it over.
	mal.PutEntry(3001, url.Values{"status": {"plan_to_read"}, "num_chapters_read": {"12"}, "start_date": {"2024-05"}})
	r, err = e.svc.Refresh(e.ctx, e.user, r.ID)
	if err != nil || r.Status != 6 || r.LastChapterRead != 12 || !r.StartedAt.IsZero() || !r.FinishedAt.IsZero() {
		t.Fatalf("refresh: %+v, %v", r, err)
	}

	// Unbinding succeeds even if the entry is already gone there.
	mal.DeleteEntry(3001)
	if err := e.svc.Unbind(e.ctx, e.user, r.ID, true); err != nil {
		t.Fatal(err)
	}
}

func TestMyAnimeListRenewsRevokedAccess(t *testing.T) {
	t.Parallel()
	e, mal := newMALEnv(t)
	e.loginMAL(t, mal)
	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerMyAnimeList, 3001, nil)
	if err != nil {
		t.Fatal(err)
	}
	mal.RevokeAccess()
	if _, err := e.svc.Refresh(e.ctx, e.user, r.ID); err != nil {
		t.Fatalf("not renewed: %v", err)
	}
	if l, _ := e.db.TrackerLogin(e.ctx, e.user, model.TrackerMyAnimeList); l.AccessToken != "mal-access-2" || l.RefreshToken != "mal-refresh-2" || l.ExpiresAt.IsZero() {
		t.Fatalf("stored login %+v", l)
	}
	// MyAnimeList answers a refresh token it no longer takes with a 401.
	mal.RevokeAccess()
	mal.RevokeRefresh()
	if _, err := e.svc.Refresh(e.ctx, e.user, r.ID); !errors.Is(err, tracking.ErrExpired) {
		t.Fatalf("refresh with a dead login: %v", err)
	}
	if st := e.state(t, model.TrackerMyAnimeList); !st.Expired {
		t.Fatalf("state %+v", st)
	}
}

func TestMyAnimeListSearch(t *testing.T) {
	t.Parallel()
	e, mal := newMALEnv(t)
	search := func(q string) []tracking.SearchResult {
		t.Helper()
		res, err := e.svc.Search(e.ctx, e.user, model.TrackerMyAnimeList, q)
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		return res
	}
	// Without a login, by the original title, novels left out.
	res := search("架空の月")
	if len(res) != 1 || res[0].RemoteID != 3001 || res[0].TotalChapters != 20 || res[0].Score != 7.7 || res[0].StartDate != "2020-04" ||
		res[0].PublishingStatus != "currently publishing" || res[0].CoverURL == "" {
		t.Fatalf("results %+v", res)
	}
	if res := search("id:3001"); len(res) != 1 || res[0].RemoteID != 3001 {
		t.Fatalf("by id %+v", res)
	}
	if res := search("id:9999"); len(res) != 0 {
		t.Fatalf("unknown id %+v", res)
	}
	// Lengths MyAnimeList refuses: too short finds nothing, too long is cut.
	if res := search("架空"); len(res) != 0 {
		t.Fatalf("short query %+v", res)
	}
	search(strings.Repeat("月", 65))
	if got := mal.Queries(); len(got) != 2 || got[1] != strings.Repeat("月", 64) {
		t.Fatalf("queries sent %q", got)
	}
}

type cancelOnReadCloser struct {
	io.ReadCloser
	once   sync.Once
	cancel func()
}

func (c *cancelOnReadCloser) Read(p []byte) (int, error) {
	c.once.Do(c.cancel)
	return c.ReadCloser.Read(p)
}

type cancelOnRenewTransport struct {
	base           http.RoundTripper
	duringBodyRead bool
	once           sync.Once
	mu             sync.Mutex
	cancel         func()
}

func (tr *cancelOnRenewTransport) arm(cancel func()) {
	tr.mu.Lock()
	tr.cancel = cancel
	tr.mu.Unlock()
}

func (tr *cancelOnRenewTransport) trigger() {
	tr.mu.Lock()
	fn := tr.cancel
	tr.mu.Unlock()
	if fn != nil {
		tr.once.Do(fn)
	}
}

func (tr *cancelOnRenewTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := tr.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if req.Method == http.MethodPost && req.URL.Path == "/oauth2/token" {
		if tr.duringBodyRead {
			resp.Body = &cancelOnReadCloser{ReadCloser: resp.Body, cancel: tr.trigger}
		} else {
			tr.trigger()
		}
	}
	return resp, nil
}

func TestMyAnimeListRenewPersistsTokenAfterCallerCancel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		duringBodyRead bool
	}{
		{name: "after_token_response", duringBodyRead: false},
		{name: "during_body_read", duringBodyRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			mal := trackingtest.NewMyAnimeList(t)
			tr := &cancelOnRenewTransport{
				base:           http.DefaultTransport,
				duringBodyRead: tc.duringBodyRead,
			}
			cfg := mal.Config()
			cfg.HTTP = &http.Client{Transport: tr, Timeout: 30 * time.Second}
			e.svc = tracking.New(e.db, nil, tracking.NewMyAnimeList(cfg))

			e.loginMAL(t, mal)
			r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerMyAnimeList, 3001, nil)
			if err != nil {
				t.Fatal(err)
			}
			before, err := e.db.TrackerLogin(e.ctx, e.user, model.TrackerMyAnimeList)
			if err != nil {
				t.Fatal(err)
			}

			mal.RevokeAccess()
			reqCtx, cancel := context.WithCancel(e.ctx)
			defer cancel()
			tr.arm(cancel)

			if _, err := e.svc.Refresh(reqCtx, e.user, r.ID); !errors.Is(err, context.Canceled) {
				t.Fatalf("first refresh = %v, want context.Canceled", err)
			}

			after, err := e.db.TrackerLogin(e.ctx, e.user, model.TrackerMyAnimeList)
			if err != nil {
				t.Fatal(err)
			}
			if after.RefreshToken == before.RefreshToken || after.RefreshToken != "mal-refresh-2" ||
				after.AccessToken != "mal-access-2" || after.Expired {
				t.Fatalf("stored login after cancel = %+v, before = %+v", after, before)
			}

			// A subsequent healthy call must succeed and not hit ErrExpired.
			if _, err := e.svc.Refresh(e.ctx, e.user, r.ID); err != nil {
				t.Fatalf("subsequent healthy refresh failed: %v", err)
			}
			if st := e.state(t, model.TrackerMyAnimeList); st.Expired {
				t.Fatalf("state after healthy refresh = %+v, want Expired=false", st)
			}
		})
	}
}

func TestMyAnimeListRenewMarksExpiredAfterCallerCancel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	mal := trackingtest.NewMyAnimeList(t)
	tr := &cancelOnRenewTransport{base: http.DefaultTransport}
	cfg := mal.Config()
	cfg.HTTP = &http.Client{Transport: tr, Timeout: 30 * time.Second}
	e.svc = tracking.New(e.db, nil, tracking.NewMyAnimeList(cfg))

	var notified atomic.Int32
	e.svc.OnLoginChange(func(uid model.UserID) {
		if uid == e.user {
			notified.Add(1)
		}
	})

	e.loginMAL(t, mal)
	r, err := e.svc.Bind(e.ctx, e.user, e.manga, model.TrackerMyAnimeList, 3001, nil)
	if err != nil {
		t.Fatal(err)
	}
	notified.Store(0)

	mal.RevokeAccess()
	mal.RevokeRefresh()
	reqCtx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	tr.arm(cancel)

	if _, err := e.svc.Refresh(reqCtx, e.user, r.ID); !errors.Is(err, tracking.ErrExpired) {
		t.Fatalf("refresh with revoked refresh token = %v, want ErrExpired", err)
	}
	stored, err := e.db.TrackerLogin(e.ctx, e.user, model.TrackerMyAnimeList)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.Expired {
		t.Fatalf("stored login = %+v, want Expired=true", stored)
	}
	if notified.Load() == 0 {
		t.Fatal("OnLoginChange was not notified after marking login expired")
	}
}
