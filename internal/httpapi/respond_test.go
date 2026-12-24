package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/plugin"
)

// TestServeContentErrorsAreAPIErrors: the ranges and preconditions
// http.ServeContent refuses come back as api.Error like any other failure,
// while successes and 304 pass untouched.
func TestServeContentErrorsAreAPIErrors(t *testing.T) {
	t.Parallel()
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

// TestWriteJSONEncodeFailure: a value JSON cannot write, here a time past
// the year 9999, is a logged 500 rather than a 200 with an empty body,
// even when the handler does not pass writeJSON's error on.
func TestWriteJSONEncodeFailure(t *testing.T) {
	t.Parallel()
	far := struct{ At time.Time }{time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}
	var logs bytes.Buffer
	s := &server{log: slog.New(slog.NewTextHandler(&logs, nil))}
	for name, fn := range map[string]func(http.ResponseWriter, *http.Request) error{
		"returned": func(w http.ResponseWriter, _ *http.Request) error { return writeJSON(w, http.StatusOK, far) },
		"ignored": func(w http.ResponseWriter, _ *http.Request) error {
			writeJSON(w, http.StatusOK, far)
			return nil
		},
	} {
		logs.Reset()
		w := httptest.NewRecorder()
		s.handle(fn)(w, httptest.NewRequest("GET", "/x", nil))
		var e api.Error
		if w.Code != http.StatusInternalServerError || json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Code != api.CodeInternal {
			t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
		}
		if name == "returned" && !strings.Contains(logs.String(), "year outside of range") {
			t.Errorf("%s: not logged: %q", name, logs.String())
		}
	}
	w := httptest.NewRecorder()
	if err := writeJSON(w, http.StatusCreated, struct{ A int }{1}); err != nil || w.Code != http.StatusCreated ||
		w.Body.String() != "{\"A\":1}\n" || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("ok: %v %d %q", err, w.Code, w.Body.String())
	}
}

func TestPluginBadReplyMapsToBadGateway(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{
			name:       "bad_reply maps to 502 upstream",
			err:        &plugin.Error{Plugin: "badjson", Code: "bad_reply", Message: "bad reply: invalid character"},
			wantStatus: http.StatusBadGateway,
			wantCode:   api.CodeUpstream,
		},
		{
			name:       "timeout maps to 504 upstream",
			err:        &plugin.Error{Plugin: "slow", Code: "timeout", Message: "search did not finish in time"},
			wantStatus: http.StatusGatewayTimeout,
			wantCode:   api.CodeUpstream,
		},
		{
			name:       "unsupported maps to 400 invalid",
			err:        &plugin.Error{Plugin: "simple", Code: "unsupported", Message: "not supported"},
			wantStatus: http.StatusBadRequest,
			wantCode:   api.CodeInvalid,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			s := &server{log: slog.New(slog.NewTextHandler(&logs, nil))}
			w := httptest.NewRecorder()
			s.handle(func(http.ResponseWriter, *http.Request) error {
				return tc.err
			})(w, httptest.NewRequest("POST", "/api/v1/sources/1/browse", nil))
			var e api.Error
			if w.Code != tc.wantStatus || json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Code != tc.wantCode {
				t.Fatalf("got %d %q, want status %d code %q", w.Code, w.Body.String(), tc.wantStatus, tc.wantCode)
			}
			if logs.Len() != 0 {
				t.Fatalf("unexpected internal error log: %q", logs.String())
			}
		})
	}
}

// BenchmarkWriteJSON writes small and library-sized answers.
//
//	go test ./internal/httpapi -run '^$' -bench WriteJSON -benchmem -count 6
func BenchmarkWriteJSON(b *testing.B) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	library := func(n int) api.Library {
		lib := api.Library{Categories: []api.Category{{ID: 1, Name: "Reading"}, {ID: 2, Name: "Later", Sort: 1}}}
		for i := range n {
			id := int64(i + 1)
			lib.Entries = append(lib.Entries, api.LibraryEntry{
				MangaSummary: api.MangaSummary{
					Manga: api.Manga{ID: id, SourceID: 7, URL: fmt.Sprintf("/comic/%d", i), Title: fmt.Sprintf("Manga title %d", i),
						Author: "Author", Artist: "Artist", Description: strings.Repeat("A description of the manga. ", 8),
						Genres: []string{"Action", "Comedy", "Drama"}, Status: 1, ThumbnailURL: fmt.Sprintf("https://example.com/cover/%d.jpg", i),
						Cover: fmt.Sprintf("/api/v1/manga/%d/cover?v=abcdef", id), Initialized: true},
					InLibrary: true, ChapterCount: 100, UnreadCount: 50, LastReadAt: &at,
					LastReadChapter:  &api.ChapterRef{ID: id * 100, Name: "Chapter 50", Number: 50},
					LatestFetchedAt:  &at,
					LatestUploadedAt: &at,
				},
				AddedAt:    at,
				Categories: []int64{1},
			})
		}
		return lib
	}
	for _, tc := range []struct {
		name string
		v    any
	}{
		{"small", api.Error{Code: api.CodeNotFound, Message: "not found"}},
		{"library-500", library(500)},
		{"library-3000", library(3000)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			w := discardResponse{http.Header{}}
			b.ReportAllocs()
			for b.Loop() {
				writeJSON(w, http.StatusOK, tc.v)
			}
		})
	}
}

type discardResponse struct{ h http.Header }

func (d discardResponse) Header() http.Header         { return d.h }
func (d discardResponse) Write(b []byte) (int, error) { return len(b), nil }
func (d discardResponse) WriteHeader(int)             {}
