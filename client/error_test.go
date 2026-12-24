package client_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki"
	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

func TestClientErrorFallback(t *testing.T) {
	t.Parallel()
	t.Run("non-JSON responses fall back by HTTP status code", func(t *testing.T) {
		cases := []struct {
			status   int
			body     string
			wantCode string
			wantMsg  string
		}{
			{status: http.StatusBadRequest, body: "bad request from proxy\n", wantCode: api.CodeInternal, wantMsg: "bad request from proxy"},
			{status: http.StatusUnauthorized, body: "<html>401 Unauthorized</html>", wantCode: api.CodeInternal, wantMsg: "<html>401 Unauthorized</html>"},
			{status: http.StatusForbidden, body: "forbidden", wantCode: api.CodeInternal, wantMsg: "forbidden"},
			{status: http.StatusNotFound, body: "not found", wantCode: api.CodeInternal, wantMsg: "not found"},
			{status: http.StatusConflict, body: "conflict", wantCode: api.CodeInternal, wantMsg: "conflict"},
			{status: http.StatusRequestEntityTooLarge, body: "413 Request Entity Too Large", wantCode: api.CodeTooLarge, wantMsg: "413 Request Entity Too Large"},
			{status: http.StatusTooManyRequests, body: "rate limit exceeded", wantCode: api.CodeTooManyRequests, wantMsg: "rate limit exceeded"},
			{status: http.StatusInternalServerError, body: "internal server error", wantCode: api.CodeInternal, wantMsg: "internal server error"},
			{status: http.StatusBadGateway, body: "<html>502 Bad Gateway</html>", wantCode: api.CodeUpstream, wantMsg: "<html>502 Bad Gateway</html>"},
			{status: http.StatusServiceUnavailable, body: "service unavailable", wantCode: api.CodeInternal, wantMsg: "service unavailable"},
			{status: http.StatusGatewayTimeout, body: "504 Gateway Time-out", wantCode: api.CodeUpstream, wantMsg: "504 Gateway Time-out"},
			{status: http.StatusTeapot, body: "teapot", wantCode: api.CodeInternal, wantMsg: "teapot"},
		}
		for _, tc := range cases {
			t.Run(http.StatusText(tc.status), func(t *testing.T) {
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				t.Cleanup(ts.Close)

				c := client.New(ts.URL, ts.Client())
				_, err := c.Info(context.Background())
				var ce *client.Error
				if !errors.As(err, &ce) {
					t.Fatalf("got error %T (%v), want *client.Error", err, err)
				}
				if ce.Status != tc.status {
					t.Fatalf("status = %d, want %d", ce.Status, tc.status)
				}
				if ce.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q (err = %v)", ce.Code, tc.wantCode, ce)
				}
				if !client.IsCode(err, tc.wantCode) {
					t.Fatalf("IsCode(err, %q) = false", tc.wantCode)
				}
				if ce.Message != tc.wantMsg {
					t.Fatalf("message = %q, want %q", ce.Message, tc.wantMsg)
				}
			})
		}
	})

	t.Run("JSON with empty code falls back by HTTP status code", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"code":"","message":"throttled"}`)
		}))
		t.Cleanup(ts.Close)

		c := client.New(ts.URL, ts.Client())
		_, err := c.Info(context.Background())
		var ce *client.Error
		if !errors.As(err, &ce) {
			t.Fatalf("got error %T (%v), want *client.Error", err, err)
		}
		if ce.Code != api.CodeTooManyRequests {
			t.Fatalf("code = %q, want %q", ce.Code, api.CodeTooManyRequests)
		}
	})

	t.Run("valid JSON api.Error takes precedence over HTTP status fallback", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":"conflict","message":"explicit server error"}`)
		}))
		t.Cleanup(ts.Close)

		c := client.New(ts.URL, ts.Client())
		_, err := c.Info(context.Background())
		var ce *client.Error
		if !errors.As(err, &ce) {
			t.Fatalf("got error %T (%v), want *client.Error", err, err)
		}
		if ce.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", ce.Status)
		}
		if ce.Code != api.CodeConflict {
			t.Fatalf("code = %q, want %q", ce.Code, api.CodeConflict)
		}
		if ce.Message != "explicit server error" {
			t.Fatalf("message = %q, want %q", ce.Message, "explicit server error")
		}
		if got, want := ce.Error(), "shiki: 400 conflict: explicit server error"; got != want {
			t.Fatalf("Error() = %q, want %q", got, want)
		}
	})
}

