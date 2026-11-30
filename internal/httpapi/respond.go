package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
)

const maxJSONBody = 1 << 20

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, api.Error{Code: code, Message: msg})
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
		switch {
		case errors.As(err, &he):
			writeError(w, he.status, he.code, he.msg)
		case errors.As(err, &mbe):
			writeError(w, http.StatusRequestEntityTooLarge, api.CodeTooLarge, "request body too large")
		case errors.Is(err, model.ErrNotFound):
			writeError(w, http.StatusNotFound, api.CodeNotFound, err.Error())
		case errors.Is(err, model.ErrConflict):
			writeError(w, http.StatusConflict, api.CodeConflict, err.Error())
		case errors.Is(err, model.ErrInvalid), errors.Is(err, plugin.ErrUnsupported):
			writeError(w, http.StatusBadRequest, api.CodeInvalid, err.Error())
		case errors.Is(err, model.ErrUnavailable):
			writeError(w, http.StatusServiceUnavailable, api.CodeUnavailable, err.Error())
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
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return err
		}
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
