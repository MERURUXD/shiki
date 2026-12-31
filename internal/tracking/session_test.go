package tracking

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

// TestLoginReplacedDuringRenewalIsKept: a call waiting on another's
// renewal must not renew, or mark expired, a login the user replaced
// meanwhile with a pasted token.
func TestLoginReplacedDuringRenewalIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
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
	release, err := s.turn(ctx, renewKey{u.ID, model.TrackerBangumi})
	if err != nil {
		t.Fatal(err)
	}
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
	release()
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

// TestTurnsAreReclaimed: a key leaves the map with its last holder or
// waiter, so turns asked for entries that came to nothing do not pile up.
func TestTurnsAreReclaimed(t *testing.T) {
	t.Parallel()
	s := New(nil, nil)
	ctx := context.Background()
	release, err := s.turn(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	gave, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.turn(gave, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: %v", err)
	}
	got := make(chan func())
	go func() {
		r, _ := s.turn(ctx, "a")
		got <- r
	}()
	release()
	(<-got)()
	if len(s.turns) != 0 {
		t.Fatalf("turns left: %d", len(s.turns))
	}
}

// TestRenewalWaitEndsWithTheCall: a call waiting for another's renewal
// gives up when it is cancelled rather than outlive it by a tracker call.
func TestRenewalWaitEndsWithTheCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	u, _ := db.CreateUser(ctx, "alice", model.RoleUser, "")
	bgm := NewBangumi(BangumiConfig{ClientID: "c", Secret: "s", RedirectURL: "http://127.0.0.1/cb",
		APIURL: "http://127.0.0.1:1", OAuthURL: "http://127.0.0.1:1/oauth", UA: "shiki-test"})
	s := New(db, nil, bgm)
	due := model.TrackerLogin{Tracker: model.TrackerBangumi, RemoteUser: "fictional_reader", Username: "a",
		AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(time.Minute)}
	if err := db.SaveTrackerLogin(ctx, u.ID, due); err != nil {
		t.Fatal(err)
	}
	if _, err := s.turn(ctx, renewKey{u.ID, model.TrackerBangumi}); err != nil { // never released
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := s.session(cctx, u.ID, bgm); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("session = %v, want the call's deadline", err)
	}
}

type stubRenewTracker struct {
	Tracker
	renewFn func(ctx context.Context, l model.TrackerLogin) (model.TrackerLogin, bool, error)
}

func (s *stubRenewTracker) Info() Info {
	return Info{ID: model.TrackerMyAnimeList, Name: "MyAnimeList"}
}

func (s *stubRenewTracker) Renew(ctx context.Context, l model.TrackerLogin) (model.TrackerLogin, bool, error) {
	return s.renewFn(ctx, l)
}

func TestRenewCancelBeforeRemoteCallSkipsRenewal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	due := model.TrackerLogin{
		Tracker:      model.TrackerMyAnimeList,
		RemoteUser:   "8001",
		Username:     "fictional_reader",
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		ExpiresAt:    time.Now().Add(time.Minute),
	}
	if err := db.SaveTrackerLogin(ctx, u.ID, due); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	tr := &stubRenewTracker{
		renewFn: func(context.Context, model.TrackerLogin) (model.TrackerLogin, bool, error) {
			calls.Add(1)
			return model.TrackerLogin{}, false, errors.New("unexpected renewal")
		},
	}
	svc := New(db, nil, tr)

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.renew(cctx, u.ID, tr, due.AccessToken); !errors.Is(err, context.Canceled) {
		t.Fatalf("renew with canceled ctx = %v, want context.Canceled", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("Renew called %d times, want 0", calls.Load())
	}
}

