package client_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/httpapi"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

// apiServer serves the API with the given access token lifetime and
// returns a logged-in admin client of it.
func apiServer(t *testing.T, accessTTL time.Duration) (http.Handler, *client.Client) {
	t.Helper()
	db := storetest.Open(t)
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
	t.Parallel()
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
	t.Parallel()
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
	_, err = r.Me(ctx)
	if err == nil {
		t.Fatal("call succeeded through a lost refresh reply")
	}
	if client.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("lost refresh reply reported unauthorized: %v", err)
	}
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Status != http.StatusBadGateway || ce.Code != api.CodeUpstream {
		t.Fatalf("got %v, want 502 %s", err, api.CodeUpstream)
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	h, _ := apiServer(t, time.Hour)
	if err := client.NewInProcess(h).Health(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestFailedRefreshReportsUnauthorized(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	_, c := apiServer(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Me(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func callAuthPath(ctx context.Context, c *client.Client, stream bool) error {
	if stream {
		resp, err := c.Open(ctx, "/api/v1/me", "")
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.Body.Close()
	}
	_, err := c.Me(ctx)
	return err
}

// TestRefreshOn401WaitIsCancellable checks that cancelling while waiting on a
// 401-triggered refresh returns context.Canceled (never unauthorized) on both
// call and streamWith paths, while the background refresh still finishes and
// persists the rotated session once.
func TestRefreshOn401WaitIsCancellable(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		name := "call"
		if stream {
			name = "streamWith"
		}
		t.Run(name, func(t *testing.T) {
			h, c := apiServer(t, time.Hour)
			s, err := c.Login(context.Background(), "admin", "admin-pass-1")
			if err != nil {
				t.Fatal(err)
			}

			entered, release, refreshDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(func() {
				unblock()
				select {
				case <-entered:
					<-refreshDone
				default:
				}
			})

			var refreshes atomic.Int32
			slow := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/api/v1/auth/refresh" {
					if refreshes.Add(1) == 1 {
						defer close(refreshDone)
						close(entered)
					}
					<-release
				}
				h.ServeHTTP(w, req)
			})

			r := client.NewInProcess(slow)
			savedCh := make(chan api.Session, 2)
			var sessions atomic.Int32
			r.OnSession = func(next api.Session) {
				sessions.Add(1)
				savedCh <- next
			}
			r.SetSession(api.Session{AccessToken: "shk_a_dead", RefreshToken: s.RefreshToken, ExpiresIn: 3600})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- callAuthPath(ctx, r, stream)
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("refresh request never started")
			}

			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want context.Canceled", err)
				}
				if client.IsCode(err, api.CodeUnauthorized) {
					t.Fatalf("cancelled 401 refresh reported unauthorized: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled caller kept waiting for 401-triggered refresh")
			}

			unblock()
			var rotated api.Session
			select {
			case rotated = <-savedCh:
			case <-time.After(5 * time.Second):
				t.Fatal("background refresh did not persist rotated session")
			}
			if rotated.RefreshToken == "" || rotated.RefreshToken == s.RefreshToken {
				t.Fatalf("unexpected rotated session: %+v", rotated)
			}

			if err := callAuthPath(context.Background(), r, stream); err != nil {
				t.Fatalf("subsequent call after background rotation failed: %v", err)
			}
			if n, m := refreshes.Load(), sessions.Load(); n != 1 || m != 1 {
				t.Fatalf("%d refresh requests, %d sessions; want 1 each", n, m)
			}
		})
	}
}

// TestRefreshOn401TransientErrors checks that transient 502 and transport drop
// failures during a 401-triggered refresh are returned verbatim instead of
// falling back to the initial 401 unauthorized error.
func TestRefreshOn401TransientErrors(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		pathName := "call"
		if stream {
			pathName = "streamWith"
		}
		t.Run(pathName+"/502", func(t *testing.T) {
			h, c := apiServer(t, time.Hour)
			s, err := c.Login(context.Background(), "admin", "admin-pass-1")
			if err != nil {
				t.Fatal(err)
			}
			var failed atomic.Bool
			proxy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/api/v1/auth/refresh" && failed.CompareAndSwap(false, true) {
					http.Error(w, "bad gateway", http.StatusBadGateway)
					return
				}
				h.ServeHTTP(w, req)
			})
			r := client.NewInProcess(proxy)
			r.SetSession(api.Session{AccessToken: "shk_a_dead", RefreshToken: s.RefreshToken, ExpiresIn: 3600})

			err = callAuthPath(context.Background(), r, stream)
			if err == nil {
				t.Fatal("expected error on 502 refresh")
			}
			if client.IsCode(err, api.CodeUnauthorized) {
				t.Fatalf("502 refresh reported unauthorized: %v", err)
			}
			var ce *client.Error
			if !errors.As(err, &ce) || ce.Status != http.StatusBadGateway || ce.Code != api.CodeUpstream {
				t.Fatalf("got %v, want 502 %s", err, api.CodeUpstream)
			}
		})

		t.Run(pathName+"/dropped_connection", func(t *testing.T) {
			h, c := apiServer(t, time.Hour)
			s, err := c.Login(context.Background(), "admin", "admin-pass-1")
			if err != nil {
				t.Fatal(err)
			}
			base := client.InProcess(h)
			var dropped atomic.Bool
			hc := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/api/v1/auth/refresh" && dropped.CompareAndSwap(false, true) {
						return nil, io.ErrUnexpectedEOF
					}
					return base.RoundTrip(req)
				}),
			}
			r := client.New("http://shiki.in-process", hc)
			r.SetSession(api.Session{AccessToken: "shk_a_dead", RefreshToken: s.RefreshToken, ExpiresIn: 3600})

			err = callAuthPath(context.Background(), r, stream)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("got %v, want io.ErrUnexpectedEOF", err)
			}
			if client.IsCode(err, api.CodeUnauthorized) {
				t.Fatalf("dropped refresh reported unauthorized: %v", err)
			}
		})
	}
}

// TestRefreshOn401UnauthorizedPreserved checks that 401 unauthorized is still
// returned when there is no refresh token or when /api/v1/auth/refresh itself
// rejects the refresh token with 401.
func TestRefreshOn401UnauthorizedPreserved(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		pathName := "call"
		if stream {
			pathName = "streamWith"
		}
		t.Run(pathName+"/no_refresh_token", func(t *testing.T) {
			h, _ := apiServer(t, time.Hour)
			var refreshes atomic.Int32
			spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/api/v1/auth/refresh" {
					refreshes.Add(1)
				}
				h.ServeHTTP(w, req)
			})
			r := client.NewInProcess(spy)
			r.SetSession(api.Session{AccessToken: "shk_a_dead", ExpiresIn: 3600})

			err := callAuthPath(context.Background(), r, stream)
			if !client.IsCode(err, api.CodeUnauthorized) {
				t.Fatalf("got %v, want %s", err, api.CodeUnauthorized)
			}
			if n := refreshes.Load(); n != 0 {
				t.Fatalf("got %d refresh requests, want 0", n)
			}
		})

		t.Run(pathName+"/refresh_returns_401", func(t *testing.T) {
			h, _ := apiServer(t, time.Hour)
			r := client.NewInProcess(h)
			r.SetSession(api.Session{AccessToken: "shk_a_dead", RefreshToken: "shk_r_unknown", ExpiresIn: 3600})

			err := callAuthPath(context.Background(), r, stream)
			if !client.IsCode(err, api.CodeUnauthorized) {
				t.Fatalf("got %v, want %s", err, api.CodeUnauthorized)
			}
		})
	}
}

