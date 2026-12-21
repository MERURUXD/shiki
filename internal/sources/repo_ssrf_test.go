package sources_test

import (
	"crypto/ed25519"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
)

// minimalPNG is a valid 1x1 PNG header+payload for synthetic icon tests.
var minimalPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
	0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
	0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
	0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
	0xb0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
	0x44, 0xae, 0x42, 0x60, 0x82,
}

func TestVerifyIndexRejectsInvalidAndOffOriginURLs(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	iconSum := sha(minimalPNG)
	badURLs := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"absolute http", "http://127.0.0.1:8080/evil.wasm"},
		{"absolute https", "https://other.example/evil.wasm"},
		{"protocol relative", "//127.0.0.1:8080/evil.wasm"},
		{"bare double slash", "//"},
		{"file scheme", "file:///etc/passwd"},
		{"javascript scheme", "javascript:alert(1)"},
		{"opaque http", "http:evil.wasm"},
		{"userinfo http", "http://user:pass@other.example/evil.wasm"},
		{"userinfo protocol relative", "//user@other.example/evil.wasm"},
		{"control char", "plugins/a\x00.wasm"},
	}

	for _, tc := range badURLs {
		t.Run("module/"+tc.name, func(t *testing.T) {
			ix := sources.Index{
				Name: "synthetic-repo",
				Plugins: []sources.IndexEntry{{
					ID:      "probe-plugin",
					Version: "1.0.0",
					ABI:     1,
					SHA256:  iconSum,
					Size:    10,
					URL:     tc.raw,
				}},
			}
			data, sig, err := sources.SignIndex(priv, ix)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sources.VerifyIndex(pub, data, sig); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("VerifyIndex(url=%q) = %v, want model.ErrInvalid", tc.raw, err)
			}
		})
		t.Run("icon/"+tc.name, func(t *testing.T) {
			ix := sources.Index{
				Name: "synthetic-repo",
				Plugins: []sources.IndexEntry{{
					ID:      "probe-plugin",
					Version: "1.0.0",
					ABI:     1,
					SHA256:  iconSum,
					Size:    10,
					URL:     "plugins/probe-1.0.0.wasm",
					Icon:    &sources.IndexFile{URL: tc.raw, SHA256: iconSum},
				}},
			}
			data, sig, err := sources.SignIndex(priv, ix)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sources.VerifyIndex(pub, data, sig); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("VerifyIndex(icon.url=%q) = %v, want model.ErrInvalid", tc.raw, err)
			}
		})
	}

	// Valid relative paths must still verify.
	validIx := sources.Index{
		Name: "synthetic-repo",
		Plugins: []sources.IndexEntry{{
			ID:      "probe-plugin",
			Version: "1.0.0",
			ABI:     1,
			SHA256:  iconSum,
			Size:    10,
			URL:     "plugins/probe-1.0.0.wasm",
			Icon:    &sources.IndexFile{URL: "icons/probe.png", SHA256: iconSum},
		}},
	}
	data, sig, err := sources.SignIndex(priv, validIx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sources.VerifyIndex(pub, data, sig); err != nil {
		t.Fatalf("VerifyIndex(valid relative) = %v", err)
	}
}

