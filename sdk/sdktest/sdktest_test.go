package sdktest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/sdk"
)

type stubSource struct {
	hosts []string
}

func (s stubSource) Info() sdk.SourceInfo {
	return sdk.SourceInfo{Key: "stub", Name: "Stub", Lang: "zh", Hosts: s.hosts}
}
func (stubSource) Popular(*sdk.Env, int) (sdk.MangaPage, error) { return sdk.MangaPage{}, nil }
func (stubSource) Latest(*sdk.Env, int) (sdk.MangaPage, error)  { return sdk.MangaPage{}, nil }
func (stubSource) Search(*sdk.Env, sdk.SearchQuery) (sdk.MangaPage, error) {
	return sdk.MangaPage{}, nil
}
func (stubSource) Details(*sdk.Env, string) (sdk.Manga, error)      { return sdk.Manga{}, nil }
func (stubSource) Chapters(*sdk.Env, string) ([]sdk.Chapter, error) { return nil, nil }
func (stubSource) Pages(*sdk.Env, string) ([]sdk.Page, error)       { return nil, nil }

type stubHTTPClient struct {
	called bool
}

func (c *stubHTTPClient) Do(_ context.Context, req *sdk.Request) (*sdk.Response, error) {
	c.called = true
	return &sdk.Response{Status: http.StatusOK, URL: req.URL}, nil
}

func TestResponseURLAfterRedirect(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final?from=start", http.StatusFound)
	})
	mux.HandleFunc("GET /final", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, tc := range []struct {
		client *Client
		origin string
	}{
		{&Client{HTTP: srv.Client()}, srv.URL},
		{To(srv.URL), "https://fiction.test"},
	} {
		response, err := tc.client.Do(t.Context(), &sdk.Request{URL: tc.origin + "/start"})
		if err != nil || response.URL != tc.origin+"/final?from=start" {
			t.Fatalf("response from %s: %+v, %v", tc.origin, response, err)
		}
	}
}

func TestEnvHostAllowlist(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ok", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /redir-relative", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ok", http.StatusFound)
	})
	mux.HandleFunc("GET /redir-undeclared", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://undeclared.example/evil", http.StatusFound)
	})
	mux.HandleFunc("GET /redir-downgrade", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://fiction.test/ok", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Bare domain matches itself and subdomains; scheme/port stripped; invalid host ignored.
	env := Env(t, stubSource{hosts: []string{"https://fiction.test:8443", "bad host"}}, To(srv.URL), nil)
	for _, u := range []string{
		"https://fiction.test/ok",
		"https://www.fiction.test/ok",
		"https://a.b.fiction.test/ok",
		"https://fiction.test/redir-relative",
	} {
		if _, err := env.Fetch(&sdk.Request{URL: u}); err != nil {
			t.Errorf("allowed URL %s failed: %v", u, err)
		}
	}
	for _, u := range []string{
		"https://undeclared.example/ok",
		"https://notfiction.test/ok",
		"https://fiction.test.evil.example/ok",
	} {
		if _, err := env.Fetch(&sdk.Request{URL: u}); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("undeclared URL %s: got err=%v; want not allowed", u, err)
		}
	}
	if _, err := env.Fetch(&sdk.Request{URL: "https://fiction.test/redir-undeclared"}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("redirect to undeclared host: got err=%v; want not allowed", err)
	}
	if _, err := env.Fetch(&sdk.Request{URL: "https://fiction.test/redir-downgrade"}); err == nil || !strings.Contains(err.Error(), "https to http") {
		t.Errorf("redirect https->http downgrade: got err=%v; want downgrade error", err)
	}

	// 2. Wildcard matches subdomains only.
	wildEnv := Env(t, stubSource{hosts: []string{"*.cdn.test"}}, To(srv.URL), nil)
	if _, err := wildEnv.Fetch(&sdk.Request{URL: "https://img.cdn.test/ok"}); err != nil {
		t.Errorf("wildcard subdomain failed: %v", err)
	}
	if _, err := wildEnv.Fetch(&sdk.Request{URL: "https://cdn.test/ok"}); err == nil {
		t.Errorf("wildcard allowed apex cdn.test; want rejection")
	}

	// 3. Empty Hosts does not block any host.
	openEnv := Env(t, stubSource{}, To(srv.URL), nil)
	if _, err := openEnv.Fetch(&sdk.Request{URL: "https://any-mirror.example/ok"}); err != nil {
		t.Errorf("empty Hosts blocked request: %v", err)
	}

	// 4. Custom sdk.HTTPClient passed to Env is also checked against src.Info().Hosts.
	custom := &stubHTTPClient{}
	customEnv := Env(t, stubSource{hosts: []string{"fiction.test"}}, custom, nil)
	if _, err := customEnv.Fetch(&sdk.Request{URL: "https://undeclared.example/ok"}); err == nil {
		t.Errorf("custom client allowed undeclared host; want rejection")
	}
	if custom.called {
		t.Errorf("custom client was invoked for undeclared host")
	}
	if _, err := customEnv.Fetch(&sdk.Request{URL: "https://api.fiction.test/ok"}); err != nil {
		t.Errorf("custom client rejected allowed subdomain: %v", err)
	}
}
