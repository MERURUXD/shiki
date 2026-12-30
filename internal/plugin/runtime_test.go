package plugin_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
)

// fictionSite fakes the API of the test plugin.
func fictionSite(t *testing.T, hits *atomic.Int32) http.RoundTripper {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /list", func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		if r.Host != "api.fiction.test" {
			http.Error(w, "wrong host "+r.Host, 400)
			return
		}
		if _, err := r.Cookie("session"); err == nil {
			http.Error(w, "signed in by the login's cookie", http.StatusConflict)
			return
		}
		fmt.Fprintf(w, `{"items":[{"id":"1","title":"甲 (%s/%s)","cover":"https://img.fiction.test/1.jpg"}],"more":%v}`,
			r.Header.Get("Mirror"), r.URL.Query().Get("page"), r.URL.Query().Get("page") == "1")
	})
	mux.HandleFunc("GET /search", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"items":[{"id":"9","title":"%s|%s"}]}`, r.URL.Query().Get("q"), r.URL.Query().Get("sort"))
	})
	mux.HandleFunc("GET /manga/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"1","title":"甲","author":"某人","desc":"简介","genres":["冒险"],"status":1}`)
	})
	mux.HandleFunc("GET /manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"chapters":[{"id":"2","name":"第2话","time":1700000000},{"id":"1","name":"第1话","group":"汉化组"}]}`)
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "fictional-session", Path: "/"})
		fmt.Fprintf(w, `{"token":"%s-token"}`, r.PostFormValue("user"))
	})
	mux.HandleFunc("GET /chapter/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"images":["https://img.fiction.test/a.jpg","https://img.fiction.test/b.jpg"]}`)
	})
	return plugintest.Site(t, mux)
}

func newRuntime(t *testing.T, cfg plugin.Config) *plugin.Runtime {
	t.Helper()
	if cfg.CacheDir == "" {
		cfg.CacheDir = plugintest.CacheDir(t)
		cfg.SharedCache = true
	}
	rt, err := plugin.NewRuntime(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(context.Background()) })
	return rt
}

func load(t *testing.T, rt *plugin.Runtime, vars map[string]string) *plugin.Plugin {
	t.Helper()
	p, err := rt.Load(context.Background(), plugintest.Fiction(t, vars))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestErrorURLsRedacted checks that a site's refusal reaches Shiki without
// the query of the URL it refused, where sites put tokens and signatures.
func TestErrorURLsRedacted(t *testing.T) {
	t.Parallel()
	site := http.NewServeMux()
	site.HandleFunc("GET /search", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusForbidden)
	})
	p := load(t, newRuntime(t, plugin.Config{Transport: plugintest.Site(t, site)}), nil)
	_, err := p.Search(context.Background(), "fiction", nil, plugin.SearchQuery{Query: "fictional-secret", Page: 1})
	if err == nil || !strings.Contains(err.Error(), "HTTP 403 from https://api.fiction.test/search") || strings.Contains(err.Error(), "fictional-secret") {
		t.Fatalf("search refused = %v", err)
	}
	// A page URL Shiki refuses is reported without its query either.
	site.HandleFunc("GET /chapter/9", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"images":["/img/1.webp?token=fictional-secret"]}`)
	})
	_, err = p.Pages(context.Background(), "fiction", nil, "/c/9")
	if err == nil || !strings.Contains(err.Error(), `page URL "/img/1.webp"`) || strings.Contains(err.Error(), "fictional-secret") {
		t.Fatalf("relative page URL = %v", err)
	}
}

// TestErrorSecretsRedacted checks that a refusal echoing the password of the
// login form or a stored token reaches Shiki without them.
func TestErrorSecretsRedacted(t *testing.T) {
	t.Parallel()
	site := http.NewServeMux()
	site.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"error":"password fictional-pass and token fictional-token refused for alice"}`)
	})
	p := load(t, newRuntime(t, plugin.Config{Transport: plugintest.Site(t, site)}), nil)
	_, err := p.Login(context.Background(), "fiction", map[string]string{"token": "fictional-token"},
		map[string]string{"user": "alice", "password": "fictional-pass"})
	if err == nil || err.Error() != "plugin fiction: login refused: password *** and token *** refused for alice" {
		t.Fatalf("login refused = %v", err)
	}
}

// TestPluginLogin checks that a login keeps only secret preferences.
func TestPluginLogin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	form := map[string]string{"user": "alice", "password": "fictional"}
	p := load(t, newRuntime(t, plugin.Config{Transport: fictionSite(t, nil)}), nil)
	if got, err := p.Login(ctx, "fiction", nil, form); err != nil || !maps.Equal(got, map[string]string{"token": "alice-token"}) {
		t.Fatalf("login = %v, %v", got, err)
	}
	// The site's session cookie stays with the login: the source is signed
	// in by what the login returned, or not at all.
	if _, err := p.Popular(ctx, "fiction", nil, 1); err != nil {
		t.Fatalf("browsing after the login: %v", err)
	}
	for _, tc := range []struct {
		vars map[string]string
		why  string
	}{
		{map[string]string{"loginKeeps": "mirror"}, "not a secret preference"},
		{map[string]string{"loginKeeps": ""}, "kept nothing"},
		{map[string]string{"loginBlank": "1"}, "kept nothing"}, // {"token": ""}
	} {
		p := load(t, newRuntime(t, plugin.Config{Transport: fictionSite(t, nil)}), tc.vars)
		var pe *plugin.Error
		if got, err := p.Login(ctx, "fiction", nil, form); !errors.As(err, &pe) || !strings.Contains(err.Error(), tc.why) || got != nil {
			t.Errorf("login with %v = %v, %v", tc.vars, got, err)
		}
	}
}

// TestRealPlugin checks the ABI contract against a plugin built from the sdk.
func TestRealPlugin(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil)})
	p := load(t, rt, map[string]string{"version": "1.2.3", "mihonIDs": "42,7238667504044899585"})
	ctx := context.Background()

	m := p.Manifest()
	if m.ID != "fiction" || m.Version != "1.2.3" || m.ABI != 1 || len(m.Sources) != 1 {
		t.Fatalf("manifest = %+v", m)
	}
	s := m.Sources[0]
	if s.Key != "fiction" || s.Name != "虚构漫画" || len(s.MihonIDs) != 2 || s.MihonIDs[1] != 7238667504044899585 {
		t.Fatalf("source = %+v", s)
	}
	if s.Preferences[0].Default != "a" || s.Filters[0].Default != "hot" {
		t.Fatalf("select defaults not filled: %+v", s)
	}

	page, err := p.Popular(ctx, "fiction", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Manga) != 1 || page.Manga[0].Title != "甲 (a/1)" || page.Manga[0].URL != "/m/1" || !page.HasNext {
		t.Fatalf("popular = %+v", page)
	}
	page, err = p.Popular(ctx, "fiction", map[string]string{"mirror": "b"}, 2)
	if err != nil || page.Manga[0].Title != "甲 (b/2)" || page.HasNext {
		t.Fatalf("popular with prefs = %+v, %v", page, err)
	}
	page, err = p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "勇者", Page: 1, Filters: map[string]string{"sort": "new"}})
	if err != nil || page.Manga[0].Title != "勇者|new" {
		t.Fatalf("search = %+v, %v", page, err)
	}
	if g := s.Filters[3]; g.Type != plugin.FieldGroup || len(g.Fields) != 2 || g.Fields[1].Default != "[]" || s.Filters[1].Default != "ignore" {
		t.Fatalf("structured filters = %+v", s.Filters)
	}
	page, err = p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "filters", Page: 1,
		Filters: map[string]string{"done": "include", "order": "num:asc", "tags": `["b"]`}})
	if want := `done=include order={num true}/true tags=["b"] langs=["zh"]`; err != nil || page.Manga[0].Title != want {
		t.Fatalf("structured values = %+v, %v; want %s", page, err, want)
	}
	if _, err := p.Latest(ctx, "fiction", nil, 1); !errors.Is(err, plugin.ErrUnsupported) {
		t.Fatalf("latest: %v", err)
	}

	d, err := p.Details(ctx, "fiction", nil, "/m/1")
	if err != nil || d.Author != "某人" || d.Status != 1 || len(d.Genres) != 1 {
		t.Fatalf("details = %+v, %v", d, err)
	}
	chs, err := p.Chapters(ctx, "fiction", nil, "/m/1")
	if err != nil || len(chs) != 2 || chs[0].URL != "/c/2" || chs[1].Scanlator != "汉化组" || chs[0].Number != nil {
		t.Fatalf("chapters = %+v, %v", chs, err)
	}
	if !chs[0].UploadedAt.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("upload time = %v", chs[0].UploadedAt)
	}
	pages, err := p.Pages(ctx, "fiction", nil, "/c/1")
	if err != nil || len(pages) != 2 || pages[1].URL != "https://img.fiction.test/b.jpg" || pages[0].Headers["Referer"] == "" {
		t.Fatalf("pages = %+v, %v", pages, err)
	}

	if _, err := p.Popular(ctx, "other", nil, 1); !errors.Is(err, plugin.ErrUnknownSource) {
		t.Fatalf("unknown source: %v", err)
	}
	if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "bad:"}); err == nil {
		t.Fatal("manga without URL accepted")
	}
	page, err = p.Search(ctx, "fiction", map[string]string{"token": "secret"}, plugin.SearchQuery{Query: "pref:token"})
	if err != nil || page.Manga[0].Title != "=secret" {
		t.Fatalf("secret pref = %+v, %v", page, err)
	}
}

