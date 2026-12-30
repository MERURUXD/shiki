package httpapi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/images"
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

type siteTimeoutPluginError struct {
	pe *plugin.Error
}

func (e siteTimeoutPluginError) Error() string        { return e.pe.Error() }
func (e siteTimeoutPluginError) Unwrap() error        { return e.pe }
func (e siteTimeoutPluginError) Is(target error) bool { return target == plugin.ErrTimeout }

func TestPluginBadReplyMapsToBadGateway(t *testing.T) {
	t.Parallel()
	timeoutPE := &plugin.Error{Plugin: "slow", Code: "timeout", Message: "search did not finish in time"}
	siteTimeoutPE := &plugin.Error{Plugin: "slowsite", Code: "http", Message: "site did not answer"}
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantMsg    string
		forbidBody string
	}{
		{
			name:       "bad_reply maps to 502 upstream",
			err:        &plugin.Error{Plugin: "badjson", Code: "bad_reply", Message: "bad reply: invalid character"},
			wantStatus: http.StatusBadGateway,
			wantCode:   api.CodeUpstream,
		},
		{
			name:       "timeout maps to 504 upstream",
			err:        timeoutPE,
			wantStatus: http.StatusGatewayTimeout,
			wantCode:   api.CodeUpstream,
			wantMsg:    timeoutPE.Error(),
		},
		{
			name: "siteTimeout matching plugin.ErrTimeout with non-timeout code maps to 504 upstream",
			err: siteTimeoutPluginError{
				pe: siteTimeoutPE,
			},
			wantStatus: http.StatusGatewayTimeout,
			wantCode:   api.CodeUpstream,
			wantMsg:    siteTimeoutPE.Error(),
		},
		{
			name:       "wrapped plugin.ErrTimeout without plugin.Error maps to 504 upstream with safe message",
			err:        fmt.Errorf("fetch https://internal.example/secret/path: %w", plugin.ErrTimeout),
			wantStatus: http.StatusGatewayTimeout,
			wantCode:   api.CodeUpstream,
			wantMsg:    "upstream request timed out",
			forbidBody: "internal.example",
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
			if tc.wantMsg != "" && e.Message != tc.wantMsg {
				t.Fatalf("message = %q, want %q", e.Message, tc.wantMsg)
			}
			if tc.forbidBody != "" && strings.Contains(w.Body.String(), tc.forbidBody) {
				t.Fatalf("response body leaked raw error detail %q: %q", tc.forbidBody, w.Body.String())
			}
			if logs.Len() != 0 {
				t.Fatalf("unexpected internal error log: %q", logs.String())
			}
		})
	}
}

func TestShutdownErrorsMapToServiceUnavailableInternal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
	}{
		{name: "plugin.ErrClosed", err: plugin.ErrClosed},
		{name: "wrapped plugin.ErrClosed", err: fmt.Errorf("call plugin: %w", plugin.ErrClosed)},
		{name: "images.ErrStopped", err: images.ErrStopped},
		{name: "wrapped images.ErrStopped", err: fmt.Errorf("fetch image: %w", images.ErrStopped)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			s := &server{log: slog.New(slog.NewTextHandler(&logs, nil))}
			w := httptest.NewRecorder()
			s.handle(func(http.ResponseWriter, *http.Request) error {
				return tc.err
			})(w, httptest.NewRequest("GET", "/api/v1/manga/1/cover", nil))
			var e api.Error
			if w.Code != http.StatusServiceUnavailable || json.Unmarshal(w.Body.Bytes(), &e) != nil {
				t.Fatalf("got %d %q, want 503 api.Error", w.Code, w.Body.String())
			}
			if e.Code != api.CodeInternal {
				t.Fatalf("code = %q, want %q (not %q)", e.Code, api.CodeInternal, api.CodeUnavailable)
			}
			if e.Message != errStopping.msg {
				t.Fatalf("message = %q, want %q", e.Message, errStopping.msg)
			}
			if logs.Len() != 0 {
				t.Fatalf("unexpected internal error log: %q", logs.String())
			}
		})
	}
}

func TestDecodeJSONReadDeadlineReturnsRequestTimeout(t *testing.T) {
	old := jsonBodyTimeout
	jsonBodyTimeout = 100 * time.Millisecond
	t.Cleanup(func() { jsonBodyTimeout = old })

	var logs syncBuffer
	s := &server{log: slog.New(slog.NewTextHandler(&logs, nil))}
	ts := httptest.NewServer(s.handle(func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Name string `json:"name"`
		}
		return decodeJSON(w, r, &req)
	}))
	t.Cleanup(ts.Close)

	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Send an incomplete JSON body and hold the connection open until jsonBodyTimeout fires.
	if _, err := fmt.Fprint(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"name\":\"slow"); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response after read deadline: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status = %d, want %d; body=%q", resp.StatusCode, http.StatusRequestTimeout, body)
	}
	var e api.Error
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("unmarshal error body %q: %v", body, err)
	}
	if e.Code != api.CodeInvalid || e.Message != "request body read timed out" {
		t.Fatalf("error = %+v, want code %q message %q", e, api.CodeInvalid, "request body read timed out")
	}
	if strings.Contains(string(body), "read tcp") {
		t.Fatalf("response body leaked TCP address: %q", body)
	}
	if logs.String() != "" {
		t.Fatalf("unexpected internal error log: %q", logs.String())
	}
}

