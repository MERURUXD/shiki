package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
)

func TestWorkMarksAdultSourcesEmptyArray(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin := e.setupAdmin().AccessToken

	var raw json.RawMessage
	e.want(http.StatusOK, http.MethodGet, "/api/v1/work-marks", admin, nil, &raw)

	body := string(raw)
	if !strings.Contains(body, `"adultSources":[]`) {
		t.Fatalf("GET /api/v1/work-marks body = %s, want %q", body, `"adultSources":[]`)
	}
	if strings.Contains(body, `"adultSources":null`) {
		t.Fatalf("GET /api/v1/work-marks body = %s, must not contain %q", body, `"adultSources":null`)
	}
}

func TestDownloadMaintenanceEmptyAndInvalidBodies(t *testing.T) {
	t.Parallel()

	endpoints := []struct {
		name       string
		path       string
		wantStatus int
	}{
		{name: "verify", path: "/api/v1/downloads/verify", wantStatus: http.StatusAccepted},
		{name: "forget-missing", path: "/api/v1/downloads/forget-missing", wantStatus: http.StatusOK},
	}

	bodyCases := []struct {
		name    string
		body    any
		wantErr bool
	}{
		{name: "empty body", body: nil},
		{name: "whitespace body", body: " \t\r\n "},
		{name: "empty json object", body: "{}"},
		{name: "empty json object with trailing whitespace", body: "{} \r\n\t"},
		{name: "malformed json", body: "{", wantErr: true},
		{name: "non-object json", body: "[]", wantErr: true},
		{name: "unknown field", body: `{"foo":1}`, wantErr: true},
		{name: "trailing json object", body: `{}{"force":true}`, wantErr: true},
		{name: "trailing garbage", body: `{} garbage`, wantErr: true},
	}

	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			t.Parallel()
			for _, tc := range bodyCases {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					e, _ := newDownloadsEnv(t)
					admin := e.setupAdmin().AccessToken
					if tc.wantErr {
						var ae api.Error
						e.want(http.StatusBadRequest, http.MethodPost, ep.path, admin, tc.body, &ae)
						if ae.Code != api.CodeInvalid {
							t.Fatalf("POST %s (%s): error code = %q, want %q (message: %q)", ep.path, tc.name, ae.Code, api.CodeInvalid, ae.Message)
						}
						return
					}
					e.want(ep.wantStatus, http.MethodPost, ep.path, admin, tc.body, nil)
				})
			}
		})
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	d.deadlines = append(d.deadlines, t)
	return nil
}

func TestDecodeOptionalEmptyJSON(t *testing.T) {
	t.Parallel()

	t.Run("nil body", func(t *testing.T) {
		t.Parallel()
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/downloads/verify", nil)
		r.Body = nil
		if err := decodeOptionalEmptyJSON(w, r); err != nil {
			t.Fatalf("decodeOptionalEmptyJSON(nil body) = %v, want nil", err)
		}
		if len(w.deadlines) != 0 {
			t.Fatalf("deadlines = %v, want none", w.deadlines)
		}
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "empty", body: ""},
		{name: "whitespace", body: " \n\t "},
		{name: "empty object", body: "{}"},
		{name: "empty object with trailing whitespace", body: "{} \r\n\t"},
	} {
		t.Run(tc.name+" resets read deadline", func(t *testing.T) {
			t.Parallel()
			w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/downloads/verify", strings.NewReader(tc.body))
			if err := decodeOptionalEmptyJSON(w, r); err != nil {
				t.Fatalf("decodeOptionalEmptyJSON(%q) = %v, want nil", tc.body, err)
			}
			if len(w.deadlines) != 2 || w.deadlines[0].IsZero() || !w.deadlines[1].IsZero() {
				t.Fatalf("deadlines = %v, want [non-zero, zero]", w.deadlines)
			}
		})
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "trailing json object", body: `{}{"force":true}`},
		{name: "trailing string", body: `{}"x"`},
		{name: "trailing null", body: `{}null`},
		{name: "trailing garbage", body: `{} garbage`},
	} {
		t.Run(tc.name+" returns bad request without resetting deadline", func(t *testing.T) {
			t.Parallel()
			w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/downloads/verify", strings.NewReader(tc.body))
			err := decodeOptionalEmptyJSON(w, r)
			var he *httpError
			if !errors.As(err, &he) || he.status != http.StatusBadRequest || he.code != api.CodeInvalid {
				t.Fatalf("decodeOptionalEmptyJSON(%q) = %v, want 400 %q", tc.body, err, api.CodeInvalid)
			}
			if len(w.deadlines) != 1 || w.deadlines[0].IsZero() {
				t.Fatalf("deadlines = %v, want single non-zero deadline", w.deadlines)
			}
		})
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "oversized whitespace body", body: strings.Repeat(" ", maxJSONBody+1)},
		{name: "oversized trailing whitespace after object", body: "{}" + strings.Repeat(" ", maxJSONBody)},
	} {
		t.Run(tc.name+" returns MaxBytesError", func(t *testing.T) {
			t.Parallel()
			w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/downloads/verify", strings.NewReader(tc.body))
			err := decodeOptionalEmptyJSON(w, r)
			var mbe *http.MaxBytesError
			if !errors.As(err, &mbe) {
				t.Fatalf("decodeOptionalEmptyJSON(%s) = %v, want *http.MaxBytesError", tc.name, err)
			}
			if len(w.deadlines) != 1 || w.deadlines[0].IsZero() {
				t.Fatalf("deadlines = %v, want single non-zero deadline", w.deadlines)
			}
		})
	}
}
