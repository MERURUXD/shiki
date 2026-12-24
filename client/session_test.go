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
	t.Parallel()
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
