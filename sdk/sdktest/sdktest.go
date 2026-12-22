// Package sdktest runs source code natively, for plugin unit tests.
package sdktest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/sdk"
)

// Client performs sdk requests with net/http. Rewrite, when set, maps every
// request URL before sending, so a source's real hosts can point at an
// httptest server. Hosts, when non-empty, enforces the same host allowlist as
// the Shiki runtime (including redirects).
type Client struct {
	HTTP    *http.Client
	Rewrite func(*url.URL) *url.URL
	Hosts   []string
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
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid URL %q", req.URL)
	}
	allow := newHostAllowlist(c.Hosts)
	if err := allow.check(u.Hostname()); err != nil {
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
	baseClient := c.HTTP
	if baseClient == nil {
		baseClient = http.DefaultClient
	}
	hc := *baseClient
	prevCheckRedirect := baseClient.CheckRedirect
	logicalURL := func(r *url.URL) *url.URL {
		if r == nil {
			return nil
		}
		if c.Rewrite != nil && r.Scheme == u.Scheme && r.Host == u.Host {
			v := *r
			v.Scheme, v.Host = original.Scheme, original.Host
			return &v
		}
		return r
	}
	hc.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if prevCheckRedirect != nil {
			if err := prevCheckRedirect(next, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		lu := logicalURL(next.URL)
		if lu == nil || (lu.Scheme != "http" && lu.Scheme != "https") {
			return errors.New("redirect to unsupported URL scheme")
		}
		if len(via) > 0 {
			prev := logicalURL(via[len(via)-1].URL)
			if prev != nil && prev.Scheme == "https" && lu.Scheme != "https" {
				return errors.New("redirect from https to http is not allowed")
			}
		}
		return allow.check(lu.Hostname())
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
// given preference values over the defaults. Logs go to t. When src declares
// Hosts, outbound requests are checked against the same host allowlist as the
// Shiki runtime.
func Env(t testing.TB, src sdk.Source, client sdk.HTTPClient, prefs map[string]string) *sdk.Env {
	info := src.Info()
	if client != nil && len(info.Hosts) > 0 {
		for _, h := range info.Hosts {
			if _, err := normalizeHost(h); err != nil {
				t.Logf("ignoring invalid host %q in source %s: %v", h, info.Key, err)
			}
		}
		if c, ok := client.(*Client); ok {
			if len(c.Hosts) == 0 {
				cp := *c
				cp.Hosts = info.Hosts
				client = &cp
			}
		} else {
			client = &hostCheckedClient{inner: client, allow: newHostAllowlist(info.Hosts)}
		}
	}
	return sdk.NewEnv(t.Context(), info, client, prefs, func(s string) { t.Log(s) })
}

type hostCheckedClient struct {
	inner sdk.HTTPClient
	allow hostAllowlist
}

func (c *hostCheckedClient) Do(ctx context.Context, req *sdk.Request) (*sdk.Response, error) {
	u, err := url.Parse(req.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid URL %q", req.URL)
	}
	if err := c.allow.check(u.Hostname()); err != nil {
		return nil, err
	}
	return c.inner.Do(ctx, req)
}

func normalizeHost(s string) (string, error) {
	raw := s
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return "", fmt.Errorf("invalid host %q", raw)
		}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("invalid host %q", raw)
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return "", fmt.Errorf("invalid host %q", raw)
		}
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" ||
			u.Host == "" || strings.HasSuffix(u.Host, ":") {
			return "", fmt.Errorf("invalid host %q", raw)
		}
		if p := u.Port(); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n < 1 || n > 65535 {
				return "", fmt.Errorf("invalid host %q", raw)
			}
		}
		s = u.Hostname()
	} else {
		if strings.ContainsAny(s, "/?#@") {
			return "", fmt.Errorf("invalid host %q", raw)
		}
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			s = s[1 : len(s)-1]
		} else if _, err := netip.ParseAddr(s); err != nil {
			if h, p, err := net.SplitHostPort(s); err == nil {
				n, perr := strconv.Atoi(p)
				if perr != nil || n < 1 || n > 65535 {
					return "", fmt.Errorf("invalid host %q", raw)
				}
				s = h
			}
		}
	}
	if base, ok := strings.CutPrefix(s, "*."); ok {
		host, isIP, err := normalizeConcreteHost(base)
		if err != nil || isIP || !strings.Contains(host, ".") {
			return "", fmt.Errorf("invalid host %q", raw)
		}
		return "*." + host, nil
	}
	host, _, err := normalizeConcreteHost(s)
	if err != nil {
		return "", fmt.Errorf("invalid host %q", raw)
	}
	return host, nil
}

func normalizeConcreteHost(s string) (string, bool, error) {
	if s == "" || strings.TrimSpace(s) != s {
		return "", false, fmt.Errorf("invalid host %q", s)
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return "", false, fmt.Errorf("invalid host %q", s)
		}
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		if addr.Zone() != "" {
			return "", false, fmt.Errorf("invalid host %q", s)
		}
		return addr.String(), true, nil
	}
	host := strings.ToLower(strings.TrimSuffix(s, "."))
	if len(host) == 0 || len(host) > 253 {
		return "", false, fmt.Errorf("invalid host %q", s)
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false, fmt.Errorf("invalid host %q", s)
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return "", false, fmt.Errorf("invalid host %q", s)
			}
		}
	}
	return host, false, nil
}

type hostAllowlist struct {
	exact      map[string]struct{}
	subdomains map[string]struct{}
}

func newHostAllowlist(hosts []string) hostAllowlist {
	var a hostAllowlist
	for _, h := range hosts {
		norm, err := normalizeHost(h)
		if err != nil {
			continue
		}
		if base, wildcard := strings.CutPrefix(norm, "*."); wildcard {
			if a.subdomains == nil {
				a.subdomains = map[string]struct{}{}
			}
			a.subdomains[base] = struct{}{}
			continue
		}
		if a.exact == nil {
			a.exact = map[string]struct{}{}
		}
		a.exact[norm] = struct{}{}
		if _, err := netip.ParseAddr(norm); err != nil {
			if a.subdomains == nil {
				a.subdomains = map[string]struct{}{}
			}
			a.subdomains[norm] = struct{}{}
		}
	}
	return a
}

func (a hostAllowlist) empty() bool {
	return len(a.exact) == 0 && len(a.subdomains) == 0
}

func (a hostAllowlist) check(host string) error {
	if a.empty() {
		return nil
	}
	norm, isIP, err := normalizeConcreteHost(host)
	if err != nil {
		return err
	}
	if _, ok := a.exact[norm]; ok {
		return nil
	}
	if !isIP && len(a.subdomains) > 0 {
		for rem := norm; ; {
			i := strings.IndexByte(rem, '.')
			if i < 0 {
				break
			}
			rem = rem[i+1:]
			if _, ok := a.subdomains[rem]; ok {
				return nil
			}
		}
	}
	return fmt.Errorf("host %q is not allowed", norm)
}