// TestGuestFailures checks that a panicking, exiting or runaway guest
// fails only its own call and the plugin keeps serving.
func TestGuestFailures(t *testing.T) {
	t.Parallel()
	// The ordinary calls run under this timeout too, so it leaves room for a
	// loaded machine to instantiate the plugin.
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), CallTimeout: 2 * time.Second})
	p := load(t, rt, nil)
	ctx := context.Background()
	var pe *plugin.Error
	if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "panic:"}); !errors.As(err, &pe) || pe.Code != "panic" {
		t.Fatalf("panic: %v", err)
	}
	if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "exit:"}); err == nil {
		t.Fatal("exit reported no error")
	}
	start := time.Now()
	if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "spin:"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("spin: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("runaway guest stopped after %v", d)
	}
	// A sleeping guest blocks in the host, out of reach of wazero's own
	// context checks; the timeout must still end the call.
	start = time.Now()
	if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "sleep:"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sleep: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("sleeping guest stopped after %v", d)
	}
	if _, err := p.Popular(ctx, "fiction", nil, 1); err != nil {
		t.Fatalf("plugin unusable after failures: %v", err)
	}
}

// TestPanicAndMalformedReplyDestroyInstance checks that a guest panic or a
// malformed JSON reply destroys the WASI instance instead of returning it to
// the idle pool, while ordinary business errors keep reusing the healthy
// instance and all error/timeout/cancel paths keep live/idle counts clean.
func TestPanicAndMalformedReplyDestroyInstance(t *testing.T) {
	t.Parallel()
	t.Run("panic after mutating package state", func(t *testing.T) {
		rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), MaxInstances: 1})
		p := load(t, rt, nil)
		ctx := context.Background()

		var pe *plugin.Error
		if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "panic-state:"}); !errors.As(err, &pe) || pe.Code != "panic" {
			t.Fatalf("panic-state = %v, want panic error", err)
		}
		if live, idle := plugin.PoolCounts(p); live != 0 || idle != 0 {
			t.Fatalf("after panic-state: live=%d idle=%d, want 0/0", live, idle)
		}
		page, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "state:"})
		if err != nil {
			t.Fatalf("state after panic-state: %v", err)
		}
		if got := page.Manga[0].Title; got != "poisoned=false calls=1" {
			t.Fatalf("state after panic-state = %q, want %q", got, "poisoned=false calls=1")
		}
		if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
			t.Fatalf("after clean state call: live=%d idle=%d, want 1/1", live, idle)
		}
	})

	t.Run("panic while holding mutex", func(t *testing.T) {
		rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), MaxInstances: 1, CallTimeout: 3 * time.Second})
		p := load(t, rt, nil)
		ctx := context.Background()

		var pe *plugin.Error
		if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "panic-lock:"}); !errors.As(err, &pe) || pe.Code != "panic" {
			t.Fatalf("panic-lock = %v, want panic error", err)
		}
		if live, idle := plugin.PoolCounts(p); live != 0 || idle != 0 {
			t.Fatalf("after panic-lock: live=%d idle=%d, want 0/0", live, idle)
		}
		page, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "lock:"})
		if err != nil {
			t.Fatalf("lock after panic-lock: %v", err)
		}
		if got := page.Manga[0].Title; got != "unlocked" {
			t.Fatalf("lock after panic-lock = %q, want %q", got, "unlocked")
		}
		if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
			t.Fatalf("after clean lock call: live=%d idle=%d, want 1/1", live, idle)
		}
	})

	t.Run("malformed JSON reply", func(t *testing.T) {
		wasm := buildMalformedReplyPlugin(t)
		rt := newRuntime(t, plugin.Config{MaxInstances: 1})
		p, err := rt.Load(context.Background(), wasm)
		if err != nil {
			t.Fatalf("load malformed-reply plugin: %v", err)
		}
		ctx := context.Background()

		// Malformed JSON envelope.
		var pe *plugin.Error
		if _, err := p.Search(ctx, "badjson", nil, plugin.SearchQuery{Query: "bad-envelope"}); !errors.As(err, &pe) || pe.Code != "bad_reply" || errors.Unwrap(err) == nil {
			t.Fatalf("bad-envelope = %v, want *plugin.Error{Code: bad_reply} wrapping decode error", err)
		}
		if live, idle := plugin.PoolCounts(p); live != 0 || idle != 0 {
			t.Fatalf("after bad-envelope: live=%d idle=%d, want 0/0", live, idle)
		}

		// Valid JSON envelope but unmarshalable result shape.
		pe = nil
		if _, err := p.Search(ctx, "badjson", nil, plugin.SearchQuery{Query: "bad-result"}); !errors.As(err, &pe) || pe.Code != "bad_reply" || errors.Unwrap(err) == nil {
			t.Fatalf("bad-result = %v, want *plugin.Error{Code: bad_reply} wrapping decode error", err)
		}
		if live, idle := plugin.PoolCounts(p); live != 0 || idle != 0 {
			t.Fatalf("after bad-result: live=%d idle=%d, want 0/0", live, idle)
		}

		// Subsequent valid call runs on a fresh instance and leaves it healthy.
		page, err := p.Search(ctx, "badjson", nil, plugin.SearchQuery{Query: "ok"})
		if err != nil {
			t.Fatalf("ok after malformed reply: %v", err)
		}
		if got := page.Manga[0].Title; got != "calls=1" {
			t.Fatalf("ok after malformed reply = %q, want %q (fresh instance)", got, "calls=1")
		}
		if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
			t.Fatalf("after ok call: live=%d idle=%d, want 1/1", live, idle)
		}
	})

	t.Run("business errors reuse healthy instance", func(t *testing.T) {
		rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), MaxInstances: 1})
		p := load(t, rt, nil)
		ctx := context.Background()

		// Warm up the instance and record calls=1.
		page, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "state:"})
		if err != nil || page.Manga[0].Title != "poisoned=false calls=1" {
			t.Fatalf("initial state = %+v, %v", page, err)
		}

		// "failed" business error keeps the instance alive and idle.
		var pe *plugin.Error
		if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "fail:"}); !errors.As(err, &pe) || pe.Code != "failed" {
			t.Fatalf("fail = %v, want failed error", err)
		}
		if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
			t.Fatalf("after failed error: live=%d idle=%d, want 1/1", live, idle)
		}

		// "unsupported" business error keeps the instance alive and idle.
		if _, err := p.Latest(ctx, "fiction", nil, 1); !errors.Is(err, plugin.ErrUnsupported) {
			t.Fatalf("latest = %v, want ErrUnsupported", err)
		}
		if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
			t.Fatalf("after unsupported error: live=%d idle=%d, want 1/1", live, idle)
		}

		// Next state call proves the exact same instance was reused (calls=2).
		page, err = p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "state:"})
		if err != nil || page.Manga[0].Title != "poisoned=false calls=2" {
			t.Fatalf("state after business errors = %+v, %v; want calls=2 on reused instance", page, err)
		}
	})

	t.Run("instance counts clean across crash, timeout, and cancel", func(t *testing.T) {
		// The timeout also bounds starting the instance and reading the manifest,
		// so it must leave room for a busy machine; only the spin call uses it up.
		rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), MaxInstances: 1, CallTimeout: 3 * time.Second})
		p := load(t, rt, nil)
		ctx := context.Background()

		// Guest crash (os.Exit).
		if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "exit:"}); err == nil {
			t.Fatal("exit returned nil error")
		}
		if live, idle := plugin.PoolCounts(p); live != 0 || idle != 0 {
			t.Fatalf("after exit: live=%d idle=%d, want 0/0", live, idle)
		}

		// Call timeout (spin).
		if _, err := p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "spin:"}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("spin = %v, want DeadlineExceeded", err)
		}
		if live, idle := plugin.PoolCounts(p); live != 0 || idle != 0 {
			t.Fatalf("after spin timeout: live=%d idle=%d, want 0/0", live, idle)
		}

		// Caller cancellation (sleep).
		cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		_, err := p.Search(cctx, "fiction", nil, plugin.SearchQuery{Query: "sleep:"})
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("cancelled sleep = %v, want DeadlineExceeded", err)
		}
		if live, idle := plugin.PoolCounts(p); live != 0 || idle != 0 {
			t.Fatalf("after caller cancel: live=%d idle=%d, want 0/0", live, idle)
		}

		// Plugin remains usable and closes cleanly with 0 live / 0 idle.
		if _, err := p.Popular(ctx, "fiction", nil, 1); err != nil {
			t.Fatalf("popular after failures: %v", err)
		}
		if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
			t.Fatalf("after recovery: live=%d idle=%d, want 1/1", live, idle)
		}
		p.Close()
		if live, idle := plugin.PoolCounts(p); live != 0 || idle != 0 {
			t.Fatalf("after Close: live=%d idle=%d, want 0/0", live, idle)
		}
	})
}

