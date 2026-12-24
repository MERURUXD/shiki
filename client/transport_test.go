package client_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/client"
)

// TestInProcessShortBody: a body cut short of its declared length fails
// with io.ErrUnexpectedEOF in process, as it does over TCP, instead of
// ending as if it were whole.
func TestInProcessShortBody(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

type trackingBody struct {
	io.Reader
	once   sync.Once
	closed chan struct{}
}

func newTrackingBody(s string) *trackingBody {
	return &trackingBody{
		Reader: strings.NewReader(s),
		closed: make(chan struct{}),
	}
}

func (b *trackingBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func (b *trackingBody) waitClosed(t *testing.T, label string) {
	t.Helper()
	select {
	case <-b.closed:
	case <-time.After(time.Second):
		t.Errorf("%s: request body was not closed", label)
	}
}

// TestInProcessRequestBodyContract verifies that InProcess matches TCP
// (http.DefaultTransport) for the http.RoundTripper request contract:
// always closing non-nil request bodies (on early return, pre-canceled
// context, in-flight cancellation, and panic) and never mutating req.Body.
func TestInProcessRequestBodyContract(t *testing.T) {
	t.Parallel()
	t.Run("early return without reading body", func(t *testing.T) {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		})
		srv := httptest.NewServer(h)
		defer srv.Close()

		for _, tc := range []struct {
			name string
			rt   http.RoundTripper
			url  string
		}{
			{"tcp", http.DefaultTransport, srv.URL},
			{"in-process", client.InProcess(h), "http://shiki/upload"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := newTrackingBody("fictional payload")
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.url, body)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := tc.rt.RoundTrip(req)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusRequestEntityTooLarge {
					t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusRequestEntityTooLarge)
				}
				body.waitClosed(t, tc.name)
			})
		}
	})

	t.Run("early return unblocks streaming pipe writer", func(t *testing.T) {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		})
		pr, pw := io.Pipe()
		writeErr := make(chan error, 1)
		go func() {
			_, err := pw.Write([]byte("streamed chunk"))
			writeErr <- err
		}()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://shiki/upload", pr)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.InProcess(h).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		select {
		case err := <-writeErr:
			if !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("pipe write err = %v, want io.ErrClosedPipe", err)
			}
		case <-time.After(time.Second):
			pr.Close()
			t.Fatal("streaming pipe writer remained blocked after early handler return")
		}
	})

	t.Run("pre-canceled context closes body", func(t *testing.T) {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		srv := httptest.NewServer(h)
		defer srv.Close()

		for _, tc := range []struct {
			name string
			rt   http.RoundTripper
			url  string
		}{
			{"tcp", http.DefaultTransport, srv.URL},
			{"in-process", client.InProcess(h), "http://shiki/canceled"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				body := newTrackingBody("fictional payload")
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, tc.url, body)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := tc.rt.RoundTrip(req)
				if !errors.Is(err, context.Canceled) {
					if resp != nil {
						resp.Body.Close()
					}
					t.Fatalf("RoundTrip err = %v, want context.Canceled", err)
				}
				body.waitClosed(t, tc.name)
			})
		}
	})

	t.Run("nil request body is not mutated", func(t *testing.T) {
		var sawNilBody bool
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawNilBody = r.Body == nil
			w.WriteHeader(http.StatusOK)
		})
		srv := httptest.NewServer(h)
		defer srv.Close()

		for _, tc := range []struct {
			name string
			rt   http.RoundTripper
			url  string
		}{
			{"tcp", http.DefaultTransport, srv.URL},
			{"in-process", client.InProcess(h), "http://shiki/nil-body"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sawNilBody = false
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := tc.rt.RoundTrip(req)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if req.Body != nil {
					t.Errorf("%s: caller req.Body mutated to %T, want nil", tc.name, req.Body)
				}
				if sawNilBody {
					t.Errorf("%s: handler saw nil r.Body, want non-nil", tc.name)
				}
			})
		}
	})

	t.Run("handler panic closes body", func(t *testing.T) {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("boom")
		})
		srv := httptest.NewServer(h)
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		defer srv.Close()

		for _, tc := range []struct {
			name string
			rt   http.RoundTripper
			url  string
		}{
			{"tcp", http.DefaultTransport, srv.URL},
			{"in-process", client.InProcess(h), "http://shiki/panic"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := newTrackingBody("fictional payload")
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.url, body)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := tc.rt.RoundTrip(req)
				if err == nil {
					_, readErr := io.ReadAll(resp.Body)
					resp.Body.Close()
					if readErr == nil {
						t.Fatalf("%s: expected error reading panicked response body", tc.name)
					}
				}
				body.waitClosed(t, tc.name)
			})
		}
	})

	t.Run("in-flight cancellation closes body without race", func(t *testing.T) {
		entered := make(chan struct{})
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-r.Context().Done()
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		body := newTrackingBody("fictional payload")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://shiki/cancel", body)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-entered
			cancel()
		}()
		resp, err := client.InProcess(h).RoundTrip(req)
		if !errors.Is(err, context.Canceled) {
			if resp != nil {
				resp.Body.Close()
			}
			t.Fatalf("RoundTrip err = %v, want context.Canceled", err)
		}
		body.waitClosed(t, "in-process")
	})
}

// TestExportBackupNeedsSkippedCount: an export without the count of manga
// left out is an error, not a complete backup.
func TestExportBackupNeedsSkippedCount(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

// TestInProcessCloseOnContextDoneShortBody verifies that ending a streaming
// response via CloseOnContextDone reports io.ErrUnexpectedEOF when Content-Length
// was declared and fewer bytes were written, while a response without
// Content-Length still ends with io.EOF.
func TestInProcessCloseOnContextDoneShortBody(t *testing.T) {
	t.Parallel()
	stop := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		if pipe, ok := w.(interface {
			CloseOnContextDone(context.Context) func() bool
		}); ok {
			defer pipe.CloseOnContextDone(ctx)()
		}
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("12345"))
	})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://shiki/export", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.InProcess(h).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	close(stop)
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read cut-short body: err = %v, want io.ErrUnexpectedEOF", err)
	}
}
