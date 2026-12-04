package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/httpapi"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/store"
)

// apiServer serves the API with the given access token lifetime and
// returns a logged-in admin client of it.
func apiServer(t *testing.T, accessTTL time.Duration) (http.Handler, *client.Client) {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	set, err := settings.Open(context.Background(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := httpapi.New(httpapi.Config{DB: db, Settings: set, SetupToken: "tok", AccessTTL: accessTTL})
	t.Cleanup(h.Close)
	c := client.NewInProcess(h)
	if _, err := c.Setup(context.Background(), "admin", "admin-pass-1", "tok"); err != nil {
		t.Fatal(err)
	}
	return h, c
}

func TestRefreshOnExpiredToken(t *testing.T) {
	h, c := apiServer(t, time.Hour)
	ctx := context.Background()
	s, err := c.Login(ctx, "admin", "admin-pass-1")
	if err != nil {
		t.Fatal(err)
	}

	// A client resumed with a dead access token recovers through the
	// refresh token and reports the new session.
	r := client.NewInProcess(h)
	var saved []api.Session
	r.OnSession = func(s api.Session) { saved = append(saved, s) }
	r.SetSession(api.Session{AccessToken: "shk_a_dead", RefreshToken: s.RefreshToken, ExpiresIn: 3600})
	if me, err := r.Me(ctx); err != nil || me.Name != "admin" {
		t.Fatalf("me = %+v, %v", me, err)
	}
	if len(saved) != 1 || saved[0].RefreshToken == s.RefreshToken {
		t.Fatalf("sessions reported: %+v", saved)
	}
}

// TestRefreshReplyLost: a refresh the server carried out but whose reply
// never arrived leaves the user signed in; the next call refreshes again
// with the token the client still holds.
func TestRefreshReplyLost(t *testing.T) {
	h, c := apiServer(t, time.Hour)
	ctx := context.Background()
	s, err := c.Login(ctx, "admin", "admin-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	var dropped atomic.Bool
	lossy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/refresh" && dropped.CompareAndSwap(false, true) {
			h.ServeHTTP(httptest.NewRecorder(), r)
			http.Error(w, "connection reset", http.StatusBadGateway)
			return
		}
		h.ServeHTTP(w, r)
	})
	r := client.NewInProcess(lossy)
	var saved []api.Session
	r.OnSession = func(s api.Session) { saved = append(saved, s) }
	r.SetSession(api.Session{AccessToken: "shk_a_dead", RefreshToken: s.RefreshToken, ExpiresIn: 3600})
	if _, err := r.Me(ctx); err == nil {
		t.Fatal("call succeeded through a lost refresh reply")
	}
	if len(saved) != 0 {
		t.Fatalf("session reported from a lost reply: %+v", saved)
	}
	if me, err := r.Me(ctx); err != nil || me.Name != "admin" {
		t.Fatalf("after the lost reply: %+v, %v", me, err)
	}
	if len(saved) != 1 || saved[0].RefreshToken == s.RefreshToken {
		t.Fatalf("sessions reported: %+v", saved)
	}
}

func TestResumeFromRefreshTokenOnly(t *testing.T) {
	h, c := apiServer(t, time.Hour)
	s, err := c.Login(context.Background(), "admin", "admin-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	r := client.NewInProcess(h)
	r.SetSession(api.Session{RefreshToken: s.RefreshToken})
	if _, err := r.Me(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestConcurrentRefresh checks that callers racing on a rejected token
// rotate the session once and all succeed.
func TestConcurrentRefresh(t *testing.T) {
	h, c := apiServer(t, time.Hour)
	s, err := c.Login(context.Background(), "admin", "admin-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	r := client.NewInProcess(h)
	var sessions atomic.Int32
	r.OnSession = func(api.Session) { sessions.Add(1) }
	r.SetSession(api.Session{AccessToken: "shk_a_dead", RefreshToken: s.RefreshToken, ExpiresIn: 3600})
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			if _, err := r.Me(context.Background()); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n := sessions.Load(); n != 1 {
		t.Fatalf("%d refreshes, want 1", n)
	}
}

// TestRefreshWaitIsCancellable: a caller waiting on a refresh returns
// when its own context ends, whether it started the refresh or joined
// one, and the refresh still lands once for the caller that stayed.
func TestRefreshWaitIsCancellable(t *testing.T) {
	for _, initiatorLeaves := range []bool{false, true} {
		h, c := apiServer(t, time.Hour)
		s, err := c.Login(context.Background(), "admin", "admin-pass-1")
		if err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		var refreshes atomic.Int32
		slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/auth/refresh" {
				if refreshes.Add(1) == 1 {
					close(entered)
				}
				<-release
			}
			h.ServeHTTP(w, r)
		})
		r := client.NewInProcess(slow)
		var sessions atomic.Int32
		r.OnSession = func(api.Session) { sessions.Add(1) }
		r.SetSession(api.Session{RefreshToken: s.RefreshToken})

		ctx, cancel := context.WithCancel(context.Background())
		leaving, staying := ctx, context.Background()
		if !initiatorLeaves {
			leaving, staying = staying, leaving
		}
		first, second := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := r.Me(leaving)
			first <- err
		}()
		<-entered
		go func() {
			_, err := r.Me(staying)
			second <- err
		}()
		left, stayed := first, second
		if !initiatorLeaves {
			left, stayed = second, first
		}
		cancel()
		select {
		case err := <-left:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("initiator leaves=%v: cancelled caller got %v", initiatorLeaves, err)
			}
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatalf("initiator leaves=%v: cancelled caller kept waiting for the refresh", initiatorLeaves)
		}
		close(release)
		if err := <-stayed; err != nil {
			t.Fatalf("initiator leaves=%v: %v", initiatorLeaves, err)
		}
		if n, m := refreshes.Load(), sessions.Load(); n != 1 || m != 1 {
			t.Fatalf("initiator leaves=%v: %d refresh requests, %d sessions; want 1 each", initiatorLeaves, n, m)
		}
	}
}

// TestProactiveRefresh checks that a token close to expiry is replaced
// before it is used. The token is still good on the server, so only a
// refresh ahead of expiry can replace it.
func TestProactiveRefresh(t *testing.T) {
	_, c := apiServer(t, time.Hour)
	var sessions atomic.Int32
	c.OnSession = func(api.Session) { sessions.Add(1) }
	ahead := time.Hour - 29*time.Second // inside the 30 s margin
	client.SetClock(c, func() time.Time { return time.Now().Add(ahead) })
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sessions.Load() != 1 {
		t.Fatalf("%d refreshes, want 1", sessions.Load())
	}
}

func TestHealthNeedsNoSession(t *testing.T) {
	h, _ := apiServer(t, time.Hour)
	if err := client.NewInProcess(h).Health(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestFailedRefreshReportsUnauthorized(t *testing.T) {
	h, _ := apiServer(t, time.Hour)
	r := client.NewInProcess(h)
	r.SetSession(api.Session{RefreshToken: "shk_r_unknown"})
	if _, err := r.Me(context.Background()); !client.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("got %v", err)
	}
}

func TestEventsEndWithContext(t *testing.T) {
	_, c := apiServer(t, time.Hour)
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	events, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case _, ok := <-events:
		if ok {
			t.Fatal("unexpected event")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("event stream outlived its context")
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Fatalf("%d goroutines left behind", n-before)
	}
}

func TestInProcessCancelledRequest(t *testing.T) {
	_, c := apiServer(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Me(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}