// buildMalformedReplyPlugin builds a minimal fictional WASI plugin that speaks
// the Shiki ABI directly so tests can return malformed JSON replies without
// modifying the sdk package.
func buildMalformedReplyPlugin(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	const goMod = "module shiki.test/badjson\n\ngo 1.24\n"
	const mainGo = `package main

import (
	"encoding/json"
	"fmt"
	"unsafe"
)

var (
	pinned = map[uint32][]byte{}
	calls  int
)

//go:wasmexport shiki_abi
func shikiABI() uint32 { return 1 }

//go:wasmexport shiki_alloc
func shikiAlloc(size uint32) uint32 { return pin(make([]byte, max(size, 1))) }

//go:wasmexport shiki_free
func shikiFree(p uint32) { delete(pinned, p) }

//go:wasmexport shiki_call
func shikiCall(p, n uint32) uint64 {
	b := pinned[p]
	if uint32(len(b)) < n {
		b = nil
	} else {
		b = b[:n]
	}
	var req struct {
		Method string ` + "`json:\"method\"`" + `
		Search *struct {
			Query string ` + "`json:\"query\"`" + `
		} ` + "`json:\"search\"`" + `
	}
	_ = json.Unmarshal(b, &req)
	var out []byte
	switch {
	case req.Method == "manifest":
		out = []byte(` + "`{\"result\":{\"abi\":1,\"id\":\"badjson\",\"version\":\"1.0.0\",\"sources\":[{\"key\":\"badjson\",\"name\":\"畸形测试\",\"lang\":\"zh\"}]}}`" + `)
	case req.Search != nil && req.Search.Query == "bad-envelope":
		calls++
		out = []byte("{not-json")
	case req.Search != nil && req.Search.Query == "bad-result":
		calls++
		out = []byte(` + "`{\"result\":123}`" + `)
	default:
		calls++
		out = []byte(fmt.Sprintf(` + "`{\"result\":{\"manga\":[{\"url\":\"/ok\",\"title\":\"calls=%d\"}]}}`" + `, calls))
	}
	return uint64(pin(out))<<32 | uint64(len(out))
}

func pin(b []byte) uint32 {
	p := uint32(uintptr(unsafe.Pointer(unsafe.SliceData(b))))
	pinned[p] = b
	return p
}

func main() {}
`
	if err := os.WriteFile(dir+"/go.mod", []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/main.go", []byte(mainGo), 0o600); err != nil {
		t.Fatal(err)
	}
	return plugintest.Build(t, dir, nil)
}

// TestCompileTimeout: compiling stops at the deadline. No compilation
// cache, so the module really compiles.
// TestCompileTimeout holds a compile past its deadline, as a module wazero
// cannot stop compiling would. Loading it gives up at the deadline, other
// plugins keep serving, the runtime closes, and the module that compiles
// in the end is freed.
func TestCompileTimeout(t *testing.T) {
	// No compilation cache: with one, wazero keeps its engine past the
	// runtime, and a compile outliving the runtime would go unnoticed.
	rt, err := plugin.NewRuntime(context.Background(), plugin.Config{Transport: fictionSite(t, nil)})
	if err != nil {
		t.Fatal(err)
	}
	release, done := make(chan struct{}), make(chan *plugin.HeldModule, 32)
	defer close(release)

	// A caller that already gave up starts no compile, even with slots
	// free (select may still pick a free slot over its done context): such
	// a compile would sit in the held seam with its slot, and the plain
	// load after it could not get one.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	restore, _ := plugin.HoldCompiles(release, done)
	cancelWasm := plugintest.ManifestStub(`{"abi":1,"id":"cancel-test","version":"1.9.0","sources":[{"key":"s","name":"S","lang":"zh"}]}`)
	for range 20 {
		if _, err := rt.Load(gone, cancelWasm); !errors.Is(err, context.Canceled) {
			restore()
			t.Fatalf("load after giving up = %v", err)
		}
	}
	restore()
	plugin.SetCompileTimeout(rt, 30*time.Second)
	other, err := rt.Load(context.Background(), plugintest.ManifestStub(`{"abi":1,"id":"other","version":"1.0.0","sources":[{"key":"fiction","name":"S","lang":"zh"}]}`))
	if err != nil {
		t.Fatalf("load after cancelled loads: %v", err)
	}

	plugin.SetCompileTimeout(rt, 100*time.Millisecond)
	restore, started := plugin.HoldCompiles(release, done)
	defer restore()

	// Two compiles overrun and hold both compile slots; a third never
	// starts.
	for _, v := range []string{"2.0.0", "2.0.1", "2.0.2"} {
		wasm := plugintest.ManifestStub(fmt.Sprintf(`{"abi":1,"id":"timeout-%s","version":"%s","sources":[{"key":"s","name":"S","lang":"zh"}]}`, v, v))
		start := time.Now()
		if _, err := rt.Load(context.Background(), wasm); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("load %s = %v, want the compile deadline", v, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("load %s gave up after %v", v, d)
		}
	}
	// A caller that gives up while waiting for a slot leaves nothing queued:
	// its compile never runs once the slots free up.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, err = rt.Load(ctx, plugintest.ManifestStub(`{"abi":1,"id":"timeout-2.0.3","version":"2.0.3","sources":[{"key":"s","name":"S","lang":"zh"}]}`))
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("load giving up = %v", err)
	}
	if _, err := other.Search(context.Background(), "fiction", nil, plugin.SearchQuery{}); err != nil {
		t.Fatalf("another plugin: %v", err)
	}
	// The held compiles ignore Close stopping them; it gives up on them.
	defer plugin.SetCloseWait(10 * time.Millisecond)()
	if err := rt.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	release <- struct{}{}
	release <- struct{}{}
	for range 2 {
		m := <-done
		if m == nil {
			t.Fatal("held compile failed")
		}
		for deadline := time.Now().Add(5 * time.Second); !m.Closed.Load(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the late module was not freed")
			}
		}
	}
	if n := started(); n != 2 {
		t.Fatalf("%d compiles started, want only the two that overran", n)
	}
}

// TestDialGuard runs a real plugin call with the production transport
// against a loopback server: even when the plugin declares those hosts in its
// manifest, the dial guard must refuse non-public addresses and the request
// must never arrive.
func TestDialGuard(t *testing.T) {
	t.Parallel()
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Store(true) }))
	defer srv.Close()
	rt := newRuntime(t, plugin.Config{})
	p := load(t, rt, map[string]string{"hosts": "127.0.0.1,::ffff:127.0.0.1,localhost"})
	for _, u := range []string{srv.URL, strings.Replace(srv.URL, "127.0.0.1", "[::ffff:127.0.0.1]", 1), "http://localhost:" + srv.URL[strings.LastIndex(srv.URL, ":")+1:]} {
		_, err := p.Search(context.Background(), "fiction", nil, plugin.SearchQuery{Query: "fetch:" + u})
		if err == nil || !strings.Contains(err.Error(), "non-public") {
			t.Errorf("%s: %v", u, err)
		}
	}
	if hit.Load() {
		t.Fatal("plugin reached a loopback server")
	}
}

// TestHostRefusesBadRequestBuffers: a plugin handing the host a request
// outside its memory, or past the size limit, gets an error back, and the
// host reads nothing.
func TestHostRefusesBadRequestBuffers(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil)})
	p := load(t, rt, nil)
	for _, q := range []string{"rawhttp:4294967280:64", "rawhttp:16:" + strconv.Itoa(4<<20+1)} {
		page, err := p.Search(context.Background(), "fiction", nil, plugin.SearchQuery{Query: q})
		if err != nil || len(page.Manga) != 1 || page.Manga[0].Title != "=bad request buffer" {
			t.Errorf("%s = %+v, %v", q, page, err)
		}
	}
}

func TestPoolConcurrencyAndIdle(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, &hits), IdleTimeout: 50 * time.Millisecond, MaxInstances: 2})
	p := load(t, rt, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			if _, err := p.Popular(context.Background(), "fiction", nil, 1); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if hits.Load() != 8 {
		t.Fatalf("%d requests", hits.Load())
	}
	if compiled, live := plugin.Resident(p); !compiled || live == 0 {
		t.Fatalf("after use: compiled %v, %d instances", compiled, live)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		compiled, live := plugin.Resident(p)
		if !compiled && live == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle plugin still holds compiled %v, %d instances", compiled, live)
		}
	}
	if _, err := p.Popular(context.Background(), "fiction", nil, 1); err != nil {
		t.Fatalf("after idle: %v", err)
	}
	p.Close()
	if _, err := p.Popular(context.Background(), "fiction", nil, 1); !errors.Is(err, plugin.ErrClosed) {
		t.Fatalf("after close: %v", err)
	}
}

// TestSlowStartBlocksNoRelease checks that an instance whose start
// functions take a while does not hold up calls on the plugin's other
// instances, which must be able to finish and give theirs back meanwhile.
func TestSlowStartBlocksNoRelease(t *testing.T) {
	t.Parallel()
	// Long enough that a scheduling delay on a busy machine stays below start/2.
	const start = time.Second
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), MaxInstances: 2})
	p := load(t, rt, map[string]string{"initSleep": start.String()})
	// The first call keeps the instance Load left idle, until cancelled.
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan time.Time, 1)
	go func() {
		p.Search(ctx, "fiction", nil, plugin.SearchQuery{Query: "sleep", Page: 1})
		first <- time.Now()
	}()
	for _, live := plugin.Resident(p); live != 1; _, live = plugin.Resident(p) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let the call take the instance
	// The second needs a new instance, which takes start to begin.
	second := make(chan error, 1)
	go func() {
		_, err := p.Search(context.Background(), "fiction", nil, plugin.SearchQuery{Query: "pref:mirror", Page: 1})
		second <- err
	}()
	time.Sleep(start / 5)
	cancelled := time.Now()
	cancel()
	if took := (<-first).Sub(cancelled); took > start/2 {
		t.Errorf("a cancelled call took %v to return while another instance started", took)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	// Closing waits for an instance still starting, and frees it.
	rt = newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), MaxInstances: 1})
	p = load(t, rt, map[string]string{"initSleep": start.String()})
	plugin.DropIdle(p)
	third := make(chan error, 1)
	go func() {
		_, err := p.Search(context.Background(), "fiction", nil, plugin.SearchQuery{Query: "pref:mirror", Page: 1})
		third <- err
	}()
	time.Sleep(start / 5)
	p.Close()
	if compiled, live := plugin.Resident(p); compiled || live != 0 {
		t.Fatalf("after close: compiled %v, %d instances", compiled, live)
	}
	if err := <-third; !errors.Is(err, plugin.ErrClosed) {
		t.Fatalf("call starting an instance during close = %v", err)
	}
}

