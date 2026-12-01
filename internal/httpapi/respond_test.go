package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
)

// TestServeContentErrorsAreAPIErrors: the ranges and preconditions
// http.ServeContent refuses come back as api.Error like any other failure,
// while successes and 304 pass untouched.
func TestServeContentErrorsAreAPIErrors(t *testing.T) {
	mod := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	serve := func(h http.Header) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/x", nil)
		for k, v := range h {
			r.Header[k] = v
		}
		w := httptest.NewRecorder()
		w.Header().Set("ETag", `"e"`)
		serveContent(w, r, mod, bytes.NewReader([]byte("0123456789")))
		return w
	}
	for name, tc := range map[string]struct {
		h      http.Header
		status int
		code   string
	}{
		"range":        {http.Header{"Range": {"bytes=100-"}}, http.StatusRequestedRangeNotSatisfiable, api.CodeInvalid},
		"precondition": {http.Header{"If-Match": {`"other"`}}, http.StatusPreconditionFailed, api.CodeConflict},
	} {
		w := serve(tc.h)
		var e api.Error
		if w.Code != tc.status || json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Code != tc.code {
			t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
		}
	}
	broken := httptest.NewRecorder()
	serveContent(broken, httptest.NewRequest("GET", "/x", nil), mod, brokenContent{})
	if e := (api.Error{}); broken.Code != 500 || json.Unmarshal(broken.Body.Bytes(), &e) != nil || e.Code != api.CodeInternal {
		t.Errorf("unreadable content: %d %q", broken.Code, broken.Body.String())
	}
	if w := serve(nil); w.Code != 200 || w.Body.String() != "0123456789" {
		t.Errorf("whole: %d %q", w.Code, w.Body.String())
	}
	if w := serve(http.Header{"If-None-Match": {`"e"`}}); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Errorf("not modified: %d %q", w.Code, w.Body.String())
	}
}

type brokenContent struct{}

func (brokenContent) Read([]byte) (int, error)       { return 0, errors.New("broken") }
func (brokenContent) Seek(int64, int) (int64, error) { return 0, errors.New("broken") }
