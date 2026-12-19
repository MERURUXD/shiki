package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/events"
	"github.com/MERURUXD/shiki/internal/model"
)

func TestEventsPerUserLimitAndCleanup(t *testing.T) {
	s := &server{bus: events.NewBus(), stopping: make(chan struct{})}
	h := s.handle(s.events)
	wait := func(done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("SSE handler did not return")
		}
	}
	type stream struct {
		resp   *http.Response
		cancel context.CancelFunc
		done   <-chan struct{}
	}
	open := func(user model.UserID) stream {
		t.Helper()
		done := make(chan struct{})
		transport := client.InProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			h.ServeHTTP(w, r)
		}))
		ctx, cancel := context.WithTimeout(withUser(t.Context(), model.User{ID: user}), 15*time.Second)
		t.Cleanup(cancel)
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://shiki.in-process/api/v1/events", nil)
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cancel(); resp.Body.Close(); wait(done) })
		return stream{resp, cancel, done}
	}
	accepted := func(sub stream, read bool) stream {
		t.Helper()
		if sub.resp.StatusCode != http.StatusOK {
			t.Fatalf("stream status = %d, want 200", sub.resp.StatusCode)
		}
		if read {
			const greeting = ": ok\n\n"
			buf := make([]byte, len(greeting))
			if _, err := io.ReadFull(sub.resp.Body, buf); err != nil || string(buf) != greeting {
				t.Fatalf("opening frame = %q, err = %v", buf, err)
			}
		}
		return sub
	}

	var streams []stream
	for i := range 8 {
		streams = append(streams, accepted(open(1), i != 0))
	}
	full := open(1)
	if full.resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("ninth stream = %d, want 429", full.resp.StatusCode)
	}
	if got := decode[api.Error](t, full.resp.Body); got.Code != api.CodeTooManyRequests {
		t.Fatalf("stream limit error = %+v", got)
	}
	other := accepted(open(2), true)

	// Cancel the unread stream, then close the body of an idle stream.
	// Both must return their slots without waiting for a heartbeat.
	streams[0].cancel()
	wait(streams[0].done)
	streams[0] = accepted(open(1), true)
	streams[1].resp.Body.Close()
	wait(streams[1].done)
	streams[1] = accepted(open(1), true)

	(&Handler{s: s}).CloseStreams()
	for _, sub := range append(streams, other) {
		wait(sub.done)
	}
	if got := open(1); got.resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("stream after shutdown = %d, want 503", got.resp.StatusCode)
	}
}

func TestEventsEndOnSessionRevocation(t *testing.T) {
	type stream struct {
		io.ReadCloser
		handlerDone <-chan struct{}
	}
	open := func(e *env, token string, unread bool) stream {
		t := e.t
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		hc := http.DefaultClient
		var handlerDone <-chan struct{}
		if unread {
			done := make(chan struct{})
			handlerDone = done
			hc = &http.Client{Transport: client.InProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				e.h.ServeHTTP(w, r)
			}))}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.url+"/api/v1/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream status = %d, want 200", resp.StatusCode)
		}
		if !unread {
			const greeting = ": ok\n\n"
			buf := make([]byte, len(greeting))
			if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != greeting {
				t.Fatalf("opening frame = %q, err = %v", buf, err)
			}
		}
		return stream{resp.Body, handlerDone}
	}
	ended := func(t *testing.T, sub stream) {
		t.Helper()
		if sub.handlerDone != nil {
			select {
			case <-sub.handlerDone:
			case <-time.After(2 * time.Second):
				t.Fatal("retired stream is still writing unread events")
			}
		}
		if _, err := sub.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("retired stream read = %v, want EOF", err)
		}
	}
	stillOpen := func(e *env, userID int64, body io.Reader) {
		e.t.Helper()
		e.s.bus.Publish(model.UserID(userID), api.Event{Type: "test"})
		const frame = "event: test\n"
		buf := make([]byte, len(frame))
		if _, err := io.ReadFull(body, buf); err != nil || string(buf) != frame {
			e.t.Fatalf("remaining stream frame = %q, err = %v", buf, err)
		}
	}

	t.Run("logout after refresh", func(t *testing.T) {
		e := newEnv(t, nil)
		first := e.setupAdmin()
		other := e.login("admin", "admin-pass-1")
		idle := open(e, first.AccessToken, false)
		remaining := open(e, other.AccessToken, false)
		var next api.Session
		e.want(200, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: first.RefreshToken}, &next)
		unread := open(e, next.AccessToken, true)
		e.want(204, "POST", "/api/v1/auth/logout", next.AccessToken, nil, nil)
		ended(t, idle)
		ended(t, unread)
		stillOpen(e, other.User.ID, remaining)
	})

	for _, action := range []string{"change password", "reset password", "delete user"} {
		t.Run(action, func(t *testing.T) {
			e := newEnv(t, nil)
			admin := e.setupAdmin()
			var reader api.User
			e.want(201, "POST", "/api/v1/users", admin.AccessToken, api.CreateUserRequest{
				Name: "reader", Password: "reader-pass", Role: "user",
			}, &reader)
			first := e.login("reader", "reader-pass")
			second := e.login("reader", "reader-pass")
			idle := open(e, first.AccessToken, false)
			unread := open(e, second.AccessToken, true)
			remaining := open(e, admin.AccessToken, false)
			userPath := "/api/v1/users/" + itoa(reader.ID)
			switch action {
			case "change password":
				e.want(204, "PUT", "/api/v1/me/password", first.AccessToken,
					api.SetPasswordRequest{CurrentPassword: "reader-pass", Password: "new-reader-pass"}, nil)
			case "reset password":
				e.want(204, "PUT", userPath+"/password", admin.AccessToken,
					api.SetPasswordRequest{Password: "new-reader-pass"}, nil)
			case "delete user":
				e.want(204, "DELETE", userPath, admin.AccessToken, nil, nil)
			}
			ended(t, idle)
			ended(t, unread)
			stillOpen(e, admin.User.ID, remaining)
		})
	}
}

type sseDeadlineWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
	writes   []time.Time
	flushes  []time.Time
	cleared  int
	onFlush  func() error
}

func (w *sseDeadlineWriter) SetWriteDeadline(deadline time.Time) error {
	if deadline.IsZero() {
		w.cleared++
	}
	w.deadline = deadline
	return nil
}

func (w *sseDeadlineWriter) Write(p []byte) (int, error) {
	w.writes = append(w.writes, w.deadline)
	return w.ResponseRecorder.Write(p)
}

func (w *sseDeadlineWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func (w *sseDeadlineWriter) FlushError() error {
	w.flushes = append(w.flushes, w.deadline)
	return w.onFlush()
}

func TestEventsWriteDeadline(t *testing.T) {
	s := &server{bus: events.NewBus(), stopping: make(chan struct{})}
	started := time.Now()
	ctx, cancel := context.WithTimeout(withUser(t.Context(), model.User{ID: 1}), 5*time.Second)
	defer cancel()
	w := &sseDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	w.onFlush = func() error {
		s.bus.Publish(1, api.Event{Type: "test"})
		if len(w.flushes) == 1 {
			return nil
		}
		return os.ErrDeadlineExceeded
	}
	s.handle(s.events)(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/events", nil))
	if len(w.writes) != 2 || len(w.flushes) != 2 {
		t.Fatalf("got %d writes, %d flushes, want a greeting and an event", len(w.writes), len(w.flushes))
	}
	for i, deadline := range w.writes {
		if !deadline.After(started) || deadline.After(time.Now().Add(5*time.Second)) || !deadline.Equal(w.flushes[i]) {
			t.Fatalf("frame %d has no matching finite deadline for write and flush", i)
		}
	}
	if w.cleared == 0 {
		t.Fatal("successful frame did not clear its write deadline")
	}
}

func setEventWriteTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := eventWriteTimeout
	eventWriteTimeout = d
	t.Cleanup(func() { eventWriteTimeout = prev })
}

func TestEventsInProcessSlowSubscriberReclaimsSlots(t *testing.T) {
	setEventWriteTimeout(t, 120*time.Millisecond)
	s := &server{bus: events.NewBus(), stopping: make(chan struct{})}
	h := s.handle(s.events)

	type stream struct {
		resp   *http.Response
		cancel context.CancelFunc
		done   <-chan struct{}
	}
	open := func(user model.UserID) stream {
		t.Helper()
		done := make(chan struct{})
		transport := client.InProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			h.ServeHTTP(w, r)
		}))
		ctx, cancel := context.WithTimeout(withUser(t.Context(), model.User{ID: user}), 15*time.Second)
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://shiki.in-process/api/v1/events", nil)
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cancel()
			resp.Body.Close()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		})
		return stream{resp, cancel, done}
	}

	const greeting = ": ok\n\n"
	streams := make([]stream, 0, maxEventStreamsPerUser)
	for range maxEventStreamsPerUser {
		sub := open(1)
		if sub.resp.StatusCode != http.StatusOK {
			t.Fatalf("stream status = %d, want 200", sub.resp.StatusCode)
		}
		buf := make([]byte, len(greeting))
		if _, err := io.ReadFull(sub.resp.Body, buf); err != nil || string(buf) != greeting {
			t.Fatalf("opening frame = %q, err = %v", buf, err)
		}
		streams = append(streams, sub)
	}

	// While all 8 streams are open, a 9th must be rejected with 429.
	rejected := open(1)
	if rejected.resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("ninth stream before cutoff = %d, want 429", rejected.resp.StatusCode)
	}
	rejected.resp.Body.Close()

	// Stop reading all 8 streams and publish more than the 64-event bus buffer.
	for range 70 {
		s.bus.Publish(1, api.Event{Type: "burst"})
	}

	// All 8 slow subscribers must time out, exit their handlers, and release slots.
	deadline := time.After(eventWriteTimeout + 2*time.Second)
	for i, sub := range streams {
		select {
		case <-sub.done:
		case <-deadline:
			t.Fatalf("slow subscriber %d handler did not exit within bounded write timeout", i)
		}
		if _, err := io.ReadAll(sub.resp.Body); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("slow subscriber %d read err = %v, want os.ErrDeadlineExceeded", i, err)
		}
	}

	// A new subscription must now succeed with 200 OK.
	fresh := open(1)
	if fresh.resp.StatusCode != http.StatusOK {
		t.Fatalf("new stream after slow subscribers timed out = %d, want 200", fresh.resp.StatusCode)
	}
	buf := make([]byte, len(greeting))
	if _, err := io.ReadFull(fresh.resp.Body, buf); err != nil || string(buf) != greeting {
		t.Fatalf("fresh stream opening frame = %q, err = %v", buf, err)
	}
	fresh.cancel()
	select {
	case <-fresh.done:
	case <-time.After(2 * time.Second):
		t.Fatal("fresh stream handler did not exit after cancel")
	}
}