func TestLogs(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), Log: slog.New(slog.NewJSONHandler(&buf, nil))})
	p := load(t, rt, nil)
	if _, err := p.Search(context.Background(), "fiction", map[string]string{"token": "tok-secret"}, plugin.SearchQuery{Query: "log:你好"}); err != nil {
		t.Fatal(err)
	}
	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace([]byte(buf.String())), &line); err != nil {
		t.Fatalf("log %q: %v", buf.String(), err)
	}
	if line["msg"] != "plugin log" || line["plugin"] != "fiction" || line["source"] != "fiction" {
		t.Fatalf("log = %v", line)
	}
	if strings.Contains(buf.String(), "tok-secret") {
		t.Fatal("preference value logged")
	}
}

func TestCrashStderr(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	rt := newRuntime(t, plugin.Config{Log: slog.New(slog.NewJSONHandler(&buf, nil))})
	p := load(t, rt, nil)
	const diagnostic = "fiction: could not open catalog\n"
	_, err := p.Search(t.Context(), "fiction", nil, plugin.SearchQuery{Query: "exit:" + diagnostic})
	var pe *plugin.Error
	if !errors.As(err, &pe) || pe.Code != "crashed" {
		t.Fatalf("exit: %v; want a plugin crash", err)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(buf.String()), &line); err != nil {
		t.Fatalf("log %q: %v", buf.String(), err)
	}
	if line["msg"] != "plugin crashed" || line["stderr"] != diagnostic {
		t.Fatalf("crash log = %v; want stderr %q", line, diagnostic)
	}
}

func TestCrashStderrRedactsURLsAndSecrets(t *testing.T) {
	t.Parallel()
	const (
		markerToken = "FICTIONAL_QUERY_TOKEN_98765"
		markerPass  = "FICTIONAL_USERINFO_PASS_43210"
		secretPref  = "fictional-pref-secret-11111"
	)
	var buf syncBuffer
	rt := newRuntime(t, plugin.Config{Log: slog.New(slog.NewJSONHandler(&buf, nil))})
	p := load(t, rt, nil)
	diagnostic := "fetch failed (" + secretPref + "): https://demo:" + markerPass + "@cdn.fiction.test/ch/1?token=" + markerToken + "#frag\n"
	_, err := p.Search(t.Context(), "fiction", map[string]string{"token": secretPref}, plugin.SearchQuery{Query: "exit:" + diagnostic})
	var pe *plugin.Error
	if !errors.As(err, &pe) || pe.Code != "crashed" {
		t.Fatalf("exit: %v; want a plugin crash", err)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(buf.String()), &line); err != nil {
		t.Fatalf("log %q: %v", buf.String(), err)
	}
	want := "fetch failed (***): https://cdn.fiction.test/ch/1\n"
	if line["msg"] != "plugin crashed" || line["stderr"] != want {
		t.Fatalf("crash log = %v; want stderr %q", line, want)
	}
	for _, leak := range []string{markerToken, markerPass, secretPref} {
		if strings.Contains(buf.String(), leak) {
			t.Fatalf("crash log leaked %q: %s", leak, buf.String())
		}
	}
}

func TestHostLogRedactsURLs(t *testing.T) {
	t.Parallel()
	const (
		markerToken = "FICTIONAL_QUERY_TOKEN_98765"
		markerPass  = "FICTIONAL_USERINFO_PASS_43210"
	)
	var buf syncBuffer
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), Log: slog.New(slog.NewJSONHandler(&buf, nil))})
	p := load(t, rt, nil)

	msg := "fetch failed: https://demo:" + markerPass + "@cdn.fiction.test/ch/1?token=" + markerToken + "#frag"
	if _, err := p.Search(t.Context(), "fiction", nil, plugin.SearchQuery{Query: "log:" + msg}); err != nil {
		t.Fatal(err)
	}
	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace([]byte(buf.String())), &line); err != nil {
		t.Fatalf("log %q: %v", buf.String(), err)
	}
	if line["msg"] != "plugin log" || line["text"] != "fetch failed: https://cdn.fiction.test/ch/1" {
		t.Fatalf("host log = %v", line)
	}
	for _, leak := range []string{markerToken, markerPass} {
		if strings.Contains(buf.String(), leak) {
			t.Fatalf("host log leaked %q: %s", leak, buf.String())
		}
	}

	// Truncation boundary: cut before '@' in userinfo past maxLogLine (2 KiB).
	prevLen := len(buf.String())
	longMsg := strings.Repeat("a", 2030) + " https://demo:" + markerPass + "@cdn.fiction.test/ch/2?token=" + markerToken
	if _, err := p.Search(t.Context(), "fiction", nil, plugin.SearchQuery{Query: "log:" + longMsg}); err != nil {
		t.Fatal(err)
	}
	second := buf.String()[prevLen:]
	if strings.Contains(second, "demo:") || strings.Contains(second, "FICTIONAL_") {
		t.Fatalf("truncated host log leaked URL credentials: %s", second)
	}
}

func TestLoadRejects(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t, plugin.Config{})
	ctx := context.Background()
	if _, err := rt.Load(ctx, []byte("not wasm")); err == nil {
		t.Fatal("garbage loaded")
	}
	for name, manifest := range map[string]string{
		"bad version": `{"abi":1,"id":"fiction","version":"1.0","sources":[{"key":"fiction","name":"S","lang":"zh"}]}`,
		"bad id":      `{"abi":1,"id":"BadID","version":"1.0.0","sources":[{"key":"fiction","name":"S","lang":"zh"}]}`,
		"bad key":     `{"abi":1,"id":"fiction","version":"1.0.0","sources":[{"key":"mihon:1","name":"S","lang":"zh"}]}`,
	} {
		if _, err := rt.Load(ctx, plugintest.ManifestStub(manifest)); err == nil || !strings.Contains(err.Error(), "manifest") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestLoadRejectsBigManifest: a manifest past its size limit is refused
// before the host copies it out of guest memory.
func TestLoadRejectsBigManifest(t *testing.T) {
	rt := newRuntime(t, plugin.Config{})
	defer plugin.SetMaxManifestReply(64)()
	_, err := rt.Load(context.Background(), plugintest.Fiction(t, nil))
	if err == nil || !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("Load = %v, want a manifest size error", err)
	}
}

