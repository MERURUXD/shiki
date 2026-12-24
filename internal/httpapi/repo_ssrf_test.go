package httpapi

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestRepoSSRFBlockedEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: filepath.Join(t.TempDir(), "cache")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })

	tlsTrust := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsTrust.Close)

	var mgr *sources.Manager
	e := newEnv(t, func(cfg *Config) {
		m, err := sources.New(sources.Config{
			DB:      cfg.DB,
			Runtime: rt,
			Dir:     filepath.Join(t.TempDir(), "plugins"),
			HTTP:    tlsTrust.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		mgr = m
		cfg.Sources = m
	})
	_ = mgr
	admin, _ := e.twoUsers()

	var hits atomic.Int32
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("secret-internal-response"))
	}))
	t.Cleanup(otherSrv.Close)

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pubStr := sources.FormatPublicKey(pub)
	marker := []byte("synthetic-marker")
	sum := sha256.Sum256(marker)
	sumHex := hex.EncodeToString(sum[:])

	ix := sources.Index{
		Name: "probe-repo",
		Plugins: []sources.IndexEntry{{
			ID:      "probe-plugin",
			Version: "1.0.0",
			ABI:     1,
			SHA256:  sumHex,
			Size:    int64(len(marker)),
			URL:     otherSrv.URL + "/off-origin-wasm",
			Icon:    &sources.IndexFile{URL: otherSrv.URL + "/off-origin-icon", SHA256: sumHex},
		}},
	}
	data, sig, err := sources.SignIndex(priv, ix)
	if err != nil {
		t.Fatal(err)
	}

	var downgradeToHTTP atomic.Bool
	repoSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if downgradeToHTTP.Load() {
			http.Redirect(w, r, otherSrv.URL+"/redirected", http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/repo/index.json":
			w.Write(data)
		case "/repo/index.json.sig":
			w.Write(sig)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(repoSrv.Close)

	// 1. POST /api/v1/repos with off-origin URLs must return 400 invalid.
	var errResp api.Error
	e.want(http.StatusBadRequest, "POST", "/api/v1/repos", admin, api.AddRepoRequest{
		URL:       repoSrv.URL + "/repo/index.json",
		PublicKey: pubStr,
	}, &errResp)
	if errResp.Code != api.CodeInvalid {
		t.Fatalf("POST /api/v1/repos error code = %q, want %q", errResp.Code, api.CodeInvalid)
	}

	// 2. Simulate a pre-upgrade stored repo with off-origin icon/module URLs.
	stored, err := e.db.AddRepo(ctx, repoSrv.URL+"/repo/index.json", ix.Name, pub, data, 0)
	if err != nil {
		t.Fatal(err)
	}
	errResp = api.Error{}
	e.want(http.StatusBadRequest, "GET", "/api/v1/repos/"+itoa(stored.ID)+"/plugins/probe-plugin/icon", admin, nil, &errResp)
	if errResp.Code != api.CodeInvalid {
		t.Fatalf("GET icon error code = %q, want %q", errResp.Code, api.CodeInvalid)
	}
	errResp = api.Error{}
	e.want(http.StatusBadRequest, "POST", "/api/v1/plugins", admin, api.InstallRequest{
		RepoID: stored.ID,
		ID:     "probe-plugin",
	}, &errResp)
	if errResp.Code != api.CodeInvalid {
		t.Fatalf("POST /api/v1/plugins error code = %q, want %q", errResp.Code, api.CodeInvalid)
	}

	// Simulate an already-installed plugin from that repo, then trigger update.
	if _, err := e.db.InstallPlugin(ctx, store.PluginRecord{
		ID:       "probe-plugin",
		RepoID:   stored.ID,
		Version:  "0.9.0",
		SHA256:   sumHex,
		Manifest: []byte(`{"id":"probe-plugin","version":"0.9.0"}`),
	}, nil); err != nil {
		t.Fatal(err)
	}
	errResp = api.Error{}
	e.want(http.StatusBadRequest, "POST", "/api/v1/plugins/probe-plugin/update", admin, nil, &errResp)
	if errResp.Code != api.CodeInvalid {
		t.Fatalf("POST /api/v1/plugins/probe-plugin/update error code = %q, want %q", errResp.Code, api.CodeInvalid)
	}

	// 3. HTTPS->HTTP 302 downgrade on AddRepo must be rejected and not leak target URL.
	downgradeToHTTP.Store(true)
	errResp = api.Error{}
	e.want(http.StatusBadGateway, "POST", "/api/v1/repos", admin, api.AddRepoRequest{
		URL:       repoSrv.URL + "/repo/index.json",
		PublicKey: pubStr,
	}, &errResp)
	if errResp.Code != api.CodeUpstream {
		t.Fatalf("POST /api/v1/repos redirect error code = %q, want %q", errResp.Code, api.CodeUpstream)
	}
	if strings.Contains(errResp.Message, otherSrv.URL) {
		t.Fatalf("502 error message leaked redirect target %q: %q", otherSrv.URL, errResp.Message)
	}

	if got := hits.Load(); got != 0 {
		t.Fatalf("off-origin server received %d requests, want 0", got)
	}
}
