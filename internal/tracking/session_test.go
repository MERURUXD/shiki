package tracking

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// TestLoginReplacedDuringRenewalIsKept: a call waiting on another's
// renewal must not renew, or mark expired, a login the user replaced
// meanwhile with a pasted token.
func TestLoginReplacedDuringRenewalIsKept(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	u, _ := db.CreateUser(ctx, "alice", model.RoleUser, "")
	// No call should reach Bangumi at all.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	bgm := NewBangumi(BangumiConfig{ClientID: "c", Secret: "s", RedirectURL: "http://127.0.0.1/cb",
		APIURL: srv.URL, OAuthURL: srv.URL + "/oauth", UA: "shiki-test"})
	s := New(db, nil, bgm)
	due := model.TrackerLogin{Tracker: model.TrackerBangumi, RemoteUser: "fictional_reader", Username: "a",
		AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(time.Minute)}
	if err := db.SaveTrackerLogin(ctx, u.ID, due); err != nil {
		t.Fatal(err)
	}

	// Hold the renewal as if another call were renewing.
	mu := &sync.Mutex{}
	s.renews[renewKey{u.ID, model.TrackerBangumi}] = mu
	mu.Lock()
	got := make(chan model.TrackerLogin)
	errs := make(chan error, 1)
	go func() {
		l, err := s.session(ctx, u.ID, bgm)
		errs <- err
		got <- l
	}()
	// Give the call time to read the due login and queue on the lock. If
	// it is slower, it reads the pasted token first and the test still
	// holds, only proving less.
	time.Sleep(50 * time.Millisecond)
	pasted := model.TrackerLogin{Tracker: model.TrackerBangumi, RemoteUser: "fictional_reader", Username: "a",
		AccessToken: "pasted-token"}
	if err := db.SaveTrackerLogin(ctx, u.ID, pasted); err != nil {
		t.Fatal(err)
	}
	mu.Unlock()
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	if l := <-got; l.AccessToken != "pasted-token" {
		t.Fatalf("session used %+v", l)
	}
	if l, _ := db.TrackerLogin(ctx, u.ID, model.TrackerBangumi); l.Expired || l.AccessToken != "pasted-token" {
		t.Fatalf("stored login %+v", l)
	}
	if calls.Load() != 0 {
		t.Fatal("renewed a login that was replaced")
	}
}