// TestConcurrent401RefreshWithCancellationAndReuse exercises concurrent 401
// callers where some cancel while waiting on refresh, others stay and succeed,
// and a caller whose 401 arrives after rotation reuses the new token directly
// without triggering another refresh.
func TestConcurrent401RefreshWithCancellationAndReuse(t *testing.T) {
	t.Parallel()
	h, c := apiServer(t, time.Hour)
	s, err := c.Login(context.Background(), "admin", "admin-pass-1")
	if err != nil {
		t.Fatal(err)
	}

	refreshEntered := make(chan struct{})
	releaseRefresh := make(chan struct{})
	refreshDone := make(chan struct{})
	late401Entered := make(chan struct{})
	releaseLate401 := make(chan struct{})
	all401Served := make(chan struct{})
	var releaseRefreshOnce, releaseLateOnce sync.Once
	unblockRefresh := func() { releaseRefreshOnce.Do(func() { close(releaseRefresh) }) }
	unblockLate := func() { releaseLateOnce.Do(func() { close(releaseLate401) }) }
	t.Cleanup(func() {
		unblockRefresh()
		unblockLate()
		select {
		case <-refreshEntered:
			<-refreshDone
		default:
		}
	})

	const nCancel = 6
	const nStay = 6
	var refreshes atomic.Int32
	var served401 atomic.Int32
	var heldLate atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/v1/auth/refresh" {
			if refreshes.Add(1) == 1 {
				defer close(refreshDone)
				close(refreshEntered)
			}
			<-releaseRefresh
			h.ServeHTTP(w, req)
			return
		}
		if req.URL.Path == "/api/v1/me" && req.Header.Get("Authorization") == "Bearer shk_a_dead" {
			if req.Header.Get("If-None-Match") == `"late-401"` && heldLate.CompareAndSwap(false, true) {
				close(late401Entered)
				<-releaseLate401
				h.ServeHTTP(w, req)
				return
			}
			h.ServeHTTP(w, req)
			if served401.Add(1) == nCancel+nStay {
				close(all401Served)
			}
			return
		}
		h.ServeHTTP(w, req)
	})

	r := client.NewInProcess(handler)
	var sessions atomic.Int32
	r.OnSession = func(api.Session) { sessions.Add(1) }
	r.SetSession(api.Session{AccessToken: "shk_a_dead", RefreshToken: s.RefreshToken, ExpiresIn: 3600})

	// Launch a caller whose initial 401 will be delayed until after refresh completes.
	lateDone := make(chan error, 1)
	go func() {
		resp, err := r.Open(context.Background(), "/api/v1/me", `"late-401"`)
		if err != nil {
			lateDone <- err
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		lateDone <- resp.Body.Close()
	}()
	select {
	case <-late401Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("late 401 request never reached handler")
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cancelErrs := make(chan error, nCancel)
	stayErrs := make(chan error, nStay)
	var cancelWG, stayWG sync.WaitGroup

	for i := range nCancel {
		stream := i%2 == 1
		cancelWG.Go(func() {
			cancelErrs <- callAuthPath(cancelCtx, r, stream)
		})
	}
	for i := range nStay {
		stream := i%2 == 1
		stayWG.Go(func() {
			stayErrs <- callAuthPath(context.Background(), r, stream)
		})
	}

	select {
	case <-refreshEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh never started")
	}
	select {
	case <-all401Served:
	case <-time.After(5 * time.Second):
		t.Fatal("not all concurrent callers reached initial 401")
	}

	cancel()
	cancelDone := make(chan struct{})
	go func() {
		cancelWG.Wait()
		close(cancelDone)
	}()
	select {
	case <-cancelDone:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled callers did not return promptly")
	}
	close(cancelErrs)
	for err := range cancelErrs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled caller got %v, want context.Canceled", err)
		}
		if client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("cancelled caller got unauthorized: %v", err)
		}
	}

	unblockRefresh()
	stayDone := make(chan struct{})
	go func() {
		stayWG.Wait()
		close(stayDone)
	}()
	select {
	case <-stayDone:
	case <-time.After(5 * time.Second):
		t.Fatal("staying callers did not complete")
	}
	close(stayErrs)
	for err := range stayErrs {
		if err != nil {
			t.Fatalf("staying caller failed: %v", err)
		}
	}

	// Now let the delayed 401 return; it must reuse the rotated AccessToken directly.
	unblockLate()
	select {
	case err := <-lateDone:
		if err != nil {
			t.Fatalf("late 401 caller failed to reuse rotated token: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("late 401 caller did not complete")
	}

	if n, m := refreshes.Load(), sessions.Load(); n != 1 || m != 1 {
		t.Fatalf("%d refresh requests, %d sessions; want 1 each", n, m)
	}
}

// TestChangePasswordClearsSession verifies that ChangePassword clears the local
// session on success without invoking OnSession or triggering a doomed refresh
// (even when a reverse proxy returns 502 on /api/v1/auth/refresh), and retains
// the local session when ChangePassword fails.
func TestChangePasswordClearsSession(t *testing.T) {
	t.Parallel()
	t.Run("success_clears_session_even_with_502_refresh", func(t *testing.T) {
		h, admin := apiServer(t, time.Hour)
		ctx := context.Background()
		if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "alice", Password: "alice-pass-1", Role: "user"}); err != nil {
			t.Fatal(err)
		}

		var refreshes atomic.Int32
		var meAuthSent atomic.Bool
		var inject502 atomic.Bool
		spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/api/v1/auth/refresh" {
				refreshes.Add(1)
				if inject502.Load() {
					http.Error(w, "bad gateway", http.StatusBadGateway)
					return
				}
			}
			if req.URL.Path == "/api/v1/me" && req.Header.Get("Authorization") != "" {
				meAuthSent.Store(true)
			}
			h.ServeHTTP(w, req)
		})

		c := client.NewInProcess(spy)
		var onSessionCalls atomic.Int32
		c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
		if _, err := c.Login(ctx, "alice", "alice-pass-1"); err != nil {
			t.Fatal(err)
		}
		if n := onSessionCalls.Load(); n != 1 {
			t.Fatalf("OnSession calls after login = %d, want 1", n)
		}

		if err := c.ChangePassword(ctx, "alice-pass-1", "alice-pass-2"); err != nil {
			t.Fatal(err)
		}
		if n := onSessionCalls.Load(); n != 1 {
			t.Fatalf("OnSession calls after ChangePassword = %d, want 1 (must not fire on clear)", n)
		}

		inject502.Store(true)
		_, err := c.Me(ctx)
		if !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("Me after ChangePassword got %v, want %s", err, api.CodeUnauthorized)
		}
		if meAuthSent.Load() {
			t.Fatal("Me after ChangePassword still sent an Authorization header")
		}
		if n := refreshes.Load(); n != 0 {
			t.Fatalf("refresh requests after ChangePassword = %d, want 0", n)
		}
		if n := onSessionCalls.Load(); n != 1 {
			t.Fatalf("OnSession calls after Me = %d, want 1", n)
		}
	})

	t.Run("failure_retains_session", func(t *testing.T) {
		h, admin := apiServer(t, time.Hour)
		ctx := context.Background()
		if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "bob", Password: "bob-pass-1", Role: "user"}); err != nil {
			t.Fatal(err)
		}

		c := client.NewInProcess(h)
		if _, err := c.Login(ctx, "bob", "bob-pass-1"); err != nil {
			t.Fatal(err)
		}
		if err := c.ChangePassword(ctx, "wrong-current", "bob-pass-2"); !client.IsCode(err, api.CodeForbidden) {
			t.Fatalf("wrong current password got %v, want %s", err, api.CodeForbidden)
		}
		if me, err := c.Me(ctx); err != nil || me.Name != "bob" {
			t.Fatalf("session lost after 403 ChangePassword: %+v, %v", me, err)
		}
		if err := c.ChangePassword(ctx, "bob-pass-1", "short"); !client.IsCode(err, api.CodeInvalid) {
			t.Fatalf("short password got %v, want %s", err, api.CodeInvalid)
		}
		if me, err := c.Me(ctx); err != nil || me.Name != "bob" {
			t.Fatalf("session lost after 400 ChangePassword: %+v, %v", me, err)
		}
	})

	t.Run("refresh_only_session_cleared_after_change", func(t *testing.T) {
		h, admin := apiServer(t, time.Hour)
		ctx := context.Background()
		if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "carol", Password: "carol-pass-1", Role: "user"}); err != nil {
			t.Fatal(err)
		}
		seed := client.NewInProcess(h)
		s, err := seed.Login(ctx, "carol", "carol-pass-1")
		if err != nil {
			t.Fatal(err)
		}

		var refreshes atomic.Int32
		var meAuthSent atomic.Bool
		spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/api/v1/auth/refresh" {
				refreshes.Add(1)
			}
			if req.URL.Path == "/api/v1/me" && req.Header.Get("Authorization") != "" {
				meAuthSent.Store(true)
			}
			h.ServeHTTP(w, req)
		})
		c := client.NewInProcess(spy)
		c.SetSession(api.Session{RefreshToken: s.RefreshToken})
		if err := c.ChangePassword(ctx, "carol-pass-1", "carol-pass-2"); err != nil {
			t.Fatal(err)
		}
		refreshesBeforeMe := refreshes.Load()
		if _, err := c.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("Me after refresh-then-ChangePassword got %v, want %s", err, api.CodeUnauthorized)
		}
		if meAuthSent.Load() {
			t.Fatal("Me sent Authorization header after ChangePassword")
		}
		if refreshes.Load() != refreshesBeforeMe {
			t.Fatalf("unexpected refresh after ChangePassword: before=%d after=%d", refreshesBeforeMe, refreshes.Load())
		}
	})
}

