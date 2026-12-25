package plugin_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/plugin"
)

// plainHTTP is a transport made of a function.
type plainHTTP func(*http.Request) (*http.Response, error)

func (f plainHTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestSiteTimeoutMatchesErrTimeout: a call that fails because its site did
// not answer matches ErrTimeout, though the guest reports the failure in its
// own words; a site that answers with an error does not.
func TestSiteTimeoutMatchesErrTimeout(t *testing.T) {
	t.Parallel()
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manga/hangs":
			<-hang
		case "/manga/stalls":
			w.Header().Set("Content-Length", "100")
			w.(http.Flusher).Flush()
			<-hang
		case "/manga/1":
			fmt.Fprint(w, `{"id":"1","title":"甲"}`)
		default:
			http.Error(w, "down for maintenance", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	defer close(hang)

	site := &http.Transport{
		// Long enough for a loaded machine to answer the other requests.
		ResponseHeaderTimeout: 2 * time.Second,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	defer site.CloseIdleConnections()
	rt := newRuntime(t, plugin.Config{CallTimeout: 5 * time.Second, Transport: plainHTTP(func(r *http.Request) (*http.Response, error) {
		out := r.Clone(r.Context())
		out.URL.Scheme = "http"
		return site.RoundTrip(out)
	})})
	p := load(t, rt, nil)
	for _, c := range []struct {
		manga   string
		timeout bool
	}{{"hangs", true}, {"stalls", true}, {"broken", false}} {
		_, err := p.Details(t.Context(), "fiction", nil, "/m/"+c.manga)
		if err == nil || errors.Is(err, plugin.ErrTimeout) != c.timeout {
			t.Errorf("%s: %v, want a timeout: %v", c.manga, err, c.timeout)
		}
	}
	// The instance is reused; the last call's timeout is not.
	if _, err := p.Details(t.Context(), "fiction", nil, "/m/1"); err != nil {
		t.Errorf("after timeouts: %v", err)
	}
	if _, err := p.Search(t.Context(), "fiction", nil, plugin.SearchQuery{Query: "bad:"}); err == nil || errors.Is(err, plugin.ErrTimeout) {
		t.Errorf("invalid reply: %v", err)
	}
}