func TestRenewConcurrentWaiterReusesPersistedTokenAfterLeaderCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	due := model.TrackerLogin{
		Tracker:      model.TrackerMyAnimeList,
		RemoteUser:   "8001",
		Username:     "fictional_reader",
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		ExpiresAt:    time.Now().Add(time.Minute),
	}
	if err := db.SaveTrackerLogin(ctx, u.ID, due); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	tr := &stubRenewTracker{
		renewFn: func(rctx context.Context, _ model.TrackerLogin) (model.TrackerLogin, bool, error) {
			if calls.Add(1) == 1 {
				close(entered)
				<-proceed
			}
			if err := rctx.Err(); err != nil {
				return model.TrackerLogin{}, false, err
			}
			return model.TrackerLogin{
				AccessToken:  "new-access",
				RefreshToken: "new-refresh",
				ExpiresAt:    time.Now().Add(24 * time.Hour),
			}, true, nil
		},
	}
	svc := New(db, nil, tr)

	leaderCtx, cancelLeader := context.WithCancel(ctx)
	leaderErr := make(chan error, 1)
	go func() {
		_, err := svc.renew(leaderCtx, u.ID, tr, due.AccessToken)
		leaderErr <- err
	}()

	<-entered

	waiterRes := make(chan model.TrackerLogin, 1)
	waiterErr := make(chan error, 1)
	go func() {
		l, err := svc.renew(ctx, u.ID, tr, due.AccessToken)
		waiterErr <- err
		waiterRes <- l
	}()

	// Wait until waiter is queued on the turn lock.
	deadline := time.Now().Add(2 * time.Second)
	for {
		svc.mu.Lock()
		tl := svc.turns[renewKey{u.ID, model.TrackerMyAnimeList}]
		queued := tl != nil && tl.users >= 2
		svc.mu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter did not queue on renewKey")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Cancel leader while remote renewal is in flight, then allow renewal to complete.
	cancelLeader()
	close(proceed)

	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}
	if err := <-waiterErr; err != nil {
		t.Fatalf("waiter err = %v, want nil", err)
	}
	got := <-waiterRes
	if got.AccessToken != "new-access" || got.RefreshToken != "new-refresh" {
		t.Fatalf("waiter got login %+v, want new tokens", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("Renew called %d times, want 1", calls.Load())
	}
}

func TestRenewDetachedContextHasBoundedTimeout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	due := model.TrackerLogin{
		Tracker:      model.TrackerMyAnimeList,
		RemoteUser:   "8001",
		Username:     "fictional_reader",
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		ExpiresAt:    time.Now().Add(time.Minute),
	}
	if err := db.SaveTrackerLogin(ctx, u.ID, due); err != nil {
		t.Fatal(err)
	}

	callerCtx, cancelCaller := context.WithCancel(ctx)
	var gotHasDeadline bool
	var gotRemaining time.Duration
	var gotErrAfterCancel error
	tr := &stubRenewTracker{
		renewFn: func(rctx context.Context, _ model.TrackerLogin) (model.TrackerLogin, bool, error) {
			cancelCaller()
			gotErrAfterCancel = rctx.Err()
			dl, ok := rctx.Deadline()
			gotHasDeadline = ok
			if ok {
				gotRemaining = time.Until(dl)
			}
			return model.TrackerLogin{
				AccessToken:  "new-access",
				RefreshToken: "new-refresh",
				ExpiresAt:    time.Now().Add(24 * time.Hour),
			}, true, nil
		},
	}
	svc := New(db, nil, tr)

	if _, err := svc.renew(callerCtx, u.ID, tr, due.AccessToken); !errors.Is(err, context.Canceled) {
		t.Fatalf("renew err = %v, want context.Canceled", err)
	}
	if gotErrAfterCancel != nil {
		t.Fatalf("renewCtx.Err() after caller cancel = %v, want nil", gotErrAfterCancel)
	}
	if !gotHasDeadline || gotRemaining <= 0 || gotRemaining > renewTimeout {
		t.Fatalf("renewCtx deadline ok=%v remaining=%v, want (0, %v]", gotHasDeadline, gotRemaining, renewTimeout)
	}
}