// TestResetPasswordClearsOwnSessionOnly verifies that ResetPassword clears the
// local session only when targeting the signed-in user on success, never when
// targeting another user, failing, or when SetSession omitted User.ID.
func TestResetPasswordClearsOwnSessionOnly(t *testing.T) {
	t.Parallel()
	t.Run("self_reset_clears_session_even_with_502_refresh", func(t *testing.T) {
		h, _ := apiServer(t, time.Hour)
		ctx := context.Background()

		var refreshes atomic.Int32
		var meAuthSent atomic.Bool
		var inject502 atomic.Bool
		spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/api/v1/auth/refresh" {
				refreshes.Add(1)
				if inject502.Load() {
					http.Error(w, "bad gateway", http.StatusBadGateway)
					return
				}
			}
			if req.URL.Path == "/api/v1/me" && req.Header.Get("Authorization") != "" {
				meAuthSent.Store(true)
			}
			h.ServeHTTP(w, req)
		})

		c := client.NewInProcess(spy)
		var onSessionCalls atomic.Int32
		c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
		s, err := c.Login(ctx, "admin", "admin-pass-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.ResetPassword(ctx, s.User.ID, "admin-pass-2"); err != nil {
			t.Fatal(err)
		}
		if n := onSessionCalls.Load(); n != 1 {
			t.Fatalf("OnSession calls after self ResetPassword = %d, want 1", n)
		}

		inject502.Store(true)
		_, err = c.Me(ctx)
		if !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("Me after self ResetPassword got %v, want %s", err, api.CodeUnauthorized)
		}
		if meAuthSent.Load() {
			t.Fatal("Me after self ResetPassword still sent an Authorization header")
		}
		if n := refreshes.Load(); n != 0 {
			t.Fatalf("refresh requests after self ResetPassword = %d, want 0", n)
		}
	})

	t.Run("other_user_reset_and_errors_retain_admin_session", func(t *testing.T) {
		h, admin := apiServer(t, time.Hour)
		ctx := context.Background()
		u, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "dave", Password: "dave-pass-1", Role: "user"})
		if err != nil {
			t.Fatal(err)
		}

		c := client.NewInProcess(h)
		s, err := c.Login(ctx, "admin", "admin-pass-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.ResetPassword(ctx, u.ID, "dave-pass-2"); err != nil {
			t.Fatal(err)
		}
		if me, err := c.Me(ctx); err != nil || me.ID != s.User.ID {
			t.Fatalf("admin session lost after resetting other user: %+v, %v", me, err)
		}
		if err := c.ResetPassword(ctx, s.User.ID, "short"); !client.IsCode(err, api.CodeInvalid) {
			t.Fatalf("short self reset got %v, want %s", err, api.CodeInvalid)
		}
		if me, err := c.Me(ctx); err != nil || me.ID != s.User.ID {
			t.Fatalf("admin session lost after 400 ResetPassword: %+v, %v", me, err)
		}
		if err := c.ResetPassword(ctx, 999999, "valid-pass-1"); !client.IsCode(err, api.CodeNotFound) {
			t.Fatalf("missing user reset got %v, want %s", err, api.CodeNotFound)
		}
		if me, err := c.Me(ctx); err != nil || me.ID != s.User.ID {
			t.Fatalf("admin session lost after 404 ResetPassword: %+v, %v", me, err)
		}
	})

	t.Run("zero_user_id_in_set_session_does_not_clear_on_other_reset", func(t *testing.T) {
		h, admin := apiServer(t, time.Hour)
		ctx := context.Background()
		u, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "erin", Password: "erin-pass-1", Role: "user"})
		if err != nil {
			t.Fatal(err)
		}
		s, err := admin.Login(ctx, "admin", "admin-pass-1")
		if err != nil {
			t.Fatal(err)
		}

		c := client.NewInProcess(h)
		// Omit User.ID to simulate a caller that resumed only tokens.
		c.SetSession(api.Session{AccessToken: s.AccessToken, RefreshToken: s.RefreshToken, ExpiresIn: s.ExpiresIn})
		if err := c.ResetPassword(ctx, u.ID, "erin-pass-2"); err != nil {
			t.Fatal(err)
		}
		if me, err := c.Me(ctx); err != nil || me.ID != s.User.ID {
			t.Fatalf("session with zero User.ID cleared on resetting other user: %+v, %v", me, err)
		}
	})
}

