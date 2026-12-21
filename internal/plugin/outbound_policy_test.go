package plugin

import (
	"context"
	"io"
	"net/http"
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

	rt, err := NewRuntime(ctx, Config{Transport: stub})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	// 1. Declared host succeeds.
	okPlugin, err := rt.Load(ctx, plugintest.Fiction(t, map[string]string{"api": "https://api.fiction.test"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := okPlugin.Popular(ctx, "fiction", nil, 1); err != nil {
		t.Fatalf("declared host request failed: %v", err)
	}

	// 2. Undeclared host is rejected without reaching Transport.
	for _, target := range []string{
		"https://undeclared.example",
		"https://api.fiction.test.evil.example",
	} {
		mu.Lock()
		seenHosts = nil
		mu.Unlock()

		badPlugin, err := rt.Load(ctx, plugintest.Fiction(t, map[string]string{"api": target}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := badPlugin.Popular(ctx, "fiction", nil, 1); err == nil {
			t.Errorf("request to undeclared host %s succeeded; want rejection", target)
		}
		mu.Lock()
		got := append([]string(nil), seenHosts...)
		mu.Unlock()
		if len(got) != 0 {
			t.Errorf("request to %s reached transport with hosts %v; want 0 calls", target, got)
		}
	}
}

func TestOutboundPolicy_RedirectAndHeaders(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var seenHosts []string
	stub := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		seenHosts = append(seenHosts, req.URL.Hostname())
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
				Header:     http.Header{"Location": []string{"https://API.FICTION.TEST./final"}},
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

	rt, err := NewRuntime(ctx, Config{Transport: stub})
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

	// 2. withOwnCookies() (login flow) must inherit the same CheckRedirect host check.
	loginSrc := src.withOwnCookies()
	if _, err := loginSrc.do(ctx, httpRequest{Method: "GET", URL: "https://api.fiction.test/redirect-undeclared"}); err == nil {
		t.Fatalf("withOwnCookies redirect to undeclared host succeeded; want rejection")
	}
	mu.Lock()
	for _, h := range seenHosts {
		if h == "undeclared.example" {
			t.Errorf("withOwnCookies redirect reached undeclared.example")
		}
	}
	seenHosts = nil
	mu.Unlock()

	// 3. Redirect to declared host (with case difference and trailing dot) succeeds.
	resp, err := src.do(ctx, httpRequest{Method: "GET", URL: "https://api.fiction.test/redirect-declared"})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("redirect to declared host failed: resp=%+v err=%v", resp, err)
	}

	// 4. Restricted headers and control characters in header values are rejected before hitting Transport.
	for name, hdrs := range map[string]map[string]string{
		"transfer-encoding": {"Transfer-Encoding": "chunked"},
		"connection":        {"Connection": "keep-alive"},
		"host":              {"Host": "spoof.example"},
		"content-length":    {"Content-Length": "123"},
		"upgrade":           {"Upgrade": "websocket"},
		"te":                {"Te": "trailers"},
		"trailer":           {"Trailer": "X-Foo"},
		"crlf-value":        {"X-Custom": "good\r\nX-Injected: bad"},
		"nul-value":         {"X-Custom": "good\x00bad"},
		"bad-header-name":   {"Bad Name": "val"},
	} {
		mu.Lock()
		seenHosts = nil
		mu.Unlock()

		if _, err := src.do(ctx, httpRequest{
			Method: "GET",
			URL:    "https://api.fiction.test/headers",
			Header: hdrs,
		}); err == nil {
			t.Errorf("%s: restricted/invalid header accepted; want rejection", name)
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
	badHosts := []struct {
		name string
		host string
	}{
		{"empty", ""},
		{"spaces", "   "},
		{"surrounding spaces", " api.fiction.test "},
		{"scheme", "https://api.fiction.test"},
		{"path", "api.fiction.test/api"},
		{"query", "api.fiction.test?a=1"},
		{"fragment", "api.fiction.test#top"},
		{"userinfo", "user@api.fiction.test"},
		{"port", "api.fiction.test:443"},
		{"bad port", "api.fiction.test:abc"},
		{"wildcard", "*.fiction.test"},
		{"control char", "api.fiction.test\r\n"},
		{"empty label", "api..fiction.test"},
		{"leading dot", ".fiction.test"},
		{"double trailing dot", "api.fiction.test.."},
		{"leading hyphen", "-bad.fiction.test"},
		{"trailing hyphen", "bad-.fiction.test"},
		{"ipv6 zone", "fe80::1%eth0"},
	}
	for _, tc := range badHosts {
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
		if err := m.Validate(); err == nil {
			t.Errorf("host %s (%q) accepted by Manifest.Validate; want error", tc.name, tc.host)
		}
	}

	// Valid hosts are normalized to lowercase without trailing dot.
	m := Manifest{
		ABI:     1,
		ID:      "p",
		Version: "1.0.0",
		Sources: []SourceInfo{{
			Key:   "s",
			Name:  "S",
			Lang:  "zh",
			Hosts: []string{"API.Fiction.Test.", "2606:4700:4700::1111", "1.1.1.1"},
		}},
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("valid hosts rejected: %v", err)
	}
	want := []string{"api.fiction.test", "2606:4700:4700::1111", "1.1.1.1"}
	for i, w := range want {
		if m.Sources[0].Hosts[i] != w {
			t.Errorf("Hosts[%d] = %q, want %q", i, m.Sources[0].Hosts[i], w)
		}
	}
}

func TestOutboundPolicy_EdgeCasesAndConcurrency(t *testing.T) {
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

	// 1. Empty Hosts denies all outbound HTTP requests.
	emptySrc := newSourceState(SourceInfo{Key: "offline", Name: "Offline", Lang: "zh"}, stub)
	if _, err := emptySrc.do(context.Background(), httpRequest{Method: "GET", URL: "https://api.fiction.test/list"}); err == nil {
		t.Fatal("empty Hosts allowed outbound request; want default-deny")
	}
	if _, ok := hits.Load("api.fiction.test"); ok {
		t.Fatal("empty Hosts request reached transport")
	}

	// 2. Host normalization (case, trailing dot, explicit port) and userinfo bypass prevention.
	src := newSourceState(SourceInfo{
		Key:       "fiction",
		Name:      "Fiction",
		Lang:      "zh",
		Hosts:     []string{"API.Fiction.Test."},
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

	// 3. Host and header checks run before rate limiter (canceled ctx still returns policy error).
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := src.do(canceled, httpRequest{Method: "GET", URL: "https://undeclared.example/list"}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("expected host rejection before rate limiter, got: %v", err)
	}
	if _, err := src.do(canceled, httpRequest{
		Method: "GET",
		URL:    "https://api.fiction.test/list",
		Header: map[string]string{"Transfer-Encoding": "chunked"},
	}); err == nil || !strings.Contains(err.Error(), "cannot be set") {
		t.Errorf("expected header rejection before rate limiter, got: %v", err)
	}

	// 4. Redirect loop on declared host still triggers limitRedirects.
	if _, err := src.do(context.Background(), httpRequest{Method: "GET", URL: "https://api.fiction.test/loop"}); err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Errorf("expected too many redirects, got: %v", err)
	}

	// 5. Concurrent outbound checks (for -race).
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := src.do(context.Background(), httpRequest{Method: "GET", URL: "https://api.fiction.test/ok"}); err != nil {
				t.Errorf("concurrent allowed request failed: %v", err)
			}
			if _, err := src.do(context.Background(), httpRequest{Method: "GET", URL: "https://undeclared.example/no"}); err == nil {
				t.Errorf("concurrent undeclared request succeeded")
			}
			if _, err := src.do(context.Background(), httpRequest{
				Method: "GET",
				URL:    "https://api.fiction.test/ok",
				Header: map[string]string{"Connection": "keep-alive"},
			}); err == nil {
				t.Errorf("concurrent restricted header succeeded")
			}
		}()
	}
	wg.Wait()
}