func buildManifestErrorSDKPlugin(t *testing.T, dir, mode string) []byte {
	t.Helper()
	sdkDir, err := filepath.Abs(filepath.Join("..", "..", "sdk"))
	if err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module shiki.test/manifesterr\n\ngo 1.27.3\n\nrequire github.com/MERURUXD/shiki/sdk v0.0.0\n\nreplace github.com/MERURUXD/shiki/sdk => %s\n", filepath.ToSlash(sdkDir))
	mainGo := `package main

import (
	"errors"

	"github.com/MERURUXD/shiki/sdk"
)

var mode = "no_register"

func init() {
	switch mode {
	case "bad_login":
		sdk.Register(sdk.Plugin{ID: "bad-login", Version: "1.0.0", Sources: []sdk.Source{badLoginSource{}}})
	case "panic_info":
		sdk.Register(sdk.Plugin{ID: "panic-info", Version: "1.0.0", Sources: []sdk.Source{panicInfoSource{}}})
	case "no_register":
		// intentionally omit sdk.Register
	}
}

func main() {}

type stubSource struct{}

func (stubSource) Popular(*sdk.Env, int) (sdk.MangaPage, error)        { return sdk.MangaPage{}, errors.New("unused") }
func (stubSource) Latest(*sdk.Env, int) (sdk.MangaPage, error)         { return sdk.MangaPage{}, errors.New("unused") }
func (stubSource) Search(*sdk.Env, sdk.SearchQuery) (sdk.MangaPage, error) { return sdk.MangaPage{}, errors.New("unused") }
func (stubSource) Details(*sdk.Env, string) (sdk.Manga, error)         { return sdk.Manga{}, errors.New("unused") }
func (stubSource) Chapters(*sdk.Env, string) ([]sdk.Chapter, error)    { return nil, errors.New("unused") }
func (stubSource) Pages(*sdk.Env, string) ([]sdk.Page, error)          { return nil, errors.New("unused") }

type badLoginSource struct{ stubSource }

func (badLoginSource) Info() sdk.SourceInfo {
	return sdk.SourceInfo{
		Key:   "bad-login",
		Name:  "Bad Login",
		Lang:  "en",
		Hosts: []string{"api.fiction.test"},
		Login: []sdk.Field{{Key: "user", Type: sdk.FieldText, Name: "User"}},
	}
}

type panicInfoSource struct{ stubSource }

func (panicInfoSource) Info() sdk.SourceInfo {
	panic("info failed at https://user:secret@api.fiction.test/info?token=topsecret#frag")
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o600); err != nil {
		t.Fatal(err)
	}
	return plugintest.Build(t, dir, map[string]string{"mode": mode})
}

func buildRawManifestReplyPlugin(t *testing.T, _ string, mode string) []byte {
	t.Helper()
	switch mode {
	case "empty":
		return plugintest.StaticReply([]byte(`{"result":null,"error":null}`))
	case "malformed":
		return plugintest.StaticReply([]byte("{not-json"))
	default:
		t.Fatalf("unknown raw manifest mode %q", mode)
		return nil
	}
}

// TestLoadManifestSDKErrors verifies that structured SDK errors during manifest
// loading are preserved (with URLs redacted) instead of being swallowed as
// "bad manifest reply: <nil>", and that empty/malformed manifest replies return
// clear diagnostics.
func TestLoadManifestSDKErrors(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t, plugin.Config{})
	ctx := context.Background()
	sdkDir := t.TempDir()
	rawDir := t.TempDir()

	sdkCases := []struct {
		name        string
		mode        string
		wantCode    string
		wantContain string
		forbid      []string
	}{
		{
			name:        "bad_login",
			mode:        "bad_login",
			wantCode:    "failed",
			wantContain: "has a login form but no Login method",
			forbid:      []string{"bad manifest reply", "<nil>", "plugin : "},
		},
		{
			name:        "panic_info_redacts_url",
			mode:        "panic_info",
			wantCode:    "panic",
			wantContain: "https://api.fiction.test/info",
			forbid:      []string{"bad manifest reply", "<nil>", "plugin : ", "user:secret", "topsecret", "#frag"},
		},
		{
			name:        "no_register",
			mode:        "no_register",
			wantCode:    "failed",
			wantContain: "no plugin registered",
			forbid:      []string{"bad manifest reply", "<nil>", "plugin : "},
		},
	}

	for _, tc := range sdkCases {
		t.Run(tc.name, func(t *testing.T) {
			wasm := buildManifestErrorSDKPlugin(t, sdkDir, tc.mode)
			_, err := rt.Load(ctx, wasm)
			if err == nil {
				t.Fatal("Load succeeded, want error")
			}
			var pe *plugin.Error
			if !errors.As(err, &pe) {
				t.Fatalf("Load err = %T (%v), want *plugin.Error", err, err)
			}
			if pe.Code != tc.wantCode {
				t.Errorf("Error.Code = %q, want %q (err=%v)", pe.Code, tc.wantCode, err)
			}
			if !strings.Contains(pe.Message, tc.wantContain) {
				t.Errorf("Error.Message = %q, want substring %q", pe.Message, tc.wantContain)
			}
			if !strings.HasPrefix(err.Error(), "plugin: ") {
				t.Errorf("Error() = %q, want prefix %q", err.Error(), "plugin: ")
			}
			for _, bad := range tc.forbid {
				if strings.Contains(err.Error(), bad) || strings.Contains(pe.Message, bad) {
					t.Errorf("err %q must not contain %q", err.Error(), bad)
				}
			}
		})
	}

	t.Run("empty_reply", func(t *testing.T) {
		wasm := buildRawManifestReplyPlugin(t, rawDir, "empty")
		_, err := rt.Load(ctx, wasm)
		if err == nil {
			t.Fatal("Load succeeded, want error")
		}
		if !strings.Contains(err.Error(), "empty manifest reply") {
			t.Errorf("Load err = %q, want substring %q", err.Error(), "empty manifest reply")
		}
		if strings.Contains(err.Error(), "<nil>") {
			t.Errorf("Load err = %q, must not contain <nil>", err.Error())
		}
	})

	t.Run("malformed_json", func(t *testing.T) {
		wasm := buildRawManifestReplyPlugin(t, rawDir, "malformed")
		_, err := rt.Load(ctx, wasm)
		if err == nil {
			t.Fatal("Load succeeded, want error")
		}
		if !strings.Contains(err.Error(), "bad manifest reply") {
			t.Errorf("Load err = %q, want substring %q", err.Error(), "bad manifest reply")
		}
		if strings.Contains(err.Error(), "<nil>") {
			t.Errorf("Load err = %q, must not contain <nil>", err.Error())
		}
	})
}

// TestLoadRejectsMalformedABI feeds modules that export every required
// name but not in a shape the host can drive; Load must refuse them
// instead of panicking on the results.
func TestLoadRejectsMalformedABI(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t, plugin.Config{})
	for name, wasm := range map[string][]byte{
		"abi returns nothing": stubModule(false, true),
		"no memory":           stubModule(true, false),
	} {
		_, err := rt.Load(context.Background(), wasm)
		if err == nil || !strings.Contains(err.Error(), "not a Shiki plugin") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := rt.Load(context.Background(), stubModule(true, true)); err != nil &&
		strings.Contains(err.Error(), "not a Shiki plugin") {
		t.Errorf("well-formed stub rejected by the export check: %v", err)
	}
}

// stubModule hand-assembles a module exporting the four entry points,
// each returning zero. abiOK picks shiki_abi's result type; memory picks
// whether a memory is exported.
func stubModule(abiOK, memory bool) []byte {
	const i32, i64 = 0x7f, 0x7e
	section := func(id byte, items ...[]byte) []byte {
		body := []byte{byte(len(items))}
		for _, it := range items {
			body = append(body, it...)
		}
		return append([]byte{id, byte(len(body))}, body...)
	}
	name := func(s string) []byte { return append([]byte{byte(len(s))}, s...) }
	types := section(1,
		[]byte{0x60, 0, 0},           // 0: () -> ()
		[]byte{0x60, 0, 1, i32},      // 1: () -> i32
		[]byte{0x60, 1, i32, 1, i32}, // 2: i32 -> i32
		[]byte{0x60, 1, i32, 0},      // 3: i32 -> ()
		[]byte{0x60, 2, i32, i32, 1, i64},
	)
	abiType := byte(0)
	if abiOK {
		abiType = 1
	}
	funcs := section(3, []byte{abiType}, []byte{2}, []byte{3}, []byte{4})
	exports := [][]byte{
		append(name("shiki_abi"), 0, 0),
		append(name("shiki_alloc"), 0, 1),
		append(name("shiki_free"), 0, 2),
		append(name("shiki_call"), 0, 3),
	}
	ret := func(b ...byte) []byte { return append([]byte{byte(len(b) + 1), 0}, b...) }
	abiBody := ret(0x0b)
	if abiOK {
		abiBody = ret(0x41, 0, 0x0b)
	}
	code := section(10, abiBody, ret(0x41, 0, 0x0b), ret(0x0b), ret(0x42, 0, 0x0b))
	m := append([]byte("\x00asm\x01\x00\x00\x00"), types...)
	m = append(m, funcs...)
	if memory {
		m = append(m, section(5, []byte{0, 1})...)
		exports = append(exports, append(name("memory"), 2, 0))
	}
	m = append(m, section(7, exports...)...)
	return append(m, code...)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestLogRedactsSecrets: a plugin logging a secret preference it was
// handed, as it may when it logs a request or a site's reply, does not put
// the secret in the server's log, as its crash output does not either.
func TestLogRedactsSecrets(t *testing.T) {
	t.Parallel()
	var buf syncBuffer
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), Log: slog.New(slog.NewJSONHandler(&buf, nil))})
	p := load(t, rt, nil)
	if _, err := p.Search(context.Background(), "fiction", map[string]string{"token": "tok-secret"},
		plugin.SearchQuery{Query: "log:auth tok-secret for GET /list?auth=tok-secret"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "auth *** for GET /list") ||
		strings.Contains(buf.String(), "tok-secret") ||
		strings.Contains(buf.String(), "auth=") {
		t.Fatalf("log = %s", buf.String())
	}
}

// TestCloseStopsCompiles: closing the runtime while a module compiles
// stops the compile and waits for it, so that wazero no longer writes to
// the compilation cache once Close returns and its owner lets go of the
// directory.
func TestCloseStopsCompiles(t *testing.T) {
	wasm := plugintest.Fiction(t, nil)
	rt, err := plugin.NewRuntime(context.Background(), plugin.Config{CacheDir: t.TempDir(), Transport: fictionSite(t, nil)})
	if err != nil {
		t.Fatal(err)
	}
	started, finished := make(chan struct{}, 1), make(chan error, 1)
	restore := plugin.WatchCompiles(started, finished)
	defer restore()
	loaded := make(chan error, 1)
	go func() {
		_, err := rt.Load(context.Background(), wasm)
		loaded <- err
	}()
	<-started
	start := time.Now()
	if err := rt.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err == nil {
			t.Log("the compile finished before Close stopped it")
		}
	default:
		t.Fatal("Close returned while the module was still compiling")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Close took %v", d)
	}
	if err := <-loaded; !errors.Is(err, plugin.ErrClosed) {
		t.Fatalf("load cut short by Close = %v, want ErrClosed", err)
	}
}

// TestSetLoaderIdleReapAndReload verifies that SetLoader drops raw wasm bytes
// after compilation/reap, reloads on demand concurrently without races, and
// that in-memory Load remains backward compatible.
func TestSetLoaderIdleReapAndReload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wasm := plugintest.Fiction(t, map[string]string{"pluginID": "file-reap", "sourceKey": "file-reap"})
	sum := sha256.Sum256(wasm)
	wasmPath := filepath.Join(t.TempDir(), "file-reap.wasm")
	if err := os.WriteFile(wasmPath, wasm, 0o600); err != nil {
		t.Fatal(err)
	}

	rt := newRuntime(t, plugin.Config{
		IdleTimeout:  60 * time.Millisecond,
		MaxInstances: 4,
		Transport:    fictionSite(t, nil),
	})

	pFile, err := rt.Load(ctx, wasm)
	if err != nil {
		t.Fatal(err)
	}
	pFile.SetLoader(func() ([]byte, error) {
		b, err := os.ReadFile(wasmPath)
		if err != nil {
			return nil, err
		}
		if sha256.Sum256(b) != sum {
			return nil, errors.New("module digest mismatch")
		}
		return b, nil
	})
	if plugin.HasRawWasm(pFile) {
		t.Fatal("SetLoader retained raw wasm bytes after initial load")
	}

	pMem, err := rt.Load(ctx, wasm)
	if err != nil {
		t.Fatal(err)
	}
	if !plugin.HasRawWasm(pMem) {
		t.Fatal("in-memory Load should retain raw wasm bytes for backward compatibility")
	}

	// Wait for the reaper to drop idle instances and compiled modules.
	deadline := time.Now().Add(3 * time.Second)
	for {
		fc, fl := plugin.Resident(pFile)
		mc, ml := plugin.Resident(pMem)
		if !fc && fl == 0 && !mc && ml == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("plugins not reaped in time: file=(%v,%d) mem=(%v,%d)", fc, fl, mc, ml)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if plugin.HasRawWasm(pFile) {
		t.Fatal("file-backed plugin still holds raw wasm after idle reap")
	}

	// Concurrent calls into the reaped file-backed plugin must reload safely.
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			page, err := pFile.Popular(ctx, "file-reap", nil, 1)
			if err != nil {
				errs <- err
				return
			}
			if len(page.Manga) == 0 {
				errs <- errors.New("empty popular page after reload")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if plugin.HasRawWasm(pFile) {
		t.Fatal("file-backed plugin retained raw wasm bytes after reload")
	}

	// In-memory plugin still reloads from its retained wasm slice.
	if page, err := pMem.Popular(ctx, "file-reap", nil, 1); err != nil || len(page.Manga) == 0 {
		t.Fatalf("in-memory plugin reload = %+v, %v", page, err)
	}
}

// TestBadCompilationCacheIsRebuilt: a plugin whose compiled artifact is
// damaged, or cannot be stored, still loads, and the artifact is made again.
func TestBadCompilationCacheIsRebuilt(t *testing.T) {
	wasm := plugintest.ManifestStub(`{"abi":1,"id":"bad-cache","version":"1.0.0","sources":[{"key":"bad-cache","name":"A","lang":"zh"}]}`)
	open := func(t *testing.T, dir string) *plugin.Runtime {
		t.Helper()
		rt, err := plugin.NewRuntime(context.Background(), plugin.Config{CacheDir: dir, Transport: fictionSite(t, nil)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rt.Close(context.Background()) })
		return rt
	}
	load := func(t *testing.T, rt *plugin.Runtime) {
		t.Helper()
		p, err := rt.Load(context.Background(), wasm)
		if err != nil {
			t.Fatal(err)
		}
		p.Close()
	}
	artifacts := func(t *testing.T, dir string) []string {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(dir, "wazero-*", "*"))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	for name, damage := range map[string]func([]byte) []byte{
		"empty":     func([]byte) []byte { return nil },
		"truncated": func(b []byte) []byte { return b[:len(b)/2] },
		"foreign":   func(b []byte) []byte { return bytes.Repeat([]byte{0}, len(b)) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			rt := open(t, dir)
			load(t, rt)
			rt.Close(context.Background())
			files := artifacts(t, dir)
			if len(files) != 1 {
				t.Fatalf("artifacts = %v, want one", files)
			}
			good, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(files[0], damage(bytes.Clone(good)), 0o600); err != nil {
				t.Fatal(err)
			}
			load(t, open(t, dir))
			if again, err := os.ReadFile(files[0]); err != nil || !bytes.Equal(again, good) {
				t.Fatalf("the artifact was not made again: %d bytes, %v", len(again), err)
			}
		})
	}
	t.Run("not_stored", func(t *testing.T) {
		dir := t.TempDir()
		rt := open(t, dir)
		subs, err := filepath.Glob(filepath.Join(dir, "wazero-*"))
		if err != nil || len(subs) != 1 {
			t.Fatalf("cache directories = %v, %v", subs, err)
		}
		// Without its directory the artifact cannot be written, as on a
		// full disk.
		if err := os.Remove(subs[0]); err != nil {
			t.Fatal(err)
		}
		load(t, rt)
	})
	t.Run("bad_module", func(t *testing.T) {
		compiles := 0
		defer plugin.HookCompiles(func() { compiles++ }, nil)()
		if _, err := open(t, t.TempDir()).Load(context.Background(), []byte("not wasm")); err == nil {
			t.Fatal("a module that is not wasm loaded")
		}
		if compiles != 1 {
			t.Fatalf("compiles = %d, want 1", compiles)
		}
	})
}

// TestConcurrentCompileCacheRecordingAndPrune verifies that:
//  1. Two plugins compiling concurrently into the same CacheDir both have their
//     cache artifacts recorded and preserved by PruneCache.
//  2. PruneCache running while a compile is in flight does not delete the newly
//     written artifact before it is recorded.
//  3. PruneCache only removes wazero-* sibling dirs (leaving unrelated entries
//     in CacheDir untouched) and cleans up leftover .tmp files when idle.
func TestConcurrentCompileCacheRecordingAndPrune(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:  dir,
		Transport: fictionSite(t, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(context.Background()) })

	wasmA := plugintest.ManifestStub(`{"abi":1,"id":"conc-a","version":"1.0.0","sources":[{"key":"conc-a","name":"A","lang":"zh"}]}`)
	wasmB := plugintest.ManifestStub(`{"abi":1,"id":"conc-b","version":"1.0.0","sources":[{"key":"conc-b","name":"B","lang":"zh"}]}`)
	wasmC := plugintest.ManifestStub(`{"abi":1,"id":"conc-c","version":"1.0.0","sources":[{"key":"conc-c","name":"C","lang":"zh"}]}`)
	sumHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	shaA, shaB, shaC := sumHex(wasmA), sumHex(wasmB), sumHex(wasmC)

	// 1. Force two compiles to overlap in the snapshot -> compile -> record window.
	entered := make(chan struct{}, 2)
	releaseBoth := make(chan struct{})
	restore := plugin.HookCompiles(func() {
		entered <- struct{}{}
		<-releaseBoth
	}, nil)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, w := range [][]byte{wasmA, wasmB} {
		wg.Add(1)
		go func(wasm []byte) {
			defer wg.Done()
			_, err := rt.Load(ctx, wasm)
			errs <- err
		}(w)
	}
	<-entered
	<-entered
	close(releaseBoth)
	wg.Wait()
	restore()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Load: %v", err)
		}
	}

	// Find active wazero subdir.
	topEntries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var activeSubdir string
	for _, e := range topEntries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "wazero-") {
			activeSubdir = filepath.Join(dir, e.Name())
			break
		}
	}
	if activeSubdir == "" {
		t.Fatal("active wazero cache subdir not found")
	}

	// PruneCache with both A and B active must retain both compiled artifacts.
	if err := rt.PruneCache(map[string]struct{}{shaA: {}, shaB: {}}); err != nil {
		t.Fatalf("PruneCache(A, B): %v", err)
	}
	subEntries, err := os.ReadDir(activeSubdir)
	if err != nil {
		t.Fatal(err)
	}
	if len(subEntries) != 2 {
		t.Fatalf("cache files after concurrent compile + prune = %d, want 2", len(subEntries))
	}

	// 2. PruneCache while compile C has written its artifact but not yet
	// recorded it must skip pruning cacheSubdir and preserve C's artifact.
	wroteC := make(chan struct{})
	finishC := make(chan struct{})
	restore = plugin.HookCompiles(nil, func() {
		close(wroteC)
		<-finishC
	})
	errC := make(chan error, 1)
	go func() {
		_, err := rt.Load(ctx, wasmC)
		errC <- err
	}()
	<-wroteC
	if err := rt.PruneCache(map[string]struct{}{shaA: {}, shaB: {}}); err != nil {
		t.Fatalf("PruneCache during in-flight compile: %v", err)
	}
	close(finishC)
	restore()
	if err := <-errC; err != nil {
		t.Fatalf("Load(C): %v", err)
	}
	if err := rt.PruneCache(map[string]struct{}{shaA: {}, shaB: {}, shaC: {}}); err != nil {
		t.Fatalf("PruneCache(A, B, C): %v", err)
	}
	subEntries, err = os.ReadDir(activeSubdir)
	if err != nil {
		t.Fatal(err)
	}
	if len(subEntries) != 3 {
		t.Fatalf("cache files after in-flight prune + C active = %d, want 3", len(subEntries))
	}

	// 3. Unrelated entries in CacheDir are preserved; stale wazero-* dirs and
	// leftover .tmp files are removed when idle.
	unrelatedFile := filepath.Join(dir, "keep-me.txt")
	unrelatedDir := filepath.Join(dir, "other-data")
	staleWazeroDir := filepath.Join(dir, "wazero-v0.0.0-stale")
	staleTmp := filepath.Join(activeSubdir, "crashed-compile.tmp")
	if err := os.WriteFile(unrelatedFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unrelatedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(staleWazeroDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := rt.PruneCache(map[string]struct{}{shaA: {}, shaB: {}, shaC: {}}); err != nil {
		t.Fatalf("PruneCache hardening check: %v", err)
	}
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Fatalf("unrelated file in CacheDir was removed: %v", err)
	}
	if _, err := os.Stat(unrelatedDir); err != nil {
		t.Fatalf("unrelated dir in CacheDir was removed: %v", err)
	}
	if _, err := os.Stat(staleWazeroDir); !os.IsNotExist(err) {
		t.Fatalf("stale wazero-* dir still exists: %v", err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("leftover .tmp file still exists: %v", err)
	}
}

// TestCanceledContextPreservesIdleInstance checks that calls with an already
// canceled or expired context fail fast without popping and destroying healthy
// idle WASI instances from the pool.
func TestCanceledContextPreservesIdleInstance(t *testing.T) {
	t.Parallel()
	p := load(t, newRuntime(t, plugin.Config{Transport: fictionSite(t, nil)}), nil)

	if _, err := p.Popular(context.Background(), "fiction", nil, 1); err != nil {
		t.Fatalf("warmup Popular: %v", err)
	}
	if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
		t.Fatalf("after warmup PoolCounts = (%d, %d), want (1, 1)", live, idle)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for i := range 32 {
		_, err := p.Popular(canceled, "fiction", nil, 1)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled call %d err = %v, want context.Canceled", i, err)
		}
		if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
			t.Fatalf("after canceled call %d PoolCounts = (%d, %d), want (1, 1)", i, live, idle)
		}
	}

	expired, expireCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expireCancel()
	for i := range 32 {
		_, err := p.Popular(expired, "fiction", nil, 1)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired call %d err = %v, want context.DeadlineExceeded", i, err)
		}
		if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
			t.Fatalf("after expired call %d PoolCounts = (%d, %d), want (1, 1)", i, live, idle)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := p.Popular(canceled, "fiction", nil, 1)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("concurrent canceled call err = %v, want context.Canceled", err)
		}
	}
	if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
		t.Fatalf("after concurrent canceled calls PoolCounts = (%d, %d), want (1, 1)", live, idle)
	}

	if _, err := p.Popular(context.Background(), "fiction", nil, 1); err != nil {
		t.Fatalf("follow-up Popular: %v", err)
	}
	if live, idle := plugin.PoolCounts(p); live != 1 || idle != 1 {
		t.Fatalf("after follow-up Popular PoolCounts = (%d, %d), want (1, 1)", live, idle)
	}
}

// TestCompileLoaderFailureAfterCloseAndUnclosed checks that when an idle-reaped
// plugin's on-demand loader fails during a recompile:
//   - if the plugin was closed concurrently, every waiter sharing that compile
//     receives plugin.ErrClosed rather than the underlying loader error, and no
//     guest call executes;
//   - if the plugin is still open, the original loader error is preserved and a
//     later call can recover once the loader succeeds.
func TestCompileLoaderFailureAfterCloseAndUnclosed(t *testing.T) {
	t.Parallel()

	waitReaped := func(t *testing.T, p *plugin.Plugin) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			compiled, live := plugin.Resident(p)
			if !compiled && live == 0 && !plugin.HasRawWasm(p) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("idle plugin not reaped: compiled=%v live=%d rawWasm=%v", compiled, live, plugin.HasRawWasm(p))
			}
		}
	}

	t.Run("closed during failing loader returns ErrClosed to all waiters", func(t *testing.T) {
		var hits atomic.Int32
		rt := newRuntime(t, plugin.Config{
			Transport:    fictionSite(t, &hits),
			IdleTimeout:  50 * time.Millisecond,
			MaxInstances: 4,
		})
		wasm := plugintest.Fiction(t, nil)
		p, err := rt.Load(context.Background(), wasm)
		if err != nil {
			t.Fatal(err)
		}

		loaderErr := errors.New("module file unreadable; install the same version again to repair it")
		loaderEntered := make(chan struct{})
		releaseLoader := make(chan struct{})
		var enterOnce sync.Once
		p.SetLoader(func() ([]byte, error) {
			enterOnce.Do(func() { close(loaderEntered) })
			<-releaseLoader
			return nil, loaderErr
		})

		waitReaped(t, p)

		const waiters = 3
		errs := make(chan error, waiters)
		var wg sync.WaitGroup
		// First caller triggers compile() and blocks inside loader().
		wg.Go(func() {
			_, callErr := p.Popular(context.Background(), "fiction", nil, 1)
			errs <- callErr
		})
		<-loaderEntered

		// Additional concurrent callers share the in-flight compileCall.
		for range waiters - 1 {
			wg.Go(func() {
				_, callErr := p.Popular(context.Background(), "fiction", nil, 1)
				errs <- callErr
			})
		}
		// Give extra waiters a brief moment to attach to p.compiling before Close.
		time.Sleep(10 * time.Millisecond)

		p.Close()
		close(releaseLoader)

		wg.Wait()
		close(errs)

		for callErr := range errs {
			if !errors.Is(callErr, plugin.ErrClosed) {
				t.Fatalf("closed recompile err = %v, want plugin.ErrClosed", callErr)
			}
			if errors.Is(callErr, loaderErr) {
				t.Fatalf("closed recompile leaked loader error: %v", callErr)
			}
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("site hits during closed recompile = %d, want 0", got)
		}
		if compiled, live := plugin.Resident(p); compiled || live != 0 || plugin.HasRawWasm(p) {
			t.Fatalf("after close: compiled=%v live=%d rawWasm=%v, want false/0/false", compiled, live, plugin.HasRawWasm(p))
		}
	})

	t.Run("unclosed failing loader preserves original error", func(t *testing.T) {
		var hits atomic.Int32
		rt := newRuntime(t, plugin.Config{
			Transport:    fictionSite(t, &hits),
			IdleTimeout:  50 * time.Millisecond,
			MaxInstances: 2,
		})
		wasm := plugintest.Fiction(t, nil)
		p, err := rt.Load(context.Background(), wasm)
		if err != nil {
			t.Fatal(err)
		}

		loaderErr := errors.New("module file unreadable; install the same version again to repair it")
		var failLoader atomic.Bool
		failLoader.Store(true)
		p.SetLoader(func() ([]byte, error) {
			if failLoader.Load() {
				return nil, loaderErr
			}
			return wasm, nil
		})

		waitReaped(t, p)

		_, err = p.Popular(context.Background(), "fiction", nil, 1)
		if !errors.Is(err, loaderErr) {
			t.Fatalf("unclosed loader failure err = %v, want %v", err, loaderErr)
		}
		if errors.Is(err, plugin.ErrClosed) {
			t.Fatalf("unclosed loader failure misclassified as plugin.ErrClosed: %v", err)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("site hits during failed load = %d, want 0", got)
		}

		// Once the loader succeeds again, the unclosed plugin continues serving.
		failLoader.Store(false)
		if _, err := p.Popular(context.Background(), "fiction", nil, 1); err != nil {
			t.Fatalf("follow-up call after loader recovery: %v", err)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("site hits after recovery = %d, want 1", got)
		}
	})
}

func activeCacheSubdir(t *testing.T, cacheDir string) string {
	t.Helper()
	topEntries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("read cache dir: %v", err)
	}
	for _, e := range topEntries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "wazero-") {
			return filepath.Join(cacheDir, e.Name())
		}
	}
	t.Fatal("active wazero cache subdir not found")
	return ""
}

func cacheSnapshot(t *testing.T, cacheDir, activeSubdir string) (files int, totalBytes int64, indexKeys map[string][]string, indexExists bool) {
	t.Helper()
	entries, err := os.ReadDir(activeSubdir)
	if err != nil {
		t.Fatalf("read active cache subdir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			t.Fatalf("stat cache entry %s: %v", e.Name(), err)
		}
		files++
		totalBytes += info.Size()
	}
	b, err := os.ReadFile(filepath.Join(cacheDir, "index.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return files, totalBytes, nil, false
		}
		t.Fatalf("read index.json: %v", err)
	}
	if err := json.Unmarshal(b, &indexKeys); err != nil {
		t.Fatalf("unmarshal index.json: %v", err)
	}
	return files, totalBytes, indexKeys, true
}

func wasmSHA256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestDeferredPruneCacheMultiRoundOverlap(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:  dir,
		Transport: fictionSite(t, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(context.Background()) })

	stubVersion := func(v int) ([]byte, string) {
		w := plugintest.ManifestStub(fmt.Sprintf(`{"abi":1,"id":"overlap","version":"1.0.%d","sources":[{"key":"overlap","name":"O%d","lang":"zh"}]}`, v, v))
		return w, wasmSHA256Hex(w)
	}

	// Load initial version v0 so cacheDir/wazero-* and index.json exist.
	wasm0, _ := stubVersion(0)
	if _, err := rt.Load(ctx, wasm0); err != nil {
		t.Fatalf("Load(v0): %v", err)
	}
	activeSubdir := activeCacheSubdir(t, dir)

	const rounds = 5
	var latestSHA string
	for i := 1; i <= rounds; i++ {
		wasm, sha := stubVersion(i)
		latestSHA = sha

		wrote := make(chan struct{})
		release := make(chan struct{})
		restore := plugin.HookCompiles(nil, func() {
			close(wrote)
			<-release
		})
		errCh := make(chan error, 1)
		go func() {
			_, err := rt.Load(ctx, wasm)
			errCh <- err
		}()

		<-wrote
		if err := rt.PruneCache(map[string]struct{}{sha: {}}); err != nil {
			close(release)
			restore()
			t.Fatalf("round %d PruneCache: %v", i, err)
		}
		close(release)
		restore()
		if err := <-errCh; err != nil {
			t.Fatalf("round %d Load: %v", i, err)
		}
	}

	files, totalBytes, indexKeys, indexExists := cacheSnapshot(t, dir, activeSubdir)
	leaked := files - 1
	stale := len(indexKeys) - 1
	t.Logf("after %d overlapping rounds: cache_files=%d leaked=%d cache_bytes=%d index_keys=%d stale=%d index_exists=%v",
		rounds, files, leaked, totalBytes, len(indexKeys), stale, indexExists)

	if !indexExists {
		t.Fatal("index.json missing when active plugin exists")
	}
	if files != 1 {
		t.Fatalf("cache_files = %d (leaked=%d), want 1", files, leaked)
	}
	if len(indexKeys) != 1 {
		t.Fatalf("index_keys = %d (stale=%d), want 1", len(indexKeys), stale)
	}
	if _, ok := indexKeys[latestSHA]; !ok {
		t.Fatalf("index.json missing latest active sha %s", latestSHA)
	}
}

func TestDeferredPruneCacheMultipleCompilesAndLatestSnapshot(t *testing.T) {
	ctx := context.Background()

	stub := func(id string) ([]byte, string) {
		w := plugintest.ManifestStub(fmt.Sprintf(`{"abi":1,"id":%q,"version":"1.0.0","sources":[{"key":%q,"name":%q,"lang":"zh"}]}`, id, id, id))
		return w, wasmSHA256Hex(w)
	}

	t.Run("latest snapshot wins across concurrent compiles", func(t *testing.T) {
		dir := t.TempDir()
		rt, err := plugin.NewRuntime(ctx, plugin.Config{
			CacheDir:  dir,
			Transport: fictionSite(t, nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rt.Close(context.Background()) })

		wasmA, shaA := stub("multi-a")
		wasmB, shaB := stub("multi-b")
		wasmOld, _ := stub("multi-old")
		wasmC, shaC := stub("multi-c")
		wasmD, shaD := stub("multi-d")

		for _, w := range [][]byte{wasmA, wasmB, wasmOld} {
			if _, err := rt.Load(ctx, w); err != nil {
				t.Fatalf("preload: %v", err)
			}
		}
		activeSubdir := activeCacheSubdir(t, dir)

		entered := make(chan struct{}, 2)
		releaseOne := make(chan struct{})
		releaseTwo := make(chan struct{})
		var seq atomic.Int32
		restore := plugin.HookCompiles(nil, func() {
			n := seq.Add(1)
			entered <- struct{}{}
			if n == 1 {
				<-releaseOne
			} else {
				<-releaseTwo
			}
		})

		errC := make(chan error, 1)
		errD := make(chan error, 1)
		go func() { _, err := rt.Load(ctx, wasmC); errC <- err }()
		go func() { _, err := rt.Load(ctx, wasmD); errD <- err }()

		<-entered
		<-entered
		// First PruneCache keeps A and B; second PruneCache drops B too.
		if err := rt.PruneCache(map[string]struct{}{shaA: {}, shaB: {}}); err != nil {
			t.Fatalf("PruneCache(A, B): %v", err)
		}
		if err := rt.PruneCache(map[string]struct{}{shaA: {}}); err != nil {
			t.Fatalf("PruneCache(A): %v", err)
		}

		close(releaseOne)
		close(releaseTwo)
		restore()
		if err := <-errC; err != nil {
			t.Fatalf("Load(C): %v", err)
		}
		if err := <-errD; err != nil {
			t.Fatalf("Load(D): %v", err)
		}

		files, _, indexKeys, indexExists := cacheSnapshot(t, dir, activeSubdir)
		if !indexExists {
			t.Fatal("index.json missing")
		}
		// Must keep A (from latest snapshot) + C and D (finished while pending),
		// and prune both B and Old.
		if files != 3 {
			t.Fatalf("cache_files = %d, want 3", files)
		}
		if len(indexKeys) != 3 {
			t.Fatalf("index_keys = %d, want 3", len(indexKeys))
		}
		for _, want := range []string{shaA, shaC, shaD} {
			if _, ok := indexKeys[want]; !ok {
				t.Fatalf("index.json missing expected sha %s", want)
			}
		}
		if _, ok := indexKeys[shaB]; ok {
			t.Fatalf("stale shaB was not pruned when superseded by latest PruneCache snapshot")
		}
	})

	t.Run("later PruneCache after first compile finishes drops superseded artifact", func(t *testing.T) {
		dir := t.TempDir()
		rt, err := plugin.NewRuntime(ctx, plugin.Config{
			CacheDir:  dir,
			Transport: fictionSite(t, nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rt.Close(context.Background()) })

		wasmA, shaA := stub("reset-a")
		wasmC, shaC := stub("reset-c")
		wasmD, shaD := stub("reset-d")

		if _, err := rt.Load(ctx, wasmA); err != nil {
			t.Fatalf("preload A: %v", err)
		}
		activeSubdir := activeCacheSubdir(t, dir)

		cWrote := make(chan struct{})
		releaseC := make(chan struct{})
		dEntered := make(chan struct{})
		releaseD := make(chan struct{})
		var phase atomic.Int32
		restore := plugin.HookCompiles(func() {
			if phase.Load() == 1 {
				close(dEntered)
				<-releaseD
			}
		}, func() {
			if phase.CompareAndSwap(0, 1) {
				close(cWrote)
				<-releaseC
			}
		})

		errC := make(chan error, 1)
		errD := make(chan error, 1)
		go func() {
			_, err := rt.Load(ctx, wasmC)
			errC <- err
		}()
		<-cWrote

		// Start D after C has written its artifact so D's before-snapshot
		// includes C's file and D only claims its own artifact.
		go func() {
			_, err := rt.Load(ctx, wasmD)
			errD <- err
		}()
		<-dEntered

		// Initial PruneCache while both C and D are compiling.
		if err := rt.PruneCache(map[string]struct{}{shaA: {}}); err != nil {
			t.Fatalf("first PruneCache: %v", err)
		}
		// Let C finish so shaC is recorded in pendingPruneKeep.
		close(releaseC)
		if err := <-errC; err != nil {
			t.Fatalf("Load(C) failed: %v", err)
		}

		// A fresh PruneCache after C completed excludes shaC, so
		// pendingPruneKeep must be reset while D is still compiling.
		if err := rt.PruneCache(map[string]struct{}{shaA: {}}); err != nil {
			t.Fatalf("second PruneCache: %v", err)
		}
		close(releaseD)
		restore()
		if err := <-errD; err != nil {
			t.Fatalf("Load(D) failed: %v", err)
		}

		files, _, indexKeys, indexExists := cacheSnapshot(t, dir, activeSubdir)
		if !indexExists {
			t.Fatal("index.json missing")
		}
		if files != 2 || len(indexKeys) != 2 {
			t.Fatalf("cache_files=%d index_keys=%d, want 2 and 2", files, len(indexKeys))
		}
		if _, ok := indexKeys[shaC]; ok {
			t.Fatalf("already-finished shaC %s should have been pruned by later PruneCache", shaC)
		}
		for _, want := range []string{shaA, shaD} {
			if _, ok := indexKeys[want]; !ok {
				t.Fatalf("index.json missing expected sha %s", want)
			}
		}
	})
}

func TestDeferredPruneCacheEmptyActiveAndCompileFailure(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:  dir,
		Transport: fictionSite(t, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(context.Background()) })

	wasmA := plugintest.ManifestStub(`{"abi":1,"id":"empty-a","version":"1.0.0","sources":[{"key":"empty-a","name":"A","lang":"zh"}]}`)
	if _, err := rt.Load(ctx, wasmA); err != nil {
		t.Fatalf("Load(A): %v", err)
	}
	activeSubdir := activeCacheSubdir(t, dir)

	// Trigger a compile that will fail inside wazero (invalid wasm bytes)
	// while PruneCache is called with an empty active set.
	entered := make(chan struct{})
	release := make(chan struct{})
	restore := plugin.HookCompiles(func() {
		close(entered)
		<-release
	}, nil)

	errCh := make(chan error, 1)
	go func() {
		_, err := rt.Load(ctx, []byte("not-a-valid-wasm-module"))
		errCh <- err
	}()

	<-entered
	if err := rt.PruneCache(map[string]struct{}{}); err != nil {
		close(release)
		restore()
		t.Fatalf("PruneCache(empty): %v", err)
	}
	close(release)
	restore()
	if err := <-errCh; err == nil {
		t.Fatal("Load(invalid wasm) unexpectedly succeeded")
	}

	files, _, _, indexExists := cacheSnapshot(t, dir, activeSubdir)
	if files != 0 {
		t.Fatalf("cache_files after empty deferred prune = %d, want 0", files)
	}
	if indexExists {
		t.Fatal("index.json still exists after empty deferred prune")
	}
}

func TestDeferredPruneCacheConcurrentClose(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:  dir,
		Transport: fictionSite(t, nil),
	})
	if err != nil {
		t.Fatal(err)
	}

	wasmA := plugintest.ManifestStub(`{"abi":1,"id":"close-a","version":"1.0.0","sources":[{"key":"close-a","name":"A","lang":"zh"}]}`)
	wasmB := plugintest.ManifestStub(`{"abi":1,"id":"close-b","version":"1.0.0","sources":[{"key":"close-b","name":"B","lang":"zh"}]}`)
	shaA := wasmSHA256Hex(wasmA)

	if _, err := rt.Load(ctx, wasmA); err != nil {
		t.Fatalf("Load(A): %v", err)
	}

	wrote := make(chan struct{})
	release := make(chan struct{})
	restore := plugin.HookCompiles(nil, func() {
		close(wrote)
		<-release
	})

	loadErr := make(chan error, 1)
	go func() {
		_, err := rt.Load(ctx, wasmB)
		loadErr <- err
	}()

	<-wrote
	if err := rt.PruneCache(map[string]struct{}{shaA: {}}); err != nil {
		close(release)
		restore()
		t.Fatalf("PruneCache during compile: %v", err)
	}

	closeErr := make(chan error, 1)
	go func() {
		closeErr <- rt.Close(ctx)
	}()

	close(release)
	restore()

	if err := <-closeErr; err != nil {
		t.Fatalf("Runtime.Close: %v", err)
	}
	// Load(B) may either succeed before Close noticed it or return ErrClosed;
	// either outcome is valid as long as there is no panic, deadlock, or race.
	if err := <-loadErr; err != nil && !errors.Is(err, plugin.ErrClosed) {
		t.Fatalf("Load(B) during concurrent Close = %v, want nil or ErrClosed", err)
	}
}

func TestEmptySourceRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	p := load(t, newRuntime(t, plugin.Config{Transport: fictionSite(t, nil)}), nil)
	form := map[string]string{"user": "alice", "password": "fictional"}

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"background", ctx},
		{"canceled before acquire", canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p.Popular(tc.ctx, "", nil, 1); !errors.Is(err, plugin.ErrUnknownSource) {
				t.Fatalf("Popular(empty source) = %v, want ErrUnknownSource", err)
			}
			if got, err := p.Login(tc.ctx, "", nil, form); !errors.Is(err, plugin.ErrUnknownSource) || got != nil {
				t.Fatalf("Login(empty source) = %v, %v; want nil, ErrUnknownSource", got, err)
			}
		})
	}
}