// TestPasswordChangeSessionConcurrency verifies that a late password-change
// completion does not clobber a newer session installed concurrently via Login
// or SetSession, and that an in-flight refresh cannot overwrite a cleared
// session after ChangePassword succeeds.
func TestPasswordChangeSessionConcurrency(t *testing.T) {
	t.Parallel()
	t.Run("concurrent_relogin_survives_late_clear", func(t *testing.T) {
		h, admin := apiServer(t, time.Hour)
		ctx := context.Background()
		if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "frank", Password: "frank-pass-1", Role: "user"}); err != nil {
			t.Fatal(err)
		}

		committed := make(chan struct{})
		releaseReply := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseReply) }) }
		t.Cleanup(unblock)

		delayed := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodPut && req.URL.Path == "/api/v1/me/password" {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				close(committed)
				<-releaseReply
				for k, vv := range rec.Header() {
					w.Header()[k] = vv
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
			h.ServeHTTP(w, req)
		})

		c := client.NewInProcess(delayed)
		if _, err := c.Login(ctx, "frank", "frank-pass-1"); err != nil {
			t.Fatal(err)
		}

		changeDone := make(chan error, 1)
		go func() {
			changeDone <- c.ChangePassword(ctx, "frank-pass-1", "frank-pass-2")
		}()

		select {
		case <-committed:
		case <-time.After(5 * time.Second):
			t.Fatal("ChangePassword did not commit on server")
		}

		// Concurrently log in with the new password before ChangePassword returns.
		if _, err := c.Login(ctx, "frank", "frank-pass-2"); err != nil {
			t.Fatalf("concurrent Login failed: %v", err)
		}
		unblock()

		select {
		case err := <-changeDone:
			if err != nil {
				t.Fatalf("ChangePassword failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ChangePassword did not return")
		}

		if me, err := c.Me(ctx); err != nil || me.Name != "frank" {
			t.Fatalf("concurrent Login session clobbered by late ChangePassword clear: %+v, %v", me, err)
		}
	})

	t.Run("inflight_refresh_does_not_reinstate_revoked_session", func(t *testing.T) {
		h, admin := apiServer(t, time.Hour)
		ctx := context.Background()
		if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "grace", Password: "grace-pass-1", Role: "user"}); err != nil {
			t.Fatal(err)
		}

		refreshStarted := make(chan struct{})
		releaseRefresh := make(chan struct{})
		refreshDone := make(chan struct{})
		var releaseOnce sync.Once
		unblockRefresh := func() { releaseOnce.Do(func() { close(releaseRefresh) }) }
		t.Cleanup(func() {
			unblockRefresh()
			select {
			case <-refreshStarted:
				<-refreshDone
			default:
			}
		})

		var refreshCount atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/api/v1/auth/refresh" {
				if refreshCount.Add(1) == 1 {
					defer close(refreshDone)
					// Complete the refresh on the server BEFORE ChangePassword revokes tokens,
					// then hold the HTTP reply until after ChangePassword clears c.session.
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					close(refreshStarted)
					<-releaseRefresh
					for k, vv := range rec.Header() {
						w.Header()[k] = vv
					}
					w.WriteHeader(rec.Code)
					_, _ = w.Write(rec.Body.Bytes())
					return
				}
			}
			h.ServeHTTP(w, req)
		})

		c := client.NewInProcess(handler)
		var onSessionCalls atomic.Int32
		c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
		s, err := c.Login(ctx, "grace", "grace-pass-1")
		if err != nil {
			t.Fatal(err)
		}

		// Trigger a proactive refresh by moving the clock into the refresh margin,
		// while keeping the access token valid on the server for ChangePassword.
		var proactive atomic.Bool
		client.SetClock(c, func() time.Time {
			if proactive.Load() {
				return time.Now().Add(time.Hour - 20*time.Second)
			}
			return time.Now()
		})

		proactive.Store(true)
		meDone := make(chan error, 1)
		go func() {
			_, err := c.Me(ctx)
			meDone <- err
		}()

		select {
		case <-refreshStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight refresh never started")
		}

		// Restore clock so ChangePassword uses the still-valid access token directly.
		proactive.Store(false)
		// Ensure the session still holds the original refresh token during ChangePassword.
		_ = s
		if err := c.ChangePassword(ctx, "grace-pass-1", "grace-pass-2"); err != nil {
			t.Fatalf("ChangePassword failed: %v", err)
		}

		// Now release the stale refresh response; runRefresh must NOT overwrite the cleared session.
		unblockRefresh()
		select {
		case <-meDone:
		case <-time.After(5 * time.Second):
			t.Fatal("background Me call did not complete")
		}
		select {
		case <-refreshDone:
		case <-time.After(5 * time.Second):
			t.Fatal("refresh goroutine did not finish")
		}

		if n := onSessionCalls.Load(); n != 1 {
			t.Fatalf("OnSession calls = %d, want 1 (stale refresh must not apply)", n)
		}
		if _, err := c.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("Me after ChangePassword + stale refresh got %v, want %s", err, api.CodeUnauthorized)
		}
		if n := refreshCount.Load(); n != 1 {
			t.Fatalf("refresh requests = %d, want 1 (no extra refresh after clear)", n)
		}
	})

	t.Run("concurrent_set_session_survives_late_self_reset_clear", func(t *testing.T) {
		h, _ := apiServer(t, time.Hour)
		ctx := context.Background()

		committed := make(chan struct{})
		releaseReply := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseReply) }) }
		t.Cleanup(unblock)

		delayed := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodPut && req.URL.Path == "/api/v1/users/1/password" {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				close(committed)
				<-releaseReply
				for k, vv := range rec.Header() {
					w.Header()[k] = vv
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
			h.ServeHTTP(w, req)
		})

		c := client.NewInProcess(delayed)
		s, err := c.Login(ctx, "admin", "admin-pass-1")
		if err != nil {
			t.Fatal(err)
		}

		resetDone := make(chan error, 1)
		go func() {
			resetDone <- c.ResetPassword(ctx, s.User.ID, "admin-pass-2")
		}()

		select {
		case <-committed:
		case <-time.After(5 * time.Second):
			t.Fatal("ResetPassword did not commit on server")
		}

		// Obtain a fresh session on another client and install it via SetSession
		// before the in-flight self ResetPassword returns.
		fresh, err := client.NewInProcess(h).Login(ctx, "admin", "admin-pass-2")
		if err != nil {
			t.Fatalf("fresh Login failed: %v", err)
		}
		c.SetSession(fresh)
		unblock()

		select {
		case err := <-resetDone:
			if err != nil {
				t.Fatalf("ResetPassword failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ResetPassword did not return")
		}

		if me, err := c.Me(ctx); err != nil || me.ID != s.User.ID {
			t.Fatalf("concurrent SetSession clobbered by late ResetPassword clear: %+v, %v", me, err)
		}
	})
}

// TestLogoutRefreshOnlyDoesNotFireOnSession verifies that logging out with only
// a RefreshToken silently obtains a temporary access token to revoke the server
// session without invoking OnSession, clears local state, and revokes the
// original refresh token on the server.
func TestLogoutRefreshOnlyDoesNotFireOnSession(t *testing.T) {
	t.Parallel()
	h, seed := apiServer(t, time.Hour)
	ctx := context.Background()
	s, err := seed.Login(ctx, "admin", "admin-pass-1")
	if err != nil {
		t.Fatal(err)
	}

	var refreshes, logouts atomic.Int32
	spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/v1/auth/refresh":
			refreshes.Add(1)
		case "/api/v1/auth/logout":
			logouts.Add(1)
		}
		h.ServeHTTP(w, req)
	})

	c := client.NewInProcess(spy)
	var onSessionCalls atomic.Int32
	c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
	c.SetSession(api.Session{RefreshToken: s.RefreshToken})

	if err := c.Logout(ctx); err != nil {
		t.Fatalf("Logout(refresh-only) failed: %v", err)
	}
	if n := onSessionCalls.Load(); n != 0 {
		t.Fatalf("OnSession calls = %d, want 0", n)
	}
	if n, m := refreshes.Load(), logouts.Load(); n != 1 || m != 1 {
		t.Fatalf("refreshes = %d, logouts = %d; want 1 each", n, m)
	}

	// Local session must be cleared.
	if _, err := c.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("Me after Logout got %v, want %s", err, api.CodeUnauthorized)
	}

	// Original refresh token must be revoked on the server.
	check := client.NewInProcess(h)
	check.SetSession(api.Session{RefreshToken: s.RefreshToken})
	if _, err := check.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("revoked refresh token still worked: %v", err)
	}
}

