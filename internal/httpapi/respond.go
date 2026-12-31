package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/sources"
)

const maxJSONBody = 1 << 20

var jsonBodyTimeout = 30 * time.Second

// jsonBuffers holds the buffers answers are encoded into, so that a value
// JSON cannot write fails before the status is sent. Buffers past
// maxPooledJSON, a library of thousands of manga, are left to the
// collector.
var jsonBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

const maxPooledJSON = 4 << 20

// writeJSON writes v as the answer. If v cannot be encoded, such as a
// time past the year 9999, it answers 500 instead and returns an
// *answeredError for handle to log.
func writeJSON(w http.ResponseWriter, status int, v any) error {
	buf := jsonBuffers.Get().(*bytes.Buffer)
	defer func() {
		if buf.Cap() <= maxPooledJSON {
			buf.Reset()
			jsonBuffers.Put(buf)
		}
	}()
	if err := json.NewEncoder(buf).Encode(v); err != nil {
		writeError(w, http.StatusInternalServerError, api.CodeInternal, "internal error")
		return &answeredError{fmt.Errorf("encode %T: %w", v, err)}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
	return nil
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	_ = writeJSON(w, status, api.Error{Code: code, Message: msg})
}

// answeredError is a failure whose answer was already sent.
type answeredError struct{ err error }

func (e *answeredError) Error() string { return e.err.Error() }
func (e *answeredError) Unwrap() error { return e.err }

// serveContent is http.ServeContent with the failures it answers itself,
// an unsatisfiable range or a failed precondition, sent as api.Error like
// every other.
func serveContent(w http.ResponseWriter, r *http.Request, modtime time.Time, content io.ReadSeeker) {
	http.ServeContent(&contentErrors{ResponseWriter: w}, r, "", modtime, content)
}

type contentErrors struct {
	http.ResponseWriter
	failed bool
}

func (w *contentErrors) WriteHeader(status int) {
	if status < 400 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.failed = true
	code := api.CodeInvalid
	switch {
	case status == http.StatusPreconditionFailed:
		code = api.CodeConflict
	case status >= 500:
		code = api.CodeInternal
	}
	writeError(w.ResponseWriter, status, code, http.StatusText(status))
}

// Write drops ServeContent's plain-text message after an error.
func (w *contentErrors) Write(b []byte) (int, error) {
	if w.failed {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

// ReadFrom keeps the underlying writer's sendfile path for large files.
func (w *contentErrors) ReadFrom(r io.Reader) (int64, error) {
	if w.failed {
		return io.Copy(io.Discard, r)
	}
	return io.Copy(w.ResponseWriter, r)
}

// httpError carries a status and code chosen by a handler.
type httpError struct {
	status int
	code   string
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func badRequest(format string, args ...any) error {
	return &httpError{http.StatusBadRequest, api.CodeInvalid, fmt.Sprintf(format, args...)}
}

var errForbidden = &httpError{http.StatusForbidden, api.CodeForbidden, "not allowed"}

// handle adapts a function returning an error, mapping domain errors to
// statuses in one place. Internal errors are logged, not shown to clients.
func (s *server) handle(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := fn(w, r)
		if err == nil {
			return
		}
		var he *httpError
		var mbe *http.MaxBytesError
		var tmr *tooManyRequests
		var changed *sources.KeyChangedError
		var answered *answeredError
		switch {
		case errors.As(err, &answered):
			s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		case errors.As(err, &he):
			writeError(w, he.status, he.code, he.msg)
		case errors.As(err, &tmr):
			tmr.write(w)
		case errors.As(err, &mbe):
			writeError(w, http.StatusRequestEntityTooLarge, api.CodeTooLarge, "request body too large")
		// Ahead of the kinds these wrap: a failed download of the key, and
		// a conflict.
		case errors.Is(err, sources.ErrNoPublicKey):
			writeError(w, http.StatusBadRequest, api.CodeNoPublicKey, err.Error())
		case errors.As(err, &changed):
			writeJSON(w, http.StatusConflict, api.Error{Code: api.CodeKeyChanged, Message: err.Error(), KeyChange: &api.KeyChange{
				RepoID:    changed.RepoID,
				PublicKey: sources.FormatPublicKey(changed.Pinned), Fingerprint: sources.Fingerprint(changed.Pinned),
				NewPublicKey: sources.FormatPublicKey(changed.Published), NewFingerprint: sources.Fingerprint(changed.Published),
			}})
		case errors.Is(err, model.ErrNotFound):
			writeError(w, http.StatusNotFound, api.CodeNotFound, err.Error())
		case errors.Is(err, sources.ErrDownloadChanged):
			writeError(w, http.StatusConflict, api.CodeDownloadChanged, err.Error())
		case errors.Is(err, sources.ErrDownloadUnreadable):
			writeError(w, http.StatusServiceUnavailable, api.CodeDownloadUnreadable, err.Error())
		case errors.Is(err, model.ErrConflict):
			writeError(w, http.StatusConflict, api.CodeConflict, err.Error())
		case errors.Is(err, model.ErrInvalid), errors.Is(err, plugin.ErrUnsupported):
			writeError(w, http.StatusBadRequest, api.CodeInvalid, err.Error())
		case errors.Is(err, model.ErrUnavailable):
			writeError(w, http.StatusServiceUnavailable, api.CodeUnavailable, err.Error())
		case errors.Is(err, plugin.ErrClosed), errors.Is(err, images.ErrStopped):
			writeError(w, errStopping.status, errStopping.code, errStopping.msg)
		case r.Context().Err() != nil && errors.Is(err, r.Context().Err()):
			// Client went away; nothing useful to send.
		case isUpstream(err):
			status, msg, _ := upstreamError(err)
			writeError(w, status, api.CodeUpstream, msg)
		default:
			s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
			writeError(w, http.StatusInternalServerError, api.CodeInternal, "internal error")
		}
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return decodeJSONBody(w, r, v, false)
}

func decodeOptionalEmptyJSON(w http.ResponseWriter, r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	var req struct{}
	return decodeJSONBody(w, r, &req, true)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, v any, allowEmpty bool) error {
	// A JSON body is small; a client trickling it in is holding the
	// connection, not uploading. The whole body, including any trailing
	// whitespace after the JSON value, is read under a deadline. Once it is
	// all in, the deadline is lifted: net/http keeps reading in the
	// background to notice a client leaving, and a deadline firing there
	// would cancel the request. If it is not all in, the deadline stays, so
	// net/http gives up draining the rest and closes the connection.
	// Without a network connection underneath (in-process transport) there
	// is no deadline.
	body := http.MaxBytesReader(w, r.Body, maxJSONBody)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	rc := http.NewResponseController(w)
	deadline := rc.SetReadDeadline(time.Now().Add(jsonBodyTimeout)) == nil
	err := dec.Decode(v)
	if allowEmpty && errors.Is(err, io.EOF) {
		err = nil
	} else if err == nil {
		if _, err = dec.Token(); errors.Is(err, io.EOF) {
			err = nil
		} else if err == nil {
			err = errors.New("trailing data after JSON value")
		}
	}
	if err == nil && deadline {
		err = rc.SetReadDeadline(time.Time{})
	}
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe):
		return err
	case errors.Is(err, os.ErrDeadlineExceeded):
		return &httpError{http.StatusRequestTimeout, api.CodeInvalid, "request body read timed out"}
	case err != nil:
		return badRequest("bad JSON body: %v", err)
	}
	return nil
}

func pathID(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		return 0, badRequest("bad %s", name)
	}
	return id, nil
}

func isUpstream(err error) bool {
	_, _, ok := upstreamError(err)
	return ok
}
