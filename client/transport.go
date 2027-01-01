package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
)

// InProcess returns a RoundTripper that serves requests by calling h
// directly, with no listener or socket. Response bodies stream, so event
// streams work as they do over TCP. Embedding hosts use it with a Shiki
// handler in embedded mode, which no other process can then reach.
func InProcess(h http.Handler) http.RoundTripper { return inProcess{h} }

type inProcess struct{ h http.Handler }

func (t inProcess) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	if req.URL == nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errors.New("http: nil Request.URL")
	}
	ctx, cancel := context.WithCancel(req.Context())
	sreq := req.Clone(ctx)
	if sreq.Method == "" {
		sreq.Method = http.MethodGet
	}
	if sreq.Body == nil {
		sreq.Body = http.NoBody
	}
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
			if w.declared >= 0 && w.written.Load() < w.declared && w.hasBody() {
				pw.CloseWithError(io.ErrUnexpectedEOF)
				return
			}
			pw.Close()
		}()
		defer sreq.Body.Close()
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
	declared int64
	written  atomic.Int64
	head     bool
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
	if w.declared >= 0 && w.written.Load()+int64(len(b)) > w.declared {
		return 0, http.ErrContentLength
	}
	n, err := w.body.Write(b)
	w.written.Add(int64(n))
	return n, err
}

func bodyAllowed(status int) bool {
	return status != http.StatusNoContent && status != http.StatusNotModified
}

func (w *pipeResponse) hasBody() bool { return !w.head && bodyAllowed(w.status) }

func (w *pipeResponse) Flush() { w.start(http.StatusOK) }

// CloseOnContextDone lets a streaming handler end a blocked write when the
// stream ends independently of the request. Preserve request cancellation errors
// and report io.ErrUnexpectedEOF if a declared Content-Length body is cut short.
func (w *pipeResponse) CloseOnContextDone(ctx context.Context) func() bool {
	return context.AfterFunc(ctx, func() {
		err := w.request.Err()
		if err == nil {
			select {
			case <-w.ready:
				if w.declared >= 0 && w.written.Load() < w.declared && w.hasBody() {
					err = io.ErrUnexpectedEOF
				}
			default:
			}
		}
		w.body.CloseWithError(err)
	})
}