// TestLogoutExpiredAccessTokenSilentlyRevokes verifies that logging out with an
// invalid/expired or proactively due AccessToken silently refreshes to revoke
// the server session without firing OnSession, and that an already-revoked
// RefreshToken returns 401 while still clearing local state.
func TestLogoutExpiredAccessTokenSilentlyRevokes(t *testing.T) {
	t.Parallel()
	t.Run("rejected_access_token_401", func(t *testing.T) {
		h, seed := apiServer(t, time.Hour)
		ctx := context.Background()
		s, err := seed.Login(ctx, "admin", "admin-pass-1")
		if err != nil {
			t.Fatal(err)
		}

		var refreshes, logouts atomic.Int32
		spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/api/v1/auth/refresh":
				refreshes.Add(1)
			case "/api/v1/auth/logout":
				logouts.Add(1)
			}
			h.ServeHTTP(w, req)
		})

		c := client.NewInProcess(spy)
		var onSessionCalls atomic.Int32
		c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
		c.SetSession(api.Session{AccessToken: "shk_a_expired", RefreshToken: s.RefreshToken, ExpiresIn: 3600})

		if err := c.Logout(ctx); err != nil {
			t.Fatalf("Logout(expired access) failed: %v", err)
		}
		if n := onSessionCalls.Load(); n != 0 {
			t.Fatalf("OnSession calls = %d, want 0", n)
		}
		if n, m := refreshes.Load(), logouts.Load(); n != 1 || m != 2 {
			t.Fatalf("refreshes = %d, logouts = %d; want 1 refresh and 2 logouts (initial 401 + retry)", n, m)
		}

		check := client.NewInProcess(h)
		check.SetSession(api.Session{RefreshToken: s.RefreshToken})
		if _, err := check.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("revoked refresh token still worked: %v", err)
		}
	})

	t.Run("proactively_due_access_token", func(t *testing.T) {
		h, seed := apiServer(t, time.Hour)
		ctx := context.Background()
		s, err := seed.Login(ctx, "admin", "admin-pass-1")
		if err != nil {
			t.Fatal(err)
		}

		var refreshes, logouts atomic.Int32
		spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/api/v1/auth/refresh":
				refreshes.Add(1)
			case "/api/v1/auth/logout":
				logouts.Add(1)
			}
			h.ServeHTTP(w, req)
		})

		c := client.NewInProcess(spy)
		var onSessionCalls atomic.Int32
		c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
		c.SetSession(s)
		client.SetClock(c, func() time.Time { return time.Now().Add(time.Hour - 10*time.Second) })

		if err := c.Logout(ctx); err != nil {
			t.Fatalf("Logout(due access) failed: %v", err)
		}
		if n := onSessionCalls.Load(); n != 0 {
			t.Fatalf("OnSession calls = %d, want 0", n)
		}
		if n, m := refreshes.Load(), logouts.Load(); n != 1 || m != 1 {
			t.Fatalf("refreshes = %d, logouts = %d; want 1 each", n, m)
		}

		check := client.NewInProcess(h)
		check.SetSession(api.Session{RefreshToken: s.RefreshToken})
		if _, err := check.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("revoked refresh token still worked: %v", err)
		}
	})

	t.Run("revoked_refresh_token_returns_401_and_clears_local", func(t *testing.T) {
		h, _ := apiServer(t, time.Hour)
		ctx := context.Background()
		var refreshes atomic.Int32
		spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/api/v1/auth/refresh" {
				refreshes.Add(1)
			}
			h.ServeHTTP(w, req)
		})
		c := client.NewInProcess(spy)
		var onSessionCalls atomic.Int32
		c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
		c.SetSession(api.Session{RefreshToken: "shk_r_revoked"})

		if err := c.Logout(ctx); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("Logout(revoked refresh) got %v, want %s", err, api.CodeUnauthorized)
		}
		if n := onSessionCalls.Load(); n != 0 {
			t.Fatalf("OnSession calls = %d, want 0", n)
		}
		// Local session must be cleared so subsequent Me does not retry refresh.
		before := refreshes.Load()
		if _, err := c.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("Me after failed Logout got %v, want %s", err, api.CodeUnauthorized)
		}
		if refreshes.Load() != before {
			t.Fatalf("Me triggered refresh after failed Logout: before=%d after=%d", before, refreshes.Load())
		}
	})
}

// TestLogoutConcurrentLoginPreservesNewSession verifies that an in-flight
// Logout does not wipe a newer session installed concurrently by Login or
// SetSession.
func TestLogoutConcurrentLoginPreservesNewSession(t *testing.T) {
	t.Parallel()
	for _, viaSetSession := range []bool{false, true} {
		name := "concurrent_login"
		if viaSetSession {
			name = "concurrent_set_session"
		}
		t.Run(name, func(t *testing.T) {
			h, _ := apiServer(t, time.Hour)
			ctx := context.Background()

			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(unblock)

			var logoutCount atomic.Int32
			delayed := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/api/v1/auth/logout" && logoutCount.Add(1) == 1 {
					close(entered)
					<-release
				}
				h.ServeHTTP(w, req)
			})

			c := client.NewInProcess(delayed)
			if _, err := c.Login(ctx, "admin", "admin-pass-1"); err != nil {
				t.Fatal(err)
			}

			logoutDone := make(chan error, 1)
			go func() {
				logoutDone <- c.Logout(ctx)
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Logout request never reached handler")
			}

			if viaSetSession {
				fresh, err := client.NewInProcess(h).Login(ctx, "admin", "admin-pass-1")
				if err != nil {
					t.Fatalf("fresh Login failed: %v", err)
				}
				c.SetSession(fresh)
			} else {
				if _, err := c.Login(ctx, "admin", "admin-pass-1"); err != nil {
					t.Fatalf("concurrent Login failed: %v", err)
				}
			}
			unblock()

			select {
			case err := <-logoutDone:
				if err != nil {
					t.Fatalf("Logout failed: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Logout did not return")
			}

			if me, err := c.Me(ctx); err != nil || me.Name != "admin" {
				t.Fatalf("new session wiped by late Logout: %+v, %v", me, err)
			}
		})
	}
}

// TestLogoutRespectsContextCancel verifies that cancelling ctx during Logout's
// silent refresh returns context.Canceled promptly, does not fire OnSession,
// does not leave a background refresh that overwrites local state, and clears
// only the original generation.
func TestLogoutRespectsContextCancel(t *testing.T) {
	t.Parallel()
	h, seed := apiServer(t, time.Hour)
	ctx := context.Background()
	s, err := seed.Login(ctx, "admin", "admin-pass-1")
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	refreshDone := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unblock()
		select {
		case <-entered:
			<-refreshDone
		default:
		}
	})

	var refreshes atomic.Int32
	slow := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/v1/auth/refresh" && refreshes.Add(1) == 1 {
			defer close(refreshDone)
			close(entered)
			select {
			case <-release:
			case <-req.Context().Done():
				return
			}
		}
		h.ServeHTTP(w, req)
	})

	c := client.NewInProcess(slow)
	var onSessionCalls atomic.Int32
	c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
	c.SetSession(api.Session{RefreshToken: s.RefreshToken})

	logoutCtx, cancel := context.WithCancel(ctx)
	logoutDone := make(chan error, 1)
	go func() {
		logoutDone <- c.Logout(logoutCtx)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("silent refresh never started")
	}

	cancel()
	select {
	case err := <-logoutDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Logout got %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled Logout did not return promptly")
	}

	// The silent refresh request must inherit logoutCtx and exit on cancel
	// without needing unblock().
	select {
	case <-refreshDone:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled silent refresh handler did not exit promptly")
	}

	if n := onSessionCalls.Load(); n != 0 {
		t.Fatalf("OnSession calls = %d, want 0", n)
	}
	if _, err := c.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("Me after cancelled Logout got %v, want %s", err, api.CodeUnauthorized)
	}
}