func TestDecodeOptionalEmptyJSONReadDeadlineReturnsRequestTimeout(t *testing.T) {
	old := jsonBodyTimeout
	jsonBodyTimeout = 100 * time.Millisecond
	t.Cleanup(func() { jsonBodyTimeout = old })

	cases := []struct {
		name    string
		handler func(http.ResponseWriter, *http.Request) error
		payload string
	}{
		{
			name: "decodeOptionalEmptyJSON incomplete body",
			handler: func(w http.ResponseWriter, r *http.Request) error {
				return decodeOptionalEmptyJSON(w, r)
			},
			payload: "{",
		},
		{
			name: "decodeOptionalEmptyJSON stall after object",
			handler: func(w http.ResponseWriter, r *http.Request) error {
				return decodeOptionalEmptyJSON(w, r)
			},
			payload: "{}",
		},
		{
			name: "decodeJSON stall after object",
			handler: func(w http.ResponseWriter, r *http.Request) error {
				var req struct {
					Name string `json:"name"`
				}
				return decodeJSON(w, r, &req)
			},
			payload: `{"name":"ok"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs syncBuffer
			s := &server{log: slog.New(slog.NewTextHandler(&logs, nil))}
			ts := httptest.NewServer(s.handle(tc.handler))
			t.Cleanup(ts.Close)

			conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n%s", tc.payload); err != nil {
				t.Fatal(err)
			}
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("no response after read deadline: %v", err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("status = %d, want %d; body=%q", resp.StatusCode, http.StatusRequestTimeout, body)
			}
			var e api.Error
			if err := json.Unmarshal(body, &e); err != nil {
				t.Fatalf("unmarshal error body %q: %v", body, err)
			}
			if e.Code != api.CodeInvalid || e.Message != "request body read timed out" {
				t.Fatalf("error = %+v, want code %q message %q", e, api.CodeInvalid, "request body read timed out")
			}
			if strings.Contains(string(body), "read tcp") {
				t.Fatalf("response body leaked TCP address: %q", body)
			}
			if logs.String() != "" {
				t.Fatalf("unexpected internal error log: %q", logs.String())
			}
		})
	}
}

func TestDecodeJSONTrailingData(t *testing.T) {
	t.Parallel()

	t.Run("decodeJSON valid with trailing whitespace", func(t *testing.T) {
		t.Parallel()
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{\"name\":\"ok\"} \t\r\n "))
		var req struct {
			Name string `json:"name"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			t.Fatalf("decodeJSON = %v, want nil", err)
		}
		if req.Name != "ok" {
			t.Fatalf("req.Name = %q, want %q", req.Name, "ok")
		}
		if len(w.deadlines) != 2 || w.deadlines[0].IsZero() || !w.deadlines[1].IsZero() {
			t.Fatalf("deadlines = %v, want [non-zero, zero]", w.deadlines)
		}
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "second json object", body: `{"name":"ok"}{"unknown":true}`},
		{name: "trailing string", body: `{"name":"ok"}"x"`},
		{name: "trailing null", body: `{"name":"ok"}null`},
		{name: "trailing garbage", body: `{"name":"ok"} trailing-garbage`},
	} {
		t.Run("decodeJSON rejects "+tc.name, func(t *testing.T) {
			t.Parallel()
			w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			var req struct {
				Name string `json:"name"`
			}
			err := decodeJSON(w, r, &req)
			var he *httpError
			if !errors.As(err, &he) || he.status != http.StatusBadRequest || he.code != api.CodeInvalid {
				t.Fatalf("decodeJSON(%q) = %v, want 400 %q", tc.body, err, api.CodeInvalid)
			}
			if len(w.deadlines) != 1 || w.deadlines[0].IsZero() {
				t.Fatalf("deadlines = %v, want single non-zero deadline (not cleared on error)", w.deadlines)
			}
		})
	}

	t.Run("decodeJSON oversized trailing whitespace returns MaxBytesError", func(t *testing.T) {
		t.Parallel()
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"ok"}`+strings.Repeat(" ", maxJSONBody)))
		var req struct {
			Name string `json:"name"`
		}
		err := decodeJSON(w, r, &req)
		var mbe *http.MaxBytesError
		if !errors.As(err, &mbe) {
			t.Fatalf("decodeJSON(oversized trailing) = %v, want *http.MaxBytesError", err)
		}
		if len(w.deadlines) != 1 || w.deadlines[0].IsZero() {
			t.Fatalf("deadlines = %v, want single non-zero deadline (not cleared on error)", w.deadlines)
		}
	})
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
