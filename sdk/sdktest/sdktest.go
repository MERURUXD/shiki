// Package sdktest runs source code natively, for plugin unit tests.
package sdktest

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/sdk"
)

// Client performs sdk requests with net/http. Rewrite, when set, maps every
// request URL before sending, so a source's real hosts can point at an
// httptest server.
type Client struct {
	HTTP    *http.Client
	Rewrite func(*url.URL) *url.URL
}

// To returns a Client that sends every request to base (an httptest
// server URL), keeping each request's path and query.
func To(base string) *Client {
	b, err := url.Parse(base)
	if err != nil {
		panic(err)
	}
	return &Client{HTTP: http.DefaultClient, Rewrite: func(u *url.URL) *url.URL {
		v := *u
		v.Scheme, v.Host = b.Scheme, b.Host
		return &v
	}}
}

func (c *Client) Do(ctx context.Context, req *sdk.Request) (*sdk.Response, error) {
	u, err := url.Parse(req.URL)
	if err != nil {
		return nil, err
	}
	original := *u
	if c.Rewrite != nil {
		u = c.Rewrite(u)
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	hr, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(req.Body))
	if err != nil {
		return nil, err
	}
	for k, v := range req.Header {
		hr.Header.Set(k, v)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	h := map[string]string{}
	for k, v := range resp.Header {
		h[k] = strings.Join(v, ", ")
	}
	final := *hr.URL
	if resp.Request != nil {
		final = *resp.Request.URL
	}
	if c.Rewrite != nil && final.Scheme == u.Scheme && final.Host == u.Host {
		// Map the test origin back to the source origin, keeping the final
		// path and query of a redirect. A direct response keeps the original URL.
		if final.String() == hr.URL.String() {
			final = original
		} else {
			final.Scheme, final.Host = original.Scheme, original.Host
		}
	}
	return &sdk.Response{Status: resp.StatusCode, Header: h, Body: body, URL: final.String()}, nil
}

// Env returns an Env for src that sends requests through client, with the
// given preference values over the defaults. Logs go to t.
func Env(t testing.TB, src sdk.Source, client sdk.HTTPClient, prefs map[string]string) *sdk.Env {
	return sdk.NewEnv(t.Context(), src.Info(), client, prefs, func(s string) { t.Log(s) })
}