// TestOnSessionDoesNotDeliverStaleSessionOutOfOrder verifies that OnSession
// notifications are serialized (no concurrent callback invocation, no deadlock
// when the callback calls back into Client) and that a stale refresh cannot be
// delivered after a newer Login has already installed a new session generation.
func TestOnSessionDoesNotDeliverStaleSessionOutOfOrder(t *testing.T) {
	t.Parallel()
	t.Run("stale_refresh_dropped_after_login", func(t *testing.T) {
		h, _ := apiServer(t, time.Hour)
		ctx := context.Background()

		// Step 1: Login #1 blocks inside OnSession so we can deterministically
		// queue both a refresh (gen 1) and Login #2 (gen 2) as pending
		// notifications behind the active delivery.
		inFirstOnSession := make(chan struct{})
		releaseFirstOnSession := make(chan struct{})
		var releaseFirstOnce sync.Once
		unblockFirst := func() { releaseFirstOnce.Do(func() { close(releaseFirstOnSession) }) }
		t.Cleanup(unblockFirst)

		refreshServed := make(chan struct{})
		login2Served := make(chan struct{})
		var refreshCount, loginCount atomic.Int32
		spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			h.ServeHTTP(w, req)
			if req.URL.Path == "/api/v1/auth/refresh" && refreshCount.Add(1) == 1 {
				close(refreshServed)
			}
			if req.URL.Path == "/api/v1/auth/login" && loginCount.Add(1) == 2 {
				close(login2Served)
			}
		})

		c := client.NewInProcess(spy)
		var activeCallbacks atomic.Int32
		var overlapDetected atomic.Bool
		var mu sync.Mutex
		var delivered []api.Session
		var firstEntered sync.Once
		c.OnSession = func(s api.Session) {
			if activeCallbacks.Add(1) > 1 {
				overlapDetected.Store(true)
			}
			defer activeCallbacks.Add(-1)

			firstEntered.Do(func() {
				close(inFirstOnSession)
				<-releaseFirstOnSession
			})
			mu.Lock()
			delivered = append(delivered, s)
			mu.Unlock()
		}

		login1Done := make(chan api.Session, 1)
		login1Err := make(chan error, 1)
		go func() {
			s, err := c.Login(ctx, "admin", "admin-pass-1")
			login1Done <- s
			login1Err <- err
		}()

		select {
		case <-inFirstOnSession:
		case <-time.After(5 * time.Second):
			t.Fatal("initial Login OnSession never started")
		}

		// Force a proactive refresh of gen 1 while Login #1's OnSession is still
		// running. runRefresh will update c.session (gen 1) and record it as the
		// pending notification.
		var proactive atomic.Bool
		client.SetClock(c, func() time.Time {
			if proactive.Load() {
				return time.Now().Add(time.Hour - 10*time.Second)
			}
			return time.Now()
		})
		proactive.Store(true)
		meDone := make(chan error, 1)
		go func() {
			_, err := c.Me(ctx)
			meDone <- err
		}()

		select {
		case <-refreshServed:
		case <-time.After(5 * time.Second):
			t.Fatal("refresh never reached server")
		}
		proactive.Store(false)

		// Now perform Login #2 while Login #1's OnSession is still running.
		// Login #2 must NOT deadlock acquiring c.mu, will bump sessionGen to 2,
		// and will replace the pending notification with gen 2.
		login2Done := make(chan api.Session, 1)
		login2Err := make(chan error, 1)
		go func() {
			s, err := c.Login(ctx, "admin", "admin-pass-1")
			login2Done <- s
			login2Err <- err
		}()

		select {
		case <-login2Served:
		case <-time.After(5 * time.Second):
			t.Fatal("Login #2 never reached server")
		}
		unblockFirst()

		if err := <-login1Err; err != nil {
			t.Fatalf("Login #1 failed: %v", err)
		}
		s1 := <-login1Done
		if err := <-login2Err; err != nil {
			t.Fatalf("Login #2 failed: %v", err)
		}
		s2 := <-login2Done
		if err := <-meDone; err != nil {
			t.Fatalf("Me failed: %v", err)
		}

		if overlapDetected.Load() {
			t.Fatal("OnSession callbacks ran concurrently")
		}

		mu.Lock()
		got := append([]api.Session(nil), delivered...)
		mu.Unlock()
		if len(got) == 0 {
			t.Fatal("no OnSession deliveries recorded")
		}
		if last := got[len(got)-1]; last.RefreshToken != s2.RefreshToken {
			t.Fatalf("last OnSession RefreshToken = %q, want Login #2's %q (s1=%q, count=%d)", last.RefreshToken, s2.RefreshToken, s1.RefreshToken, len(got))
		}
	})

	t.Run("callback_reentering_client_does_not_deadlock", func(t *testing.T) {
		h, _ := apiServer(t, time.Hour)
		ctx := context.Background()
		c := client.NewInProcess(h)
		var called atomic.Bool
		c.OnSession = func(s api.Session) {
			if called.CompareAndSwap(false, true) {
				// Re-entering SetSession acquires c.mu; must not deadlock.
				c.SetSession(s)
			}
		}
		done := make(chan error, 1)
		go func() {
			_, err := c.Login(ctx, "admin", "admin-pass-1")
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Login failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("OnSession calling SetSession deadlocked")
		}
	})

	t.Run("callback_api_401_refresh_does_not_deadlock", func(t *testing.T) {
		h, _ := apiServer(t, time.Hour)
		ctx := context.Background()

		var me401Injected atomic.Bool
		var refreshes atomic.Int32
		spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/api/v1/me" && me401Injected.CompareAndSwap(false, true) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":"unauthorized","message":"expired"}`))
				return
			}
			if req.URL.Path == "/api/v1/auth/refresh" {
				refreshes.Add(1)
			}
			h.ServeHTTP(w, req)
		})

		c := client.NewInProcess(spy)
		var activeCallbacks atomic.Int32
		var overlapDetected atomic.Bool
		var reentered atomic.Bool
		var mu sync.Mutex
		var delivered []api.Session
		var meUser api.User
		var meErr error
		c.OnSession = func(s api.Session) {
			if activeCallbacks.Add(1) > 1 {
				overlapDetected.Store(true)
			}
			defer activeCallbacks.Add(-1)

			mu.Lock()
			delivered = append(delivered, s)
			mu.Unlock()

			if reentered.CompareAndSwap(false, true) {
				// First /api/v1/me returns 401, triggering refresh -> runRefresh -> sessionChanged.
				meUser, meErr = c.Me(ctx)
			}
		}

		type loginRes struct {
			s   api.Session
			err error
		}
		done := make(chan loginRes, 1)
		go func() {
			s, err := c.Login(ctx, "admin", "admin-pass-1")
			done <- loginRes{s: s, err: err}
		}()

		var res loginRes
		select {
		case res = <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("OnSession calling Me with 401 refresh deadlocked")
		}
		if res.err != nil {
			t.Fatalf("Login failed: %v", res.err)
		}
		if meErr != nil || meUser.Name != "admin" {
			t.Fatalf("Me inside OnSession = %+v, %v; want admin, nil", meUser, meErr)
		}
		if n := refreshes.Load(); n != 1 {
			t.Fatalf("refreshes = %d, want 1", n)
		}
		if overlapDetected.Load() {
			t.Fatal("OnSession callbacks ran concurrently")
		}

		mu.Lock()
		got := append([]api.Session(nil), delivered...)
		mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("OnSession deliveries = %d, want 2 (login + refresh)", len(got))
		}
		if got[0].RefreshToken != res.s.RefreshToken {
			t.Fatalf("first OnSession RefreshToken = %q, want %q", got[0].RefreshToken, res.s.RefreshToken)
		}
		if got[1].RefreshToken == "" || got[1].RefreshToken == res.s.RefreshToken {
			t.Fatalf("second OnSession RefreshToken = %q, want rotated token distinct from %q", got[1].RefreshToken, res.s.RefreshToken)
		}
	})

	t.Run("callback_reentering_login_does_not_deadlock", func(t *testing.T) {
		h, _ := apiServer(t, time.Hour)
		ctx := context.Background()

		c := client.NewInProcess(h)
		var activeCallbacks atomic.Int32
		var overlapDetected atomic.Bool
		var reentered atomic.Bool
		var mu sync.Mutex
		var delivered []api.Session
		var nestedSession api.Session
		var nestedErr error
		c.OnSession = func(s api.Session) {
			if activeCallbacks.Add(1) > 1 {
				overlapDetected.Store(true)
			}
			defer activeCallbacks.Add(-1)

			mu.Lock()
			delivered = append(delivered, s)
			mu.Unlock()

			if reentered.CompareAndSwap(false, true) {
				nestedSession, nestedErr = c.Login(ctx, "admin", "admin-pass-1")
			}
		}

		type loginRes struct {
			s   api.Session
			err error
		}
		done := make(chan loginRes, 1)
		go func() {
			s, err := c.Login(ctx, "admin", "admin-pass-1")
			done <- loginRes{s: s, err: err}
		}()

		var res loginRes
		select {
		case res = <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("OnSession calling Login deadlocked")
		}
		if res.err != nil {
			t.Fatalf("outer Login failed: %v", res.err)
		}
		if nestedErr != nil {
			t.Fatalf("nested Login inside OnSession failed: %v", nestedErr)
		}
		if overlapDetected.Load() {
			t.Fatal("OnSession callbacks ran concurrently")
		}

		mu.Lock()
		got := append([]api.Session(nil), delivered...)
		mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("OnSession deliveries = %d, want 2 (outer + nested login)", len(got))
		}
		if got[0].RefreshToken != res.s.RefreshToken {
			t.Fatalf("first OnSession RefreshToken = %q, want %q", got[0].RefreshToken, res.s.RefreshToken)
		}
		if got[1].RefreshToken != nestedSession.RefreshToken {
			t.Fatalf("second OnSession RefreshToken = %q, want %q", got[1].RefreshToken, nestedSession.RefreshToken)
		}
		if me, err := c.Me(ctx); err != nil || me.Name != "admin" {
			t.Fatalf("Me after nested Login = %+v, %v", me, err)
		}
	})
}

// TestRetryTokenRejectsCrossSessionReplay verifies that a 401 on an in-flight
// call or stream never replays with a different session's token installed
// concurrently via Login or SetSession, whether the switch happens before
// retryToken runs or while a 401-triggered refresh is in flight.
func TestRetryTokenRejectsCrossSessionReplay(t *testing.T) {
	t.Parallel()
	type switchMode struct {
		name          string
		viaSetSession bool
		duringRefresh bool
	}
	modes := []switchMode{
		{name: "before_retry_via_login", viaSetSession: false, duringRefresh: false},
		{name: "before_retry_via_set_session", viaSetSession: true, duringRefresh: false},
		{name: "during_refresh_via_login", viaSetSession: false, duringRefresh: true},
		{name: "during_refresh_via_set_session", viaSetSession: true, duringRefresh: true},
	}

	for _, stream := range []bool{false, true} {
		pathName := "callWithGen"
		if stream {
			pathName = "streamWith"
		}
		for _, mode := range modes {
			t.Run(pathName+"/"+mode.name, func(t *testing.T) {
				h, admin := apiServer(t, time.Hour)
				ctx := context.Background()
				if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "alice", Password: "alice-pass-1", Role: "user"}); err != nil {
					t.Fatal(err)
				}
				if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "bob", Password: "bob-pass-1", Role: "user"}); err != nil {
					t.Fatal(err)
				}
				aliceSeed, err := client.NewInProcess(h).Login(ctx, "alice", "alice-pass-1")
				if err != nil {
					t.Fatal(err)
				}
				bobSeed, err := client.NewInProcess(h).Login(ctx, "bob", "bob-pass-1")
				if err != nil {
					t.Fatal(err)
				}

				entered := make(chan struct{})
				release := make(chan struct{})
				refreshDone := make(chan struct{})
				var releaseOnce sync.Once
				unblock := func() { releaseOnce.Do(func() { close(release) }) }
				t.Cleanup(func() {
					unblock()
					if mode.duringRefresh {
						select {
						case <-entered:
							<-refreshDone
						default:
						}
					}
				})

				var held atomic.Bool
				var meCalls atomic.Int32
				handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if !mode.duringRefresh && req.URL.Path == "/api/v1/me" && req.Header.Get("Authorization") == "Bearer shk_a_alice_dead" && held.CompareAndSwap(false, true) {
						meCalls.Add(1)
						close(entered)
						<-release
						h.ServeHTTP(w, req)
						return
					}
					if mode.duringRefresh && req.URL.Path == "/api/v1/auth/refresh" && held.CompareAndSwap(false, true) {
						defer close(refreshDone)
						rec := httptest.NewRecorder()
						h.ServeHTTP(rec, req)
						close(entered)
						<-release
						for k, vv := range rec.Header() {
							w.Header()[k] = vv
						}
						w.WriteHeader(rec.Code)
						_, _ = w.Write(rec.Body.Bytes())
						return
					}
					if req.URL.Path == "/api/v1/me" {
						meCalls.Add(1)
					}
					h.ServeHTTP(w, req)
				})

				c := client.NewInProcess(handler)
				c.SetSession(api.Session{AccessToken: "shk_a_alice_dead", RefreshToken: aliceSeed.RefreshToken, ExpiresIn: 3600})

				type callRes struct {
					user api.User
					err  error
				}
				done := make(chan callRes, 1)
				go func() {
					if stream {
						resp, err := c.Open(ctx, "/api/v1/me", "")
						if err != nil {
							done <- callRes{err: err}
							return
						}
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
						done <- callRes{err: nil}
						return
					}
					u, err := c.Me(ctx)
					done <- callRes{user: u, err: err}
				}()

				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("in-flight request never reached interception point")
				}

				// Switch client to bob while alice's request is paused.
				if mode.viaSetSession {
					c.SetSession(bobSeed)
				} else {
					if _, err := c.Login(ctx, "bob", "bob-pass-1"); err != nil {
						t.Fatalf("bob Login failed: %v", err)
					}
				}
				unblock()

				var res callRes
				select {
				case res = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("alice request did not complete")
				}
				if !client.IsCode(res.err, api.CodeUnauthorized) {
					t.Fatalf("alice request after switch to bob got user=%+v err=%v, want %s", res.user, res.err, api.CodeUnauthorized)
				}
				if n := meCalls.Load(); n != 1 {
					t.Fatalf("/api/v1/me calls = %d, want 1 (must not replay with bob's token)", n)
				}

				// Confirm bob's session remains intact and active.
				if me, err := c.Me(ctx); err != nil || me.Name != "bob" {
					t.Fatalf("bob session after rejected replay = %+v, %v; want bob", me, err)
				}
			})
		}
	}
}

// TestLogoutBlocksInflightRefreshWriteback verifies that an in-flight refresh
// completing while Logout's network request is still pending cannot write back
// a revoked session or fire OnSession, because Logout clears local state and
// bumps sessionGen before sending the logout request.
func TestLogoutBlocksInflightRefreshWriteback(t *testing.T) {
	t.Parallel()
	h, admin := apiServer(t, time.Hour)
	ctx := context.Background()
	if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "heidi", Password: "heidi-pass-1", Role: "user"}); err != nil {
		t.Fatal(err)
	}

	refreshCommitted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	refreshDone := make(chan struct{})
	logoutEntered := make(chan struct{})
	releaseLogout := make(chan struct{})
	var releaseRefreshOnce, releaseLogoutOnce sync.Once
	unblockRefresh := func() { releaseRefreshOnce.Do(func() { close(releaseRefresh) }) }
	unblockLogout := func() { releaseLogoutOnce.Do(func() { close(releaseLogout) }) }
	t.Cleanup(func() {
		unblockRefresh()
		unblockLogout()
		select {
		case <-refreshCommitted:
			<-refreshDone
		default:
		}
	})

	var refreshCount, logoutCount atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/v1/auth/refresh" && refreshCount.Add(1) == 1 {
			defer close(refreshDone)
			// Complete refresh on server before Logout runs, then hold reply.
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			close(refreshCommitted)
			<-releaseRefresh
			for k, vv := range rec.Header() {
				w.Header()[k] = vv
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		if req.URL.Path == "/api/v1/auth/logout" && logoutCount.Add(1) == 1 {
			// Revoke the session on the server, then pause before returning to Logout().
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			close(logoutEntered)
			<-releaseLogout
			for k, vv := range rec.Header() {
				w.Header()[k] = vv
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		h.ServeHTTP(w, req)
	})

	c := client.NewInProcess(handler)
	var onSessionAfterLogin atomic.Int32
	var loggedIn atomic.Bool
	c.OnSession = func(api.Session) {
		if loggedIn.Load() {
			onSessionAfterLogin.Add(1)
		}
	}
	if _, err := c.Login(ctx, "heidi", "heidi-pass-1"); err != nil {
		t.Fatal(err)
	}
	loggedIn.Store(true)

	// Trigger a proactive refresh while keeping the access token valid for Logout.
	var proactive atomic.Bool
	client.SetClock(c, func() time.Time {
		if proactive.Load() {
			return time.Now().Add(time.Hour - 20*time.Second)
		}
		return time.Now()
	})
	proactive.Store(true)
	meDone := make(chan error, 1)
	go func() {
		_, err := c.Me(ctx)
		meDone <- err
	}()

	select {
	case <-refreshCommitted:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight refresh never committed on server")
	}

	// Restore clock so Logout uses the access token directly and enters /api/v1/auth/logout.
	proactive.Store(false)
	logoutDone := make(chan error, 1)
	go func() {
		logoutDone <- c.Logout(ctx)
	}()

	select {
	case <-logoutEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("Logout never reached handler")
	}

	// Release the in-flight refresh reply BEFORE Logout returns!
	unblockRefresh()
	select {
	case <-refreshDone:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight refresh did not finish")
	}
	select {
	case <-meDone:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight Me did not finish")
	}

	// Now allow Logout to finish.
	unblockLogout()
	select {
	case err := <-logoutDone:
		if err != nil {
			t.Fatalf("Logout failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Logout did not return")
	}

	if n := onSessionAfterLogin.Load(); n != 0 {
		t.Fatalf("OnSession calls during/after Logout = %d, want 0 (revoked refresh must not write back)", n)
	}
	if _, err := c.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("Me after Logout got %v, want %s", err, api.CodeUnauthorized)
	}
}

// TestCanceledContextDoesNotSpawnRefresh verifies that calling an authenticated
// endpoint with an already-canceled or expired context when a token refresh is
// needed returns the context error immediately without issuing a background
// /api/v1/auth/refresh request or invoking OnSession.
func TestCanceledContextDoesNotSpawnRefresh(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		pathName := "call"
		if stream {
			pathName = "streamWith"
		}
		t.Run(pathName+"/canceled", func(t *testing.T) {
			h, seed := apiServer(t, time.Hour)
			s, err := seed.Login(context.Background(), "admin", "admin-pass-1")
			if err != nil {
				t.Fatal(err)
			}

			var refreshes atomic.Int32
			refreshHit := make(chan struct{}, 1)
			spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/api/v1/auth/refresh" {
					refreshes.Add(1)
					select {
					case refreshHit <- struct{}{}:
					default:
					}
				}
				h.ServeHTTP(w, req)
			})

			c := client.NewInProcess(spy)
			var onSessionCalls atomic.Int32
			c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
			c.SetSession(api.Session{RefreshToken: s.RefreshToken})

			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()

			err = callAuthPath(canceledCtx, c, stream)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want context.Canceled", err)
			}

			// Give any erroneously spawned background goroutine a brief window to hit the handler.
			select {
			case <-refreshHit:
				t.Fatal("already-canceled context spawned a background /api/v1/auth/refresh request")
			case <-time.After(100 * time.Millisecond):
			}
			if n := refreshes.Load(); n != 0 {
				t.Fatalf("refresh requests = %d, want 0", n)
			}
			if n := onSessionCalls.Load(); n != 0 {
				t.Fatalf("OnSession calls = %d, want 0", n)
			}

			// Original refresh token must remain unrotated and usable.
			if err := callAuthPath(context.Background(), c, stream); err != nil {
				t.Fatalf("subsequent call with active context failed: %v", err)
			}
			if n := refreshes.Load(); n != 1 {
				t.Fatalf("refresh requests after active call = %d, want 1", n)
			}
		})

		t.Run(pathName+"/deadline_exceeded", func(t *testing.T) {
			h, seed := apiServer(t, time.Hour)
			s, err := seed.Login(context.Background(), "admin", "admin-pass-1")
			if err != nil {
				t.Fatal(err)
			}

			var refreshes atomic.Int32
			refreshHit := make(chan struct{}, 1)
			spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/api/v1/auth/refresh" {
					refreshes.Add(1)
					select {
					case refreshHit <- struct{}{}:
					default:
					}
				}
				h.ServeHTTP(w, req)
			})

			c := client.NewInProcess(spy)
			var onSessionCalls atomic.Int32
			c.OnSession = func(api.Session) { onSessionCalls.Add(1) }
			c.SetSession(s)
			client.SetClock(c, func() time.Time { return time.Now().Add(time.Hour - 10*time.Second) })

			expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()

			err = callAuthPath(expiredCtx, c, stream)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want context.DeadlineExceeded", err)
			}

			select {
			case <-refreshHit:
				t.Fatal("expired context spawned a background /api/v1/auth/refresh request")
			case <-time.After(100 * time.Millisecond):
			}
			if n := refreshes.Load(); n != 0 {
				t.Fatalf("refresh requests = %d, want 0", n)
			}
			if n := onSessionCalls.Load(); n != 0 {
				t.Fatalf("OnSession calls = %d, want 0", n)
			}
		})
	}
}
