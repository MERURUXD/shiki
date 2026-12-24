package plugin

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestOutboundPolicy_WASIPluginHostAllowlist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var mu sync.Mutex
	var seenHosts []string
	stub := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		seenHosts = append(seenHosts, req.URL.Hostname())
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"items":[{"id":"1","title":"甲"}],"more":false}`)),
			Request:    req,
		}, nil
	})

	var logBuf bytes.Buffer
	rt, err := NewRuntime(ctx, Config{
		CacheDir:    plugintest.CacheDir(t),
		SharedCache: true,
		Transport:   stub,
		Log:         slog.New(slog.NewJSONHandler(&logBuf, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	// 1. Default fiction plugin (Hosts: ["api.fiction.test"]): declared host & subdomain succeed,
	//    undeclared hosts are rejected without reaching Transport.
	okPlugin, err := rt.Load(ctx, plugintest.Fiction(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := okPlugin.Popular(ctx, "fiction", nil, 1); err != nil {
		t.Fatalf("declared host request failed: %v", err)
	}
	if _, err := okPlugin.Search(ctx, "fiction", nil, SearchQuery{Query: "fetch:https://sub.api.fiction.test/ok"}); err != nil {
		t.Fatalf("subdomain of declared host failed: %v", err)
	}
	for _, target := range []string{
		"https://undeclared.example/ok",
		"https://api.fiction.test.evil.example/ok",
		"https://notapi.fiction.test/ok",
	} {
		mu.Lock()
		seenHosts = nil
		mu.Unlock()

		if _, err := okPlugin.Search(ctx, "fiction", nil, SearchQuery{Query: "fetch:" + target}); err == nil {
			t.Errorf("request to undeclared host %s succeeded; want rejection", target)
		}
		mu.Lock()
		got := append([]string(nil), seenHosts...)
		mu.Unlock()
		if len(got) != 0 {
			t.Errorf("request to %s reached transport with hosts %v; want 0 calls", target, got)
		}
	}

	// 2. Wildcard host allows subdomains and rejects apex.
	wildPlugin, err := rt.Load(ctx, plugintest.Fiction(t, map[string]string{
		"hosts": "*.fiction.test",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wildPlugin.Search(ctx, "fiction", nil, SearchQuery{Query: "fetch:https://cdn.api.fiction.test/ok"}); err != nil {
		t.Fatalf("wildcard subdomain failed: %v", err)
	}
	if _, err := wildPlugin.Search(ctx, "fiction", nil, SearchQuery{Query: "fetch:https://fiction.test/ok"}); err == nil {
		t.Fatalf("wildcard *.fiction.test allowed apex fiction.test; want rejection")
	}

	// 3. Empty Hosts does not block requests (preserves legacy plugin compatibility).
	emptyHostsPlugin, err := rt.Load(ctx, plugintest.Fiction(t, map[string]string{
		"hosts": "",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := emptyHostsPlugin.Search(ctx, "fiction", nil, SearchQuery{Query: "fetch:https://any-mirror.example/ok"}); err != nil {
		t.Fatalf("empty Hosts plugin failed: %v", err)
	}

	// 4. Manifest with scheme/port and an invalid host loads cleanly, logs a warning,
	//    and still enforces the valid host.
	logBuf.Reset()
	mixedPlugin, err := rt.Load(ctx, plugintest.Fiction(t, map[string]string{
		"hosts": "https://api.fiction.test:8443,api.fiction.test/path,*.com",
	}))
	if err != nil {
		t.Fatalf("manifest with invalid host entry failed to load: %v", err)
	}
	if !strings.Contains(logBuf.String(), "ignoring invalid host") {
		t.Errorf("expected warning log for invalid host, got: %s", logBuf.String())
	}
	if _, err := mixedPlugin.Popular(ctx, "fiction", nil, 1); err != nil {
		t.Fatalf("valid host after normalization failed: %v", err)
	}
	if _, err := mixedPlugin.Search(ctx, "fiction", nil, SearchQuery{Query: "fetch:https://undeclared.example/ok"}); err == nil {
		t.Fatalf("mixed manifest allowed undeclared host; want rejection")
	}
}

func TestOutboundPolicy_RedirectAndHeaders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var mu sync.Mutex
	var seenHosts []string
	var lastReqHeaders http.Header
	var lastReqHost string
	stub := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		seenHosts = append(seenHosts, req.URL.Hostname())
		lastReqHeaders = req.Header.Clone()
		lastReqHost = req.Host
		mu.Unlock()

		switch req.URL.Path {
		case "/redirect-undeclared":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://undeclared.example/landed?token=secret-tok"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		case "/redirect-declared":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://SUB.API.FICTION.TEST./final"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		case "/redirect-downgrade":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://api.fiction.test/downgraded"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		case "/redirect-upgrade":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://api.fiction.test/upgraded"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("ok")),
				Request:    req,
			}, nil
		}
	})

	rt, err := NewRuntime(ctx, Config{CacheDir: plugintest.CacheDir(t), SharedCache: true, Transport: stub})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	p, err := rt.Load(ctx, plugintest.Fiction(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	src := p.sources["fiction"]

	// 1. Redirect to undeclared host must be blocked by CheckRedirect without touching undeclared.example.
	_, err = src.do(ctx, httpRequest{Method: "GET", URL: "https://api.fiction.test/redirect-undeclared"})
	if err == nil {
		t.Fatalf("redirect to undeclared host succeeded; want rejection")
	}
	if strings.Contains(err.Error(), "secret-tok") {
		t.Errorf("redirect error leaked query parameter: %v", err)
	}
	mu.Lock()
	for _, h := range seenHosts {
		if h == "undeclared.example" {
			t.Errorf("redirect reached undeclared.example")
		}
	}
	seenHosts = nil
	mu.Unlock()

	// 2. withOwnCookies() (login flow) must inherit the same CheckRedirect host & downgrade checks.
	loginSrc := src.withOwnCookies()
	if _, err := loginSrc.do(ctx, httpRequest{Method: "GET", URL: "https://api.fiction.test/redirect-undeclared"}); err == nil {
		t.Fatalf("withOwnCookies redirect to undeclared host succeeded; want rejection")
	}
	if _, err := loginSrc.do(ctx, httpRequest{Method: "GET", URL: "https://api.fiction.test/redirect-downgrade"}); err == nil {
		t.Fatalf("withOwnCookies https->http downgrade succeeded; want rejection")
	}
	mu.Lock()
	for _, h := range seenHosts {
		if h == "undeclared.example" {
			t.Errorf("withOwnCookies redirect reached undeclared.example")
		}
	}
	seenHosts = nil
	mu.Unlock()

	// 3. Redirect to declared host or its subdomain (with case difference and trailing dot) succeeds.
	resp, err := src.do(ctx, httpRequest{Method: "GET", URL: "https://api.fiction.test/redirect-declared"})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("redirect to declared subdomain failed: resp=%+v err=%v", resp, err)
	}

	// 4. Redirect https -> http downgrade is rejected; http -> https upgrade is allowed.
	if _, err := src.do(ctx, httpRequest{Method: "GET", URL: "https://api.fiction.test/redirect-downgrade"}); err == nil || !strings.Contains(err.Error(), "https to http") {
		t.Fatalf("expected https->http downgrade error, got: %v", err)
	}
	if resp, err := src.do(ctx, httpRequest{Method: "GET", URL: "http://api.fiction.test/redirect-upgrade"}); err != nil || resp.Status != http.StatusOK {
		t.Fatalf("http->https redirect upgrade failed: resp=%+v err=%v", resp, err)
	}

	// 5. Hop-by-hop / framing headers are silently dropped rather than failing the request.
	resp, err = src.do(ctx, httpRequest{
		Method: "GET",
		URL:    "https://api.fiction.test/headers",
		Header: map[string]string{
			"Connection":        "keep-alive",
			"Host":              "spoof.example",
			"Transfer-Encoding": "chunked",
			"Content-Length":    "123",
			"Upgrade":           "websocket",
			"Te":                "trailers",
			"Trailer":           "X-Foo",
			"Referer":           "https://fiction.test/",
		},
	})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("request with hop-by-hop headers failed: resp=%+v err=%v", resp, err)
	}
	mu.Lock()
	gotHeaders := lastReqHeaders
	gotHost := lastReqHost
	mu.Unlock()
	for _, dropped := range []string{"Connection", "Host", "Transfer-Encoding", "Content-Length", "Upgrade", "Te", "Trailer"} {
		if got := gotHeaders.Get(dropped); got != "" {
			t.Errorf("restricted header %s was forwarded with value %q; want silently dropped", dropped, got)
		}
	}
	if gotHost != "api.fiction.test" {
		t.Errorf("req.Host = %q, want api.fiction.test", gotHost)
	}
	if got := gotHeaders.Get("Referer"); got != "https://fiction.test/" {
		t.Errorf("Referer = %q, want https://fiction.test/", got)
	}

	// 6. Malformed header names and control characters in values are still rejected before hitting Transport.
	for name, hdrs := range map[string]map[string]string{
		"crlf-value":      {"X-Custom": "good\r\nX-Injected: bad"},
		"nul-value":       {"X-Custom": "good\x00bad"},
		"bad-header-name": {"Bad Name": "val"},
	} {
		mu.Lock()
		seenHosts = nil
		mu.Unlock()

		if _, err := src.do(ctx, httpRequest{
			Method: "GET",
			URL:    "https://api.fiction.test/headers",
			Header: hdrs,
		}); err == nil {
			t.Errorf("%s: invalid header accepted; want rejection", name)
		}
		mu.Lock()
		hits := len(seenHosts)
		mu.Unlock()
		if hits != 0 {
			t.Errorf("%s: request reached transport (%d hits); want 0", name, hits)
		}
	}
}

func TestOutboundPolicy_ManifestHostsValidation(t *testing.T) {
	t.Parallel()
	badHosts := []struct {
		name string
		host string
	}{
		{"empty", ""},
		{"spaces", "   "},
		{"ftp scheme", "ftp://api.fiction.test"},
		{"scheme with path", "https://api.fiction.test/api"},
		{"path", "api.fiction.test/api"},
		{"query", "api.fiction.test?a=1"},
		{"fragment", "api.fiction.test#top"},
		{"userinfo", "user@api.fiction.test"},
		{"scheme with userinfo", "https://user@api.fiction.test"},
		{"bad port", "api.fiction.test:abc"},
		{"port out of range", "api.fiction.test:99999"},
		{"empty port", "https://api.fiction.test:"},
		{"bare wildcard", "*"},
		{"empty wildcard", "*."},
		{"tld wildcard", "*.com"},
		{"double wildcard", "*.*.fiction.test"},
		{"ip wildcard", "*.1.1.1.1"},
		{"control char", "api.fiction.test\r\n"},
		{"empty label", "api..fiction.test"},
		{"leading dot", ".fiction.test"},
		{"double trailing dot", "api.fiction.test.."},
		{"leading hyphen", "-bad.fiction.test"},
		{"trailing hyphen", "bad-.fiction.test"},
		{"ipv6 zone", "fe80::1%eth0"},
	}
	for _, tc := range badHosts {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		m := Manifest{
			ABI:     1,
			ID:      "p",
			Version: "1.0.0",
			Sources: []SourceInfo{{
				Key:   "s",
				Name:  "S",
				Lang:  "zh",
				Hosts: []string{tc.host},
			}},
		}
		if err := m.validate(logger); err != nil {
			t.Errorf("host %s (%q) failed Manifest.Validate (%v); want ignored with warning", tc.name, tc.host, err)
		}
		if len(m.Sources[0].Hosts) != 0 {
			t.Errorf("host %s (%q) was kept in Hosts: %v; want ignored", tc.name, tc.host, m.Sources[0].Hosts)
		}
		if !strings.Contains(logBuf.String(), "ignoring invalid host") {
			t.Errorf("host %s (%q) did not emit warning log", tc.name, tc.host)
		}
	}

	// Valid hosts (including scheme://host[:port], host:port, wildcards, IPv6 brackets)
	// are normalized to canonical bare form and deduplicated.
	m := Manifest{
		ABI:     1,
		ID:      "p",
		Version: "1.0.0",
		Sources: []SourceInfo{{
			Key:  "s",
			Name: "S",
			Lang: "zh",
			Hosts: []string{
				" API.Fiction.Test. ",
				"https://example.com",
				"http://example.org:8080/",
				"cdn.example.net:443",
				"*.img.example.com",
				"https://*.sub.example.com:443",
				"[2606:4700:4700::1111]:443",
				"[2606:4700:4700::1111]",
				"1.1.1.1:80",
				"invalid host",
			},
		}},
	}
	var logBuf bytes.Buffer
	if err := m.validate(slog.New(slog.NewJSONHandler(&logBuf, nil))); err != nil {
		t.Fatalf("valid hosts rejected: %v", err)
	}
	want := []string{
		"api.fiction.test",
		"example.com",
		"example.org",
		"cdn.example.net",
		"*.img.example.com",
		"*.sub.example.com",
		"2606:4700:4700::1111",
		"1.1.1.1",
	}
	if !slices.Equal(m.Sources[0].Hosts, want) {
		t.Errorf("Hosts = %v, want %v", m.Sources[0].Hosts, want)
	}
	if !strings.Contains(logBuf.String(), "invalid host") {
		t.Errorf("expected warning for invalid host entry, got: %s", logBuf.String())
	}
}

func TestOutboundPolicy_EdgeCasesAndConcurrency(t *testing.T) {
	t.Parallel()
	var hits sync.Map
	stub := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Store(req.URL.Hostname(), true)
		if req.URL.Path == "/loop" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://api.fiction.test/loop"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    req,
		}, nil
	})

	// 1. Empty Hosts does not block outbound HTTP requests (preserves original behavior).
	emptySrc := newSourceState(SourceInfo{Key: "open", Name: "Open", Lang: "zh"}, stub)
	if resp, err := emptySrc.do(context.Background(), httpRequest{Method: "GET", URL: "https://any-mirror.example/list"}); err != nil || resp.Status != http.StatusOK {
		t.Fatalf("empty Hosts blocked outbound request: resp=%+v err=%v", resp, err)
	}

	// 2. Domain matches itself and subdomains; wildcard matches subdomains only; IP matches exact only.
	allow := newHostAllowlist([]string{"example.com", "*.cdn.org", "1.1.1.1"})
	for _, okHost := range []string{"example.com", "www.example.com", "a.b.example.com", "img.cdn.org", "a.b.cdn.org", "1.1.1.1"} {
		if err := allow.check(okHost); err != nil {
			t.Errorf("allow.check(%q) = %v; want nil", okHost, err)
		}
	}
	for _, badHost := range []string{"notexample.com", "example.com.evil.com", "cdn.org", "notcdn.org", "2.1.1.1.1", "*.cdn.org"} {
		if err := allow.check(badHost); err == nil {
			t.Errorf("allow.check(%q) = nil; want error", badHost)
		}
	}

	// 3. Host normalization (case, trailing dot, explicit port) and userinfo bypass prevention.
	src := newSourceState(SourceInfo{
		Key:       "fiction",
		Name:      "Fiction",
		Lang:      "zh",
		Hosts:     []string{"https://API.Fiction.Test.:8443"},
		RateLimit: 100,
	}, stub)
	if resp, err := src.do(context.Background(), httpRequest{
		Method: "GET",
		URL:    "https://API.FICTION.TEST.:8443/ok",
		Header: map[string]string{"Referer": "https://fiction.test/", "Authorization": "Bearer fictional"},
	}); err != nil || resp.Status != http.StatusOK {
		t.Fatalf("normalized declared host with valid headers failed: resp=%+v err=%v", resp, err)
	}

	// Userinfo spoofing: api.fiction.test@undeclared.example has hostname undeclared.example.
	if _, err := src.do(context.Background(), httpRequest{
		Method: "GET",
		URL:    "https://api.fiction.test:secret-pass@undeclared.example/path?token=secret-tok",
	}); err == nil {
		t.Fatal("userinfo spoofed host succeeded; want rejection")
	} else if strings.Contains(err.Error(), "secret-pass") || strings.Contains(err.Error(), "secret-tok") {
		t.Errorf("error leaked userinfo or query: %v", err)
	}
	if _, ok := hits.Load("undeclared.example"); ok {
		t.Fatal("userinfo spoofed request reached undeclared.example")
	}

	// 4. Host and header-syntax checks run before rate limiter (canceled ctx still returns policy error).
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := src.do(canceled, httpRequest{Method: "GET", URL: "https://undeclared.example/list"}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("expected host rejection before rate limiter, got: %v", err)
	}
	if _, err := src.do(canceled, httpRequest{
		Method: "GET",
		URL:    "https://api.fiction.test/list",
		Header: map[string]string{"X-Bad": "val\r\nEvil: 1"},
	}); err == nil || !strings.Contains(err.Error(), "invalid value") {
		t.Errorf("expected header rejection before rate limiter, got: %v", err)
	}

	// 5. Redirect loop on declared host still triggers limitRedirects.
	if _, err := src.do(context.Background(), httpRequest{Method: "GET", URL: "https://api.fiction.test/loop"}); err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Errorf("expected too many redirects, got: %v", err)
	}

	// 6. Concurrent outbound checks (for -race).
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := src.do(context.Background(), httpRequest{
				Method: "GET",
				URL:    "https://api.fiction.test/ok",
				Header: map[string]string{"Connection": "keep-alive"},
			}); err != nil {
				t.Errorf("concurrent allowed request failed: %v", err)
			}
			if _, err := src.do(context.Background(), httpRequest{Method: "GET", URL: "https://undeclared.example/no"}); err == nil {
				t.Errorf("concurrent undeclared request succeeded")
			}
		}()
	}
	wg.Wait()
}
