package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

// InProcess returns a RoundTripper that serves requests by calling h
// directly, with no listener or socket. Response bodies stream, so event
// streams work as they do over TCP. Embedding hosts use it with a Shiki
// handler in embedded mode, which no other process can then reach.
func InProcess(h http.Handler) http.RoundTripper { return inProcess{h} }

type inProcess struct{ h http.Handler }

func (t inProcess) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if req.Body == nil {
		req.Body = http.NoBody
	}
	ctx, cancel := context.WithCancel(req.Context())
	sreq := req.Clone(ctx)
	sreq.RequestURI = req.URL.RequestURI()
	sreq.RemoteAddr = "in-process"
	if sreq.Host == "" {
		sreq.Host = req.URL.Host
	}

	pr, pw := io.Pipe()
	// Cancel the pipe even after RoundTrip hands its reader to the caller.
	stopCancellation := context.AfterFunc(sreq.Context(), func() {
		pw.CloseWithError(sreq.Context().Err())
	})
	w := &pipeResponse{header: http.Header{}, body: pw, request: ctx, ready: make(chan struct{}), declared: -1, head: req.Method == "HEAD"}
	go func() {
		defer cancel()
		defer stopCancellation()
		defer func() {
			if p := recover(); p != nil {
				w.start(http.StatusInternalServerError)
				pw.CloseWithError(fmt.Errorf("client: handler panicked: %v", p))
				return
			}
			w.start(http.StatusOK)
			if err := sreq.Context().Err(); err != nil {
				pw.CloseWithError(err)
				return
			}
			// A body short of its declared length is cut off, as a TCP
			// client would see it.
			if w.declared >= 0 && w.written < w.declared && w.hasBody() {
				pw.CloseWithError(io.ErrUnexpectedEOF)
				return
			}
			pw.Close()
		}()
		defer w.closeDeadline()
		t.h.ServeHTTP(w, sreq)
	}()

	select {
	case <-w.ready:
	case <-req.Context().Done():
		pr.CloseWithError(req.Context().Err())
		cancel()
		return nil, req.Context().Err()
	}
	resp := &http.Response{
		Status:        fmt.Sprintf("%d %s", w.status, http.StatusText(w.status)),
		StatusCode:    w.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        w.sent,
		Body:          &pipeBody{PipeReader: pr, cancel: cancel},
		ContentLength: w.declared,
		Request:       req,
	}
	// As over TCP, these responses have no body whatever the handler wrote.
	if !w.hasBody() {
		pr.Close()
		resp.Body = http.NoBody
		if !bodyAllowed(w.status) {
			resp.ContentLength = 0
			resp.Header.Del("Content-Length")
			resp.Header.Del("Transfer-Encoding")
		}
	}
	return resp, nil
}

type pipeBody struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (b *pipeBody) Close() error {
	// Closing the reader unblocks writes. Cancel also wakes idle handlers.
	defer b.cancel()
	return b.PipeReader.Close()
}

// pipeResponse is the handler's side of an in-process response. Writes
// block until the client reads, which is what flushing means here.
type pipeResponse struct {
	header  http.Header
	sent    http.Header
	body    *io.PipeWriter
	request context.Context
	once    sync.Once
	ready   chan struct{}
	status  int
	// declared is the Content-Length the handler set, or -1.
	declared, written int64
	head              bool

	deadlineMu      sync.Mutex
	deadlineTimer   *time.Timer
	deadlineGen     uint64
	deadlineExpired bool
	deadlineClosed  bool
}

func (w *pipeResponse) Header() http.Header { return w.header }

func (w *pipeResponse) start(status int) {
	w.once.Do(func() {
		w.status, w.sent = status, w.header.Clone()
		if n, err := strconv.ParseInt(w.sent.Get("Content-Length"), 10, 64); err == nil && n >= 0 {
			w.declared = n
		}
		close(w.ready)
	})
}

func (w *pipeResponse) WriteHeader(status int) {
	if status >= 100 && status < 200 {
		return
	}
	w.start(status)
}

// Write behaves as net/http's does: a body is refused on a status that has
// none and dropped for a HEAD request.
func (w *pipeResponse) Write(b []byte) (int, error) {
	w.start(http.StatusOK)
	if !bodyAllowed(w.status) {
		return 0, http.ErrBodyNotAllowed
	}
	if w.head {
		return len(b), nil
	}
	if w.declared >= 0 && w.written+int64(len(b)) > w.declared {
		return 0, http.ErrContentLength
	}
	if w.isDeadlineExpired() {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := w.body.Write(b)
	w.written += int64(n)
	if errors.Is(err, io.ErrClosedPipe) && w.isDeadlineExpired() {
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}

func bodyAllowed(status int) bool {
	return status != http.StatusNoContent && status != http.StatusNotModified
}

func (w *pipeResponse) hasBody() bool { return !w.head && bodyAllowed(w.status) }

func (w *pipeResponse) Flush() { w.start(http.StatusOK) }

// CloseOnContextDone lets a streaming handler end a blocked write when the
// stream ends independently of the request. Preserve request cancellation errors.
func (w *pipeResponse) CloseOnContextDone(ctx context.Context) func() bool {
	return context.AfterFunc(ctx, func() { w.body.CloseWithError(w.request.Err()) })
}

// SetWriteDeadline implements http.ResponseController's write deadline hook.
// When the deadline expires, any blocked or subsequent Write fails with
// os.ErrDeadlineExceeded and the pipe closes so the client observes the break.
// A zero deadline clears any pending timer so idle streams stay open.
func (w *pipeResponse) SetWriteDeadline(deadline time.Time) error {
	w.deadlineMu.Lock()
	w.deadlineGen++
	gen := w.deadlineGen
	if w.deadlineTimer != nil {
		w.deadlineTimer.Stop()
		w.deadlineTimer = nil
	}
	if w.deadlineClosed || w.deadlineExpired || deadline.IsZero() {
		w.deadlineMu.Unlock()
		return nil
	}
	d := time.Until(deadline)
	if d <= 0 {
		err := w.request.Err()
		if err == nil {
			w.deadlineExpired = true
			err = os.ErrDeadlineExceeded
		}
		w.deadlineMu.Unlock()
		w.body.CloseWithError(err)
		return nil
	}
	w.deadlineTimer = time.AfterFunc(d, func() {
		w.onWriteDeadline(gen)
	})
	w.deadlineMu.Unlock()
	return nil
}

func (w *pipeResponse) onWriteDeadline(gen uint64) {
	w.deadlineMu.Lock()
	if w.deadlineClosed || w.deadlineGen != gen {
		w.deadlineMu.Unlock()
		return
	}
	w.deadlineTimer = nil
	err := w.request.Err()
	if err == nil {
		w.deadlineExpired = true
		err = os.ErrDeadlineExceeded
	}
	w.deadlineMu.Unlock()
	w.body.CloseWithError(err)
}

func (w *pipeResponse) closeDeadline() {
	w.deadlineMu.Lock()
	w.deadlineClosed = true
	w.deadlineGen++
	if w.deadlineTimer != nil {
		w.deadlineTimer.Stop()
		w.deadlineTimer = nil
	}
	w.deadlineMu.Unlock()
}

func (w *pipeResponse) isDeadlineExpired() bool {
	w.deadlineMu.Lock()
	expired := w.deadlineExpired
	w.deadlineMu.Unlock()
	return expired
}