func TestRepoRejectsOffOriginIndexAndLegacyRows(t *testing.T) {
	e := newEnv(t)
	var hits atomic.Int32
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(minimalPNG)
	}))
	t.Cleanup(otherSrv.Close)

	r := newRepo(t)
	iconSum := sha(minimalPNG)
	offOriginIx := sources.Index{
		Name: "malicious-repo",
		Plugins: []sources.IndexEntry{{
			ID:      "probe-plugin",
			Version: "1.0.0",
			ABI:     1,
			SHA256:  iconSum,
			Size:    int64(len(minimalPNG)),
			URL:     otherSrv.URL + "/off-origin-wasm",
			Icon:    &sources.IndexFile{URL: otherSrv.URL + "/off-origin-icon", SHA256: iconSum},
		}},
	}
	data, sig, err := sources.SignIndex(r.key, offOriginIx)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.file["/repo/index.json"] = data
	r.file["/repo/index.json.sig"] = sig
	r.mu.Unlock()

	// 1. AddRepo must reject the signed index with off-origin URLs.
	if _, _, err := e.m.AddRepo(e.ctx, r.url(), r.pub); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("AddRepo(off-origin) = %v, want model.ErrInvalid", err)
	}

	// 2. Simulate a legacy database row stored before this hardening.
	pubBytes, err := sources.ParsePublicKey(r.pub)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := e.db.AddRepo(e.ctx, r.url(), offOriginIx.Name, pubBytes, data, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.RepoIcon(e.ctx, stored.ID, "probe-plugin"); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("RepoIcon(legacy off-origin) = %v, want model.ErrInvalid", err)
	}
	if _, err := e.m.InstallFromRepo(e.ctx, stored.ID, "probe-plugin"); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("InstallFromRepo(legacy off-origin) = %v, want model.ErrInvalid", err)
	}

	// 3. Protocol-relative icon URL in legacy DB row must also be rejected.
	protoRelURL := strings.TrimPrefix(otherSrv.URL, "http:") + "/proto-rel-icon"
	protoRelIx := offOriginIx
	protoRelIx.Plugins = []sources.IndexEntry{{
		ID:      "probe-plugin",
		Version: "1.0.0",
		ABI:     1,
		SHA256:  iconSum,
		Size:    int64(len(minimalPNG)),
		URL:     "plugins/probe.wasm",
		Icon:    &sources.IndexFile{URL: protoRelURL, SHA256: iconSum},
	}}
	protoData, _, err := sources.SignIndex(r.key, protoRelIx)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.SetRepoIndex(e.ctx, stored.ID, pubBytes, protoRelIx.Name, protoData, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.RepoIcon(e.ctx, stored.ID, "probe-plugin"); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("RepoIcon(legacy protocol-relative) = %v, want model.ErrInvalid", err)
	}

	if got := hits.Load(); got != 0 {
		t.Fatalf("off-origin server received %d requests, want 0", got)
	}
}

