package plugin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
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

// cacheDir is shared by the package's runtimes so the test plugin compiles
// once.
var cacheDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "shiki-plugin-test")
	if err != nil {
		panic(err)
	}
	cacheDir = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func newRuntime(t *testing.T, cfg plugin.Config) *plugin.Runtime {
	t.Helper()
	cfg.CacheDir = cacheDir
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
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), CallTimeout: 300 * time.Millisecond})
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
	for range 20 {
		if _, err := rt.Load(gone, plugintest.Fiction(t, map[string]string{"version": "1.9.0"})); !errors.Is(err, context.Canceled) {
			restore()
			t.Fatalf("load after giving up = %v", err)
		}
	}
	restore()
	plugin.SetCompileTimeout(rt, 30*time.Second)
	other, err := rt.Load(context.Background(), plugintest.Fiction(t, nil))
	if err != nil {
		t.Fatalf("load after cancelled loads: %v", err)
	}

	plugin.SetCompileTimeout(rt, 100*time.Millisecond)
	restore, started := plugin.HoldCompiles(release, done)
	defer restore()

	// Two compiles overrun and hold both compile slots; a third never
	// starts.
	for _, v := range []string{"2.0.0", "2.0.1", "2.0.2"} {
		start := time.Now()
		if _, err := rt.Load(context.Background(), plugintest.Fiction(t, map[string]string{"version": v})); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("load %s = %v, want the compile deadline", v, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("load %s gave up after %v", v, d)
		}
	}
	// A caller that gives up while waiting for a slot leaves nothing queued:
	// its compile never runs once the slots free up.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, err = rt.Load(ctx, plugintest.Fiction(t, map[string]string{"version": "2.0.3"}))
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
// against a loopback server: the request must never arrive.
func TestDialGuard(t *testing.T) {
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Store(true) }))
	defer srv.Close()
	rt := newRuntime(t, plugin.Config{})
	p := load(t, rt, nil)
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

func TestLoadRejects(t *testing.T) {
	rt := newRuntime(t, plugin.Config{})
	ctx := context.Background()
	if _, err := rt.Load(ctx, []byte("not wasm")); err == nil {
		t.Fatal("garbage loaded")
	}
	for _, vars := range []map[string]string{{"version": "1.0"}, {"pluginID": "BadID"}, {"sourceKey": "mihon:1"}} {
		if _, err := rt.Load(ctx, plugintest.Fiction(t, vars)); err == nil || !strings.Contains(err.Error(), "manifest") {
			t.Errorf("%v: %v", vars, err)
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

// TestLoadRejectsMalformedABI feeds modules that export every required
// name but not in a shape the host can drive; Load must refuse them
// instead of panicking on the results.
func TestLoadRejectsMalformedABI(t *testing.T) {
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
	var buf syncBuffer
	rt := newRuntime(t, plugin.Config{Transport: fictionSite(t, nil), Log: slog.New(slog.NewJSONHandler(&buf, nil))})
	p := load(t, rt, nil)
	if _, err := p.Search(context.Background(), "fiction", map[string]string{"token": "tok-secret"},
		plugin.SearchQuery{Query: "log:GET /list?auth=tok-secret"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "GET /list?auth=***") || strings.Contains(buf.String(), "tok-secret") {
		t.Fatalf("log = %s", buf.String())
	}
}

// TestCloseStopsCompiles: closing the runtime while a module compiles
// stops the compile and waits for it, so that wazero no longer writes to
// the compilation cache once Close returns and its owner lets go of the
// directory.
func TestCloseStopsCompiles(t *testing.T) {
	wasm := plugintest.Fiction(t, map[string]string{"version": "3.0.0"})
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