func TestEventsInProcessIdleStreamSurvivesWriteDeadline(t *testing.T) {
	setEventWriteTimeout(t, 80*time.Millisecond)
	s := &server{bus: events.NewBus(), stopping: make(chan struct{})}
	h := s.handle(s.events)
	done := make(chan struct{})
	transport := client.InProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.ServeHTTP(w, r)
	}))
	ctx, cancel := context.WithTimeout(withUser(t.Context(), model.User{ID: 1}), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://shiki.in-process/api/v1/events", nil)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", resp.StatusCode)
	}

	const greeting = ": ok\n\n"
	buf := make([]byte, len(greeting))
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != greeting {
		t.Fatalf("opening frame = %q, err = %v", buf, err)
	}

	// Stay idle well past eventWriteTimeout across multiple frames to verify
	// that successful writes clear/stop the write deadline timer.
	for i := range 2 {
		time.Sleep(200 * time.Millisecond)
		s.bus.Publish(1, api.Event{Type: "idle-check"})
		const wantPrefix = "event: idle-check\ndata: "
		prefix := make([]byte, len(wantPrefix))
		if _, err := io.ReadFull(resp.Body, prefix); err != nil || string(prefix) != wantPrefix {
			t.Fatalf("frame %d prefix = %q, err = %v", i, prefix, err)
		}
		// Drain the rest of the frame up to "\n\n".
		var tail []byte
		b := make([]byte, 1)
		for len(tail) < 2 || string(tail[len(tail)-2:]) != "\n\n" {
			if _, err := io.ReadFull(resp.Body, b); err != nil {
				t.Fatalf("frame %d tail read err = %v", i, err)
			}
			tail = append(tail, b[0])
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle stream handler did not exit after cancel")
	}
}

func TestEventsInProcessDeadlineCancellationConcurrency(t *testing.T) {
	setEventWriteTimeout(t, 15*time.Millisecond)
	s := &server{bus: events.NewBus(), stopping: make(chan struct{})}
	h := s.handle(s.events)

	const numUsers = 4
	const streamsPerUser = 4
	type sub struct {
		user   model.UserID
		resp   *http.Response
		cancel context.CancelFunc
		done   <-chan struct{}
	}

	var subs []sub
	for u := range numUsers {
		uid := model.UserID(u + 1)
		for range streamsPerUser {
			done := make(chan struct{})
			transport := client.InProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				h.ServeHTTP(w, r)
			}))
			ctx, cancel := context.WithTimeout(withUser(t.Context(), model.User{ID: uid}), 5*time.Second)
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://shiki.in-process/api/v1/events", nil)
			resp, err := transport.RoundTrip(req)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK {
				cancel()
				resp.Body.Close()
				t.Fatalf("stream status = %d, want 200", resp.StatusCode)
			}
			subs = append(subs, sub{user: uid, resp: resp, cancel: cancel, done: done})
		}
	}

	// Concurrently trigger:
	// - bus publishes (blocking unread writers against SetWriteDeadline)
	// - session revocation (CloseOnContextDone via stopUserEventStreams)
	// - request cancellation
	// - server shutdown (CloseStreams)
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for u := range numUsers {
			for range 10 {
				s.bus.Publish(model.UserID(u+1), api.Event{Type: "race"})
			}
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(10 * time.Millisecond)
		s.stopUserEventStreams(1, "")
		s.stopUserEventStreams(2, "")
	}()
	go func() {
		defer wg.Done()
		time.Sleep(12 * time.Millisecond)
		for _, sub := range subs {
			if sub.user == 3 {
				sub.cancel()
			}
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(15 * time.Millisecond)
		(&Handler{s: s}).CloseStreams()
	}()
	wg.Wait()

	for i, sub := range subs {
		select {
		case <-sub.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("stream %d (user %d) handler did not exit", i, sub.user)
		}
		_, err := io.ReadAll(sub.resp.Body)
		sub.resp.Body.Close()
		sub.cancel()
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) && !errors.Is(err, context.Canceled) {
			t.Fatalf("stream %d unexpected read err = %v", i, err)
		}
	}
}