func TestRepoSameOriginRedirectGuard(t *testing.T) {
	e := newEnv(t)
	v1 := plugintest.Fiction(t, nil)
	iconSum := sha(minimalPNG)

	var hits atomic.Int32
	otherHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(minimalPNG)
	}))
	t.Cleanup(otherHTTP.Close)

	otherTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(minimalPNG)
	}))
	t.Cleanup(otherTLS.Close)

	// AddRepo: HTTPS repo redirecting to a different HTTPS origin must be refused.
	for _, path := range []string{"/repo/index.json", "/repo/index.json.sig", keyPath} {
		r := newRepoOn(t, httptest.NewTLSServer)
		r.publish(e.rt, v1)
		r.publishKey(r.pub)
		r.redirect = map[string]string{path: otherTLS.URL + path}
		key := r.pub
		if path == keyPath {
			key = ""
		}
		if _, _, err := e.m.AddRepo(e.ctx, r.url(), key); err == nil {
			t.Fatalf("AddRepo redirect %s to other origin succeeded, want error", path)
		} else if strings.Contains(err.Error(), otherTLS.URL) {
			t.Fatalf("AddRepo redirect error leaked target URL %q: %v", otherTLS.URL, err)
		}
	}

	// AddRepo with pinned key: HTTPS -> HTTP downgrade must be refused.
	{
		r := newRepoOn(t, httptest.NewTLSServer)
		r.publish(e.rt, v1)
		r.redirect = map[string]string{"/repo/index.json": otherHTTP.URL + "/repo/index.json"}
		if _, _, err := e.m.AddRepo(e.ctx, r.url(), r.pub); err == nil {
			t.Fatalf("AddRepo HTTPS->HTTP redirect with pinned key succeeded, want error")
		}
	}

	// Set up a valid HTTPS repo with a relative module + relative icon.
	r := newRepoOn(t, httptest.NewTLSServer)
	ix := sources.Index{
		Name: "good-repo",
		Plugins: []sources.IndexEntry{{
			ID:      "fiction",
			Version: "1.0.0",
			ABI:     1,
			SHA256:  sha(v1),
			Size:    int64(len(v1)),
			URL:     "fiction-1.0.0.wasm",
			Icon:    &sources.IndexFile{URL: "icons/fiction.png", SHA256: iconSum},
		}},
	}
	data, sig, err := sources.SignIndex(r.key, ix)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.file["/repo/index.json"] = data
	r.file["/repo/index.json.sig"] = sig
	r.file["/repo/fiction-1.0.0.wasm"] = v1
	r.file["/repo/icons/fiction.png"] = minimalPNG
	r.mu.Unlock()

	added, _, err := e.m.AddRepo(e.ctx, r.url(), r.pub)
	if err != nil {
		t.Fatalf("AddRepo(valid) = %v", err)
	}

	// Redirecting icon fetch to another origin must be refused.
	r.mu.Lock()
	r.redirect = map[string]string{"/repo/icons/fiction.png": otherTLS.URL + "/icon.png"}
	r.mu.Unlock()
	if _, err := e.m.RepoIcon(e.ctx, added.ID, "fiction"); err == nil {
		t.Fatalf("RepoIcon off-origin redirect succeeded, want error")
	} else if strings.Contains(err.Error(), otherTLS.URL) {
		t.Fatalf("RepoIcon redirect error leaked target URL %q: %v", otherTLS.URL, err)
	}

	// Redirecting module fetch to another origin must be refused.
	r.mu.Lock()
	r.redirect = map[string]string{"/repo/fiction-1.0.0.wasm": otherTLS.URL + "/fiction.wasm"}
	r.mu.Unlock()
	if _, err := e.m.InstallFromRepo(e.ctx, added.ID, "fiction"); err == nil {
		t.Fatalf("InstallFromRepo off-origin redirect succeeded, want error")
	} else if strings.Contains(err.Error(), otherTLS.URL) {
		t.Fatalf("InstallFromRepo redirect error leaked target URL %q: %v", otherTLS.URL, err)
	}

	// Redirecting RefreshRepo and TrustRepoKey to another origin must be refused.
	r.mu.Lock()
	r.redirect = map[string]string{"/repo/index.json": otherTLS.URL + "/repo/index.json"}
	r.mu.Unlock()
	if _, _, err := e.m.RefreshRepo(e.ctx, added.ID); err == nil {
		t.Fatalf("RefreshRepo off-origin redirect succeeded, want error")
	}
	if _, err := e.m.TrustRepoKey(e.ctx, added.ID, r.pub, r.pub); err == nil {
		t.Fatalf("TrustRepoKey off-origin redirect succeeded, want error")
	}

	// Same-origin HTTPS redirect must still work for icon and module.
	r.mu.Lock()
	r.file["/cdn/fiction.png"] = minimalPNG
	r.file["/cdn/fiction-1.0.0.wasm"] = v1
	r.redirect = map[string]string{
		"/repo/icons/fiction.png":  "/cdn/fiction.png",
		"/repo/fiction-1.0.0.wasm": "/cdn/fiction-1.0.0.wasm",
	}
	r.mu.Unlock()
	if im, err := e.m.RepoIcon(e.ctx, added.ID, "fiction"); err != nil {
		t.Fatalf("RepoIcon same-origin redirect = %v", err)
	} else {
		im.Close()
	}
	if inst, err := e.m.InstallFromRepo(e.ctx, added.ID, "fiction"); err != nil || inst.Manifest.Version != "1.0.0" {
		t.Fatalf("InstallFromRepo same-origin redirect = %+v, %v", inst, err)
	}

	if got := hits.Load(); got != 0 {
		t.Fatalf("off-origin servers received %d requests, want 0", got)
	}
}

func TestFetchErrorSanitization(t *testing.T) {
	// Redacts userinfo/query/fragment and hides raw net.OpError dial details.
	fe := &sources.FetchError{
		URL: "https://user:secret@repo.example/repo/index.json?token=abc#frag",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")},
	}
	msg := fe.Error()
	for _, forbidden := range []string{"user:secret", "token=abc", "#frag", "connection refused", "dial"} {
		if strings.Contains(msg, forbidden) {
			t.Fatalf("FetchError.Error() = %q leaked %q", msg, forbidden)
		}
	}
	if !strings.Contains(msg, "https://repo.example/repo/index.json") || !strings.Contains(msg, "connection failed") {
		t.Fatalf("FetchError.Error() = %q, want redacted URL and connection failed", msg)
	}

	// Keeps HTTP status errors readable for legitimate repo debugging.
	httpErr := &sources.FetchError{
		URL: "https://repo.example/repo/index.json.sig",
		Err: errors.New("HTTP 404"),
	}
	if got := httpErr.Error(); got != "fetch https://repo.example/repo/index.json.sig: HTTP 404" {
		t.Fatalf("FetchError(HTTP 404) = %q", got)
	}
}