func TestClientErrorRetryAfter(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
		header      string
		wantCode    string
		wantAfter   time.Duration
	}{
		{
			name:        "seconds on JSON 429",
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"code":"too_many_requests","message":"slow down"}`,
			header:      "20",
			wantCode:    api.CodeTooManyRequests,
			wantAfter:   20 * time.Second,
		},
		{
			name:        "seconds with whitespace on non-JSON 503",
			status:      http.StatusServiceUnavailable,
			contentType: "text/plain",
			body:        "maintenance",
			header:      " 45 ",
			wantCode:    api.CodeInternal,
			wantAfter:   45 * time.Second,
		},
		{
			name:        "zero seconds",
			status:      http.StatusTooManyRequests,
			contentType: "text/plain",
			body:        "busy",
			header:      "0",
			wantCode:    api.CodeTooManyRequests,
			wantAfter:   0,
		},
		{
			name:        "RFC 7231 HTTP-date in future",
			status:      http.StatusServiceUnavailable,
			contentType: "text/plain",
			body:        "maintenance",
			header:      fixedNow.Add(90 * time.Second).Format(http.TimeFormat),
			wantCode:    api.CodeInternal,
			wantAfter:   90 * time.Second,
		},
		{
			name:        "HTTP-date equal to now",
			status:      http.StatusServiceUnavailable,
			contentType: "text/plain",
			body:        "maintenance",
			header:      fixedNow.Format(http.TimeFormat),
			wantCode:    api.CodeInternal,
			wantAfter:   0,
		},
		{
			name:        "expired HTTP-date in past",
			status:      http.StatusServiceUnavailable,
			contentType: "text/plain",
			body:        "maintenance",
			header:      fixedNow.Add(-30 * time.Second).Format(http.TimeFormat),
			wantCode:    api.CodeInternal,
			wantAfter:   0,
		},
		{
			name:        "empty header",
			status:      http.StatusTooManyRequests,
			contentType: "text/plain",
			body:        "busy",
			header:      "",
			wantCode:    api.CodeTooManyRequests,
			wantAfter:   0,
		},
		{
			name:        "negative seconds",
			status:      http.StatusTooManyRequests,
			contentType: "text/plain",
			body:        "busy",
			header:      "-10",
			wantCode:    api.CodeTooManyRequests,
			wantAfter:   0,
		},
		{
			name:        "plus-signed seconds rejected",
			status:      http.StatusTooManyRequests,
			contentType: "text/plain",
			body:        "busy",
			header:      "+10",
			wantCode:    api.CodeTooManyRequests,
			wantAfter:   0,
		},
		{
			name:        "fractional seconds rejected",
			status:      http.StatusTooManyRequests,
			contentType: "text/plain",
			body:        "busy",
			header:      "1.5",
			wantCode:    api.CodeTooManyRequests,
			wantAfter:   0,
		},
		{
			name:        "malformed string",
			status:      http.StatusTooManyRequests,
			contentType: "text/plain",
			body:        "busy",
			header:      "not-a-valid-retry-after",
			wantCode:    api.CodeTooManyRequests,
			wantAfter:   0,
		},
		{
			name:        "overflowing seconds capped safely",
			status:      http.StatusTooManyRequests,
			contentType: "text/plain",
			body:        "busy",
			header:      "99999999999999999999",
			wantCode:    api.CodeTooManyRequests,
			wantAfter:   365 * 24 * time.Hour,
		},
		{
			name:        "far future HTTP-date capped safely",
			status:      http.StatusServiceUnavailable,
			contentType: "text/plain",
			body:        "busy",
			header:      fixedNow.Add(400 * 24 * time.Hour).Format(http.TimeFormat),
			wantCode:    api.CodeInternal,
			wantAfter:   365 * 24 * time.Hour,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(ts.Close)

			c := client.New(ts.URL, ts.Client())
			client.SetClock(c, func() time.Time { return fixedNow })

			_, err := c.Info(context.Background())
			var ce *client.Error
			if !errors.As(err, &ce) {
				t.Fatalf("got error %T (%v), want *client.Error", err, err)
			}
			if ce.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", ce.Code, tc.wantCode)
			}
			if ce.RetryAfter != tc.wantAfter {
				t.Fatalf("RetryAfter = %v, want %v", ce.RetryAfter, tc.wantAfter)
			}
		})
	}
}

func TestClientLoginRateLimitRetryAfter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newServer(t, false)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	c := client.New(ts.URL, ts.Client())
	tok, err := os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Setup(ctx, "fictional-admin", "correct-pass-1", strings.TrimSpace(string(tok))); err != nil {
		t.Fatal(err)
	}

	var rateErr *client.Error
	for i := range 10 {
		_, err := c.Login(ctx, "fictional-admin", "wrong-pass")
		if err == nil {
			t.Fatalf("attempt %d: expected login error, got nil", i+1)
		}
		var ce *client.Error
		if !errors.As(err, &ce) {
			t.Fatalf("attempt %d: got %T (%v), want *client.Error", i+1, err, err)
		}
		if ce.Status == http.StatusTooManyRequests {
			rateErr = ce
			break
		}
	}
	if rateErr == nil {
		t.Fatal("did not hit 429 rate limit after repeated failed logins")
	}
	if rateErr.Code != api.CodeTooManyRequests {
		t.Fatalf("code = %q, want %q", rateErr.Code, api.CodeTooManyRequests)
	}
	if rateErr.RetryAfter <= 0 || rateErr.RetryAfter > 20*time.Second {
		t.Fatalf("RetryAfter = %v, want in (0, 20s]", rateErr.RetryAfter)
	}
}
