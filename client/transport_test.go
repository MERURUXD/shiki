package client_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/client"
)

// TestInProcessShortBody: a body cut short of its declared length fails
// with io.ErrUnexpectedEOF in process, as it does over TCP, instead of
// ending as if it were whole.
func TestInProcessShortBody(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.Write([]byte("12345"))
	})
	req, _ := http.NewRequest("GET", "http://shiki/x", nil)
	resp, err := client.InProcess(h).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ContentLength != 10 {
		t.Errorf("ContentLength = %d, want 10", resp.ContentLength)
	}
	if b, err := io.ReadAll(resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read %q, %v; want io.ErrUnexpectedEOF", b, err)
	}

	// A whole body, and one without a declared length, read cleanly.
	for _, h := range []http.HandlerFunc{
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "5")
			w.Write([]byte("12345"))
		},
		func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("12345")) },
	} {
		resp, err := client.InProcess(h).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "12345" {
			t.Fatalf("read %q, %v", b, err)
		}
		resp.Body.Close()
	}
}

func TestInProcessCancelAfterHeaders(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	written := make(chan error, 1)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		_, err := io.WriteString(w, "unread body")
		written <- err
	})
	req, err := http.NewRequestWithContext(ctx, "GET", "http://shiki/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.InProcess(h).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	cancel()

	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case err := <-written:
		if err == nil {
			t.Fatal("handler wrote an unread body after cancellation")
		}
	case <-timer.C:
		t.Fatal("handler remained blocked writing an unread response after cancellation")
	}
	if b, err := io.ReadAll(resp.Body); len(b) != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("read %q, %v; want context.Canceled", b, err)
	}
}

func TestInProcessCloseBodyCancelsIdleHandler(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		<-r.Context().Done()
		close(done)
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://shiki.in-process/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.InProcess(h).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("closing the response body did not cancel the idle handler")
	}
}

// TestInProcessBodilessResponses: a HEAD request and a 204 or 304 reply
// carry no body in process, as over TCP, whatever the handler writes.
func TestInProcessBodilessResponses(t *testing.T) {
	for _, tc := range []struct {
		method string
		status int
	}{{"HEAD", 200}, {"GET", 204}, {"GET", 304}, {"GET", 200}} {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(tc.status)
			w.Write([]byte("1234567890"))
		})
		srv := httptest.NewServer(h)
		defer srv.Close()
		got := func(rt http.RoundTripper, url string) string {
			t.Helper()
			req, _ := http.NewRequest(tc.method, url, nil)
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			return fmt.Sprintf("%d length=%d header=%q body=%q err=%v", resp.StatusCode, resp.ContentLength, resp.Header.Get("Content-Length"), b, err)
		}
		tcp := got(http.DefaultTransport, srv.URL)
		if in := got(client.InProcess(h), "http://shiki/"); in != tcp {
			t.Errorf("%s %d: in process %s, over TCP %s", tc.method, tc.status, in, tcp)
		}
	}
}

// TestExportBackupNeedsSkippedCount: an export without the count of manga
// left out is an error, not a complete backup.
func TestExportBackupNeedsSkippedCount(t *testing.T) {
	c := client.NewInProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("backup"))
	}))
	var out bytes.Buffer
	if _, err := c.ExportBackup(context.Background(), &out); err == nil {
		t.Fatal("export without X-Shiki-Skipped accepted")
	}
	if out.Len() != 0 {
		t.Fatalf("wrote %q of an export it refused", out.String())
	}
}

// TestEventsCloseOnMalformedFrame: an event the client cannot read ends the
// stream, so the host reloads instead of missing it.
func TestEventsCloseOnMalformedFrame(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := client.NewInProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(": subscribed\n\ndata: {not json\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	events, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case ev, ok := <-events:
		if ok {
			t.Fatalf("got %+v from a malformed frame", ev)
		}
	case <-ctx.Done():
		t.Fatal("stream stayed open after a malformed frame")
	}
}

func TestInProcessSetWriteDeadline(t *testing.T) {
	t.Run("blocked write times out", func(t *testing.T) {
		writeErr := make(chan error, 1)
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			if err := rc.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
				writeErr <- fmt.Errorf("SetWriteDeadline: %w", err)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, err := io.WriteString(w, "blocked payload")
			writeErr <- err
		})
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://shiki/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.InProcess(h).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		select {
		case err := <-writeErr:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("write err = %v, want os.ErrDeadlineExceeded", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("blocked write did not time out")
		}
		if _, err := io.ReadAll(resp.Body); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("body read err = %v, want os.ErrDeadlineExceeded", err)
		}
	})

	t.Run("past deadline fails immediately", func(t *testing.T) {
		writeErr := make(chan error, 1)
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			if err := rc.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
				writeErr <- fmt.Errorf("SetWriteDeadline: %w", err)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, err := io.WriteString(w, "too late")
			writeErr <- err
		})
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://shiki/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.InProcess(h).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		select {
		case err := <-writeErr:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("write err = %v, want os.ErrDeadlineExceeded", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("write with past deadline did not fail immediately")
		}
	})

	t.Run("zero deadline clears timer", func(t *testing.T) {
		writeErr := make(chan error, 1)
		proceed := make(chan struct{})
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			if err := rc.SetWriteDeadline(time.Now().Add(60 * time.Millisecond)); err != nil {
				writeErr <- fmt.Errorf("SetWriteDeadline: %w", err)
				return
			}
			if _, err := io.WriteString(w, "frame1\n"); err != nil {
				writeErr <- err
				return
			}
			if err := rc.SetWriteDeadline(time.Time{}); err != nil {
				writeErr <- fmt.Errorf("clear SetWriteDeadline: %w", err)
				return
			}
			<-proceed
			_, err := io.WriteString(w, "frame2\n")
			writeErr <- err
		})
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://shiki/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.InProcess(h).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		buf := make([]byte, len("frame1\n"))
		if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "frame1\n" {
			t.Fatalf("first frame = %q, err = %v", buf, err)
		}
		// Stay idle past the original 60ms deadline.
		time.Sleep(120 * time.Millisecond)
		close(proceed)

		buf2 := make([]byte, len("frame2\n"))
		if _, err := io.ReadFull(resp.Body, buf2); err != nil || string(buf2) != "frame2\n" {
			t.Fatalf("second frame = %q, err = %v", buf2, err)
		}
		if err := <-writeErr; err != nil {
			t.Fatalf("handler write err = %v, want nil", err)
		}
	})

	t.Run("concurrent deadline and request cancel", func(t *testing.T) {
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan struct{})
				h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					rc := http.NewResponseController(w)
					_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Millisecond))
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "unread")
				})
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://shiki/stream", nil)
				if err != nil {
					t.Errorf("NewRequest: %v", err)
					return
				}
				resp, err := client.InProcess(h).RoundTrip(req)
				if err != nil {
					return
				}
				cancel()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Errorf("handler did not exit")
				}
				_, err = io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Errorf("unexpected read err = %v", err)
				}
			}()
		}
		wg.Wait()
	})
}
