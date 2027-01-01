package sources_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/auth"
	"github.com/MERURUXD/shiki/internal/backup"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

func TestMain(m *testing.M) {
	auth.Iterations = 1000
	os.Exit(m.Run())
}

// fictionSite fakes the site the test plugin reads. Chapter lists use
// names only, like the real first sources, so numbers come from names.
func fictionSite(t *testing.T) http.RoundTripper {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /list", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"items":[{"id":"1","title":"甲","cover":"https://img.fiction.test/1.jpg"},{"id":"2","title":"乙 (%s)"}],"more":true}`, r.Header.Get("Mirror"))
	})
	mux.HandleFunc("GET /search", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"items":[{"id":"3","title":"%s"}]}`, r.URL.Query().Get("q"))
	})
	mux.HandleFunc("GET /manga/{id}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":%q,"title":"甲","author":"某人","desc":"简介","status":1}`, r.PathValue("id"))
	})
	mux.HandleFunc("GET /manga/{id}/chapters", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"chapters":[{"id":"c3","name":"第3话"},{"id":"c2","name":"第2话"},{"id":"c1","name":"第1话"}]}`)
	})
	mux.HandleFunc("GET /chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"images":["https://img.fiction.test/p1.jpg","https://img.fiction.test/p2.jpg"]}`)
	})
	return plugintest.Site(t, mux)
}

// repo serves a signed plugin repository whose contents tests swap.
type repo struct {
	t    *testing.T
	srv  *httptest.Server
	key  ed25519.PrivateKey
	pub  string
	mu   sync.Mutex
	file map[string][]byte
	// redirect maps a path to where it is answered from instead.
	redirect map[string]string
	// seq is the sequence publish signs into the index.
	seq int64
}

func newRepo(t *testing.T) *repo { return newRepoOn(t, httptest.NewServer) }

func newRepoOn(t *testing.T, serve func(http.Handler) *httptest.Server) *repo {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &repo{t: t, key: priv, pub: sources.FormatPublicKey(pub), file: map[string][]byte{}}
	r.srv = serve(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		b, ok := r.file[req.URL.Path]
		to := r.redirect[req.URL.Path]
		r.mu.Unlock()
		if to != "" {
			http.Redirect(w, req, to, http.StatusFound)
			return
		}
		if !ok {
			http.NotFound(w, req)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *repo) url() string { return r.srv.URL + "/repo/index.json" }

// publish replaces the index with the given plugin builds.
func (r *repo) publish(rt *plugin.Runtime, builds ...[]byte) {
	r.t.Helper()
	ix := sources.Index{Name: "测试仓库", Sequence: r.seq}
	files := map[string][]byte{}
	for _, wasm := range builds {
		p, err := rt.Load(context.Background(), wasm)
		if err != nil {
			r.t.Fatal(err)
		}
		m := p.Manifest()
		p.Close()
		name := m.ID + "-" + m.Version + ".wasm"
		files["/repo/"+name] = wasm
		ix.Plugins = append(ix.Plugins, sources.IndexEntryFor(m, sha(wasm), int64(len(wasm)), name))
	}
	data, sig, err := sources.SignIndex(r.key, ix)
	if err != nil {
		r.t.Fatal(err)
	}
	files["/repo/index.json"], files["/repo/index.json.sig"] = data, sig
	r.mu.Lock()
	r.file = files
	r.mu.Unlock()
}

type env struct {
	ctx   context.Context
	db    *store.DB
	rt    *plugin.Runtime
	m     *sources.Manager
	dir   string
	alice model.UserID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
	rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true, Transport: fictionSite(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })
	e := &env{ctx: ctx, db: db, rt: rt, dir: filepath.Join(dir, "plugins")}
	e.m = e.manager(t)
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	e.alice = u.ID
	return e
}

func (e *env) manager(t *testing.T) *sources.Manager {
	// Trusts the certificate every httptest TLS server presents.
	tls := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tls.Close)
	m, err := sources.New(sources.Config{DB: e.db, Runtime: e.rt, Dir: e.dir, HTTP: tls.Client()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func (e *env) sourceID(t testing.TB, key string) model.SourceID {
	t.Helper()
	all, err := e.db.Sources(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if s.Key == key {
			return s.ID
		}
	}
	t.Fatalf("no source %s", key)
	return 0
}

func TestFailedInstallKeepsRegisteredPluginModule(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	wasm := plugintest.Fiction(t, nil)
	sum := sha(wasm)
	name := plugin.ModuleFilename("fiction", sum)
	file := filepath.Join(e.dir, name)
	if err := os.WriteFile(file, wasm, 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := e.db.AddRepo(e.ctx, "https://repo.fiction.test/index.json", "fictional", make([]byte, ed25519.PublicKeySize), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A module can report different manifest versions without changing its
	// bytes. Model a previous registration of the same module at 0.9.0.
	rec := store.PluginRecord{ID: "fiction", RepoID: repo.ID, Version: "0.9.0", SHA256: sum, Manifest: []byte("{}")}
	if _, err := e.db.InstallPlugin(e.ctx, rec, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.InstallFile(e.ctx, wasm); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("install from a different repository = %v, want conflict", err)
	}
	if got, err := os.ReadFile(file); err != nil || sha(got) != sum {
		t.Fatalf("failed install lost the still registered module: %v", err)
	}
}

func TestPinnedPluginFilesSurviveUninstall(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	wasm := plugintest.Fiction(t, nil)
	id := "fiction"
	if _, err := e.m.InstallFile(e.ctx, wasm); err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(e.dir, plugin.ModuleFilename(id, sha(wasm)))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release := sync.OnceFunc(e.m.PinPluginFiles())
	done := make(chan struct{})
	var uninstallErr error
	go func() {
		defer close(done)
		uninstallErr = e.m.Uninstall(ctx, id)
	}()
	defer func() {
		release()
		<-done
	}()

	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		_, err := e.db.Plugin(ctx, id)
		if errors.Is(err, model.ErrNotFound) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("uninstall did not remove the database registration while files were pinned")
		}
	}
	if _, err := os.Stat(module); err != nil {
		t.Fatalf("module disappeared before the backup could copy it: %v", err)
	}
	release()
	<-done
	if uninstallErr != nil {
		t.Fatal(uninstallErr)
	}
	if _, err := os.Stat(module); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("module was not removed after releasing the pin: %v", err)
	}
}

func TestLegacySignedRatings(t *testing.T) {
	t.Parallel()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const manifest = `{"id":"fiction","version":"1.0.0","sources":[{"key":"fiction","nsfw":true}]}`
	legacyData := []byte(`{"format":1,"plugins":[{"id":"fiction","version":"1.0.0","url":"fiction-1.0.0.wasm","sources":[{"key":"fiction","nsfw":true}]}]}`)
	validSum := sha([]byte("legacy-fiction-wasm"))
	data := []byte(fmt.Sprintf(`{"format":1,"plugins":[{"id":"fiction","version":"1.0.0","sha256":%q,"url":"fiction-1.0.0.wasm","sources":[{"key":"fiction","nsfw":true}]}]}`, validSum))
	sig := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, data)))
	ix, err := sources.VerifyIndex(pub, data, sig)
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range []sources.Index{ix, sources.StoredIndex(store.Repo{Index: legacyData})} {
		if got := index.Plugins[0].Sources[0]; got.ContentRating != model.RatingMixed || !got.NSFW {
			t.Fatalf("legacy index: %+v", got)
		}
	}
	if _, err := sources.VerifyIndex(pub, append(data, ' '), sig); err == nil {
		t.Fatal("modified index verified")
	}
	man, err := sources.Manifest(store.PluginRecord{Manifest: []byte(manifest)})
	if err != nil {
		t.Fatal(err)
	}
	if got := man.Sources[0]; got.ContentRating != model.RatingMixed || !got.NSFW {
		t.Fatalf("legacy manifest: %+v", got)
	}
}

func TestRepoInstallUpdateUninstall(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := newRepo(t)
	v1 := plugintest.Fiction(t, nil)
	v2 := plugintest.Fiction(t, map[string]string{"version": "1.1.0", "contentRating": "adult"})
	r.publish(e.rt, v1)

	if _, _, err := e.m.AddRepo(e.ctx, r.url(), "ed25519:AAAA"); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad key: %v", err)
	}
	other, _, _ := ed25519.GenerateKey(nil)
	if _, _, err := e.m.AddRepo(e.ctx, r.url(), sources.FormatPublicKey(other)); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("wrong key: %v", err)
	}
	repo, ix, err := e.m.AddRepo(e.ctx, r.url(), r.pub)
	if err != nil || ix.Name != "测试仓库" || len(ix.Plugins) != 1 {
		t.Fatalf("add repo = %+v, %v", ix, err)
	}
	inst, err := e.m.InstallFromRepo(e.ctx, repo.ID, "fiction")
	if err != nil || inst.Manifest.Version != "1.0.0" {
		t.Fatalf("install = %+v, %v", inst, err)
	}
	src := e.sourceID(t, "fiction")

	manga, more, err := e.m.Browse(e.ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(manga) != 2 || !more || manga[0].URL != "/m/1" || manga[1].Title != "乙 (a)" {
		t.Fatalf("browse = %+v, %v", manga, err)
	}
	res, err := e.m.Refresh(e.ctx, manga[0].ID)
	if err != nil || res.Added != 3 {
		t.Fatalf("refresh = %+v, %v", res, err)
	}
	m, _ := e.db.Manga(e.ctx, manga[0].ID)
	chs, _ := e.db.Chapters(e.ctx, manga[0].ID)
	if !m.Initialized || m.Author != "某人" || len(chs) != 3 || chs[0].URL != "/c/c3" || chs[0].Number != 3 || chs[2].Number != 1 {
		t.Fatalf("after refresh: %+v %+v", m, chs)
	}
	if n, err := e.m.PageCount(e.ctx, chs[0].ID); err != nil || n != 2 {
		t.Fatalf("pages = %d, %v", n, err)
	}
	if _, _, err := e.m.Browse(e.ctx, src, sources.BrowseRequest{Listing: sources.Latest, Page: 1}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("latest on a source without it: %v", err)
	}
	if _, _, err := e.m.Browse(e.ctx, src, sources.BrowseRequest{Listing: sources.Search, Page: 1, Filters: map[string]string{"sort": "bogus"}}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad filter: %v", err)
	}
	found, _, err := e.m.Browse(e.ctx, src, sources.BrowseRequest{Listing: sources.Search, Page: 1, Query: "勇者", Filters: map[string]string{"sort": "new"}})
	if err != nil || len(found) != 1 || found[0].Title != "勇者" {
		t.Fatalf("search = %+v, %v", found, err)
	}

	// Update, then a replayed old index cannot roll it back.
	r.publish(e.rt, v2)
	_, updated, err := e.m.RefreshRepo(e.ctx, repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := updated.Plugins[0].Sources[0]; got.ContentRating != model.RatingAdult || !got.NSFW {
		t.Fatalf("updated index: %+v", got)
	}
	if inst, err := e.m.UpdatePlugin(e.ctx, "fiction"); err != nil || inst.Manifest.Version != "1.1.0" {
		t.Fatalf("update = %+v, %v", inst, err)
	}
	if got, err := e.db.Source(e.ctx, src); err != nil || got.ContentRating != model.RatingAdult || !got.NSFW {
		t.Fatalf("updated source = %+v, %v", got, err)
	}
	r.publish(e.rt, v1)
	if _, err := e.m.UpdatePlugin(e.ctx, "fiction"); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("downgrade: %v", err)
	}
	if mods, _ := filepath.Glob(filepath.Join(e.dir, "*.wasm")); len(mods) != 1 {
		t.Fatalf("modules on disk: %v", mods)
	}

	// A file install cannot replace a repository plugin.
	v3 := plugintest.Fiction(t, map[string]string{"version": "2.0.0"})
	if _, err := e.m.InstallFile(e.ctx, v3); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("file over repo plugin: %v", err)
	}

	if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.m.Browse(e.ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1}); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("browse after uninstall: %v", err)
	}
	if chs2, _ := e.db.Chapters(e.ctx, manga[0].ID); len(chs2) != 3 {
		t.Fatal("chapters lost on uninstall")
	}
	if _, err := e.m.InstallFile(e.ctx, v3); err != nil {
		t.Fatal(err)
	}
	if got := e.sourceID(t, "fiction"); got != src {
		t.Fatalf("reinstalled source id %d, want %d", got, src)
	}
	if _, err := e.m.Refresh(e.ctx, manga[0].ID); err != nil {
		t.Fatalf("refresh after reinstall: %v", err)
	}
}

func TestModuleTamperingIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	mods, _ := filepath.Glob(filepath.Join(e.dir, "*.wasm"))
	if len(mods) != 1 {
		t.Fatalf("modules: %v", mods)
	}
	other := plugintest.Fiction(t, map[string]string{"version": "9.9.9"})
	if err := os.WriteFile(mods[0], other, 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := e.manager(t) // a restart: nothing loaded yet
	_, _, err := fresh.Browse(e.ctx, e.sourceID(t, "fiction"), sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("tampered module: %v", err)
	}
}

// TestMissingModuleKeepsPathOut: the API passes unavailable errors to
// clients, so a module file that cannot be read must not name its path.
func TestMissingModuleKeepsPathOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	mods, _ := filepath.Glob(filepath.Join(e.dir, "*.wasm"))
	if len(mods) != 1 {
		t.Fatalf("modules: %v", mods)
	}
	if err := os.Remove(mods[0]); err != nil {
		t.Fatal(err)
	}
	fresh := e.manager(t) // a restart: nothing loaded yet
	_, _, err := fresh.Browse(e.ctx, e.sourceID(t, "fiction"), sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if !errors.Is(err, model.ErrUnavailable) || strings.Contains(err.Error(), e.dir) || strings.Contains(err.Error(), filepath.Base(mods[0])) {
		t.Fatalf("missing module: %v", err)
	}
}

func TestSettings(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	src := e.sourceID(t, "fiction")
	b, secret := "b", "tok-1"
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"mirror": ptr("c")}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("invalid select value: %v", err)
	}
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"nope": &b}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("unknown key: %v", err)
	}
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"mirror": &b, "token": &secret}); err != nil {
		t.Fatal(err)
	}
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"mirror": ptr("a"), "nope": nil}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("unknown reset key: %v", err)
	}
	got, err := e.m.Settings(e.ctx, src)
	if err != nil || len(got) != 3 || got[0].Value != "b" || !got[0].Set || got[1].Value != "" || !got[1].Set {
		t.Fatalf("settings = %+v, %v", got, err)
	}
	manga, _, err := e.m.Browse(e.ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || manga[1].Title != "乙 (b)" {
		t.Fatalf("browse with mirror b = %+v, %v", manga, err)
	}
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"mirror": nil}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.m.Settings(e.ctx, src); got[0].Value != "a" || got[0].Set || !got[1].Set {
		t.Fatalf("after reset = %+v", got)
	}
}

func TestSettingsPatchLeavesUnmentionedRowsUntouched(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	src := e.sourceID(t, "fiction")
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"mirror": ptr("b"), "token": ptr("synthetic")}); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(filepath.Dir(e.dir), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	// Fail on a whole-source rewrite without depending on goroutine scheduling.
	if _, err := raw.Exec(`CREATE TRIGGER protect_mirror BEFORE DELETE ON source_setting
		WHEN OLD.key = 'mirror' BEGIN SELECT RAISE(ABORT, 'patch deleted an unrelated setting'); END`); err != nil {
		t.Fatal(err)
	}
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"langs": ptr(`["en"]`), "token": nil}); err != nil {
		t.Fatalf("patch langs and reset token: %v", err)
	}
	got, err := e.m.Settings(e.ctx, src)
	if err != nil || len(got) != 3 || got[0].Value != "b" || !got[0].Set || got[1].Set || got[2].Value != `["en"]` || !got[2].Set {
		t.Fatalf("settings after patch = %+v, %v", got, err)
	}
}

func TestRefreshPreservesOmittedMangaDetails(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, false)
	if err := e.db.UpdateMangaDetails(e.ctx, e.manga, model.MangaInfo{Artist: "artist"}); err != nil {
		t.Fatal(err)
	}
	refresh := func(detail string) model.Manga {
		t.Helper()
		e.site.detail.Store(&detail)
		if _, err := e.m.Refresh(e.ctx, e.manga); err != nil {
			t.Fatal(err)
		}
		m, err := e.db.Manga(e.ctx, e.manga)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	refresh(`{"id":"1","title":"甲","author":"author","desc":"description","genres":["test"],"status":1}`)
	m := refresh(`{"id":"1","title":"updated"}`)
	if m.Title != "updated" || m.Author != "author" || m.Artist != "artist" || m.Description != "description" ||
		m.Status != model.StatusOngoing || !slices.Equal(m.Genres, []string{"test"}) {
		t.Fatalf("refresh with omitted details = %+v", m)
	}
	m = refresh(`{"id":"1","title":"updated","genres":[]}`)
	if len(m.Genres) != 0 || m.Author != "author" {
		t.Fatalf("refresh with an explicit empty genre list = %+v", m)
	}
}

func TestSettingsPatchAfterSourceRename(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, map[string]string{"mihonIDs": "42"})); err != nil {
		t.Fatal(err)
	}
	old := e.sourceID(t, "fiction")
	if err := e.m.SetSettings(e.ctx, old, map[string]*string{"mirror": ptr("b")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, map[string]string{
		"mihonIDs": "42", "version": "1.1.0", "sourceKey": "renamed",
	})); err != nil {
		t.Fatal(err)
	}
	if err := e.m.SetSettings(e.ctx, old, map[string]*string{"mirror": nil}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("patch old source: %v", err)
	}
	src := e.sourceID(t, "renamed")
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"langs": ptr(`["en"]`)}); err != nil {
		t.Fatal(err)
	}
	got, err := e.m.Settings(e.ctx, src)
	if err != nil || len(got) != 3 || got[0].Value != "b" || !got[0].Set || got[2].Value != `["en"]` || !got[2].Set {
		t.Fatalf("settings after rename and patch = %+v, %v", got, err)
	}
	if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"mirror": ptr("b")}); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("patch unowned source: %v", err)
	}
}

func TestInstallUpgradePrunesOrphanedSettings(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, map[string]string{"mihonIDs": "42", "version": "1.0.0"})); err != nil {
		t.Fatal(err)
	}
	src := e.sourceID(t, "fiction")
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{
		"mirror": ptr("b"),
		"token":  ptr("synthetic-secret-v1"),
		"langs":  ptr(`["en"]`),
	}); err != nil {
		t.Fatal(err)
	}

	// v2 removes mirror and secret token, keeping only langs.
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, map[string]string{
		"mihonIDs": "42", "version": "1.1.0", "prefs": "langs",
	})); err != nil {
		t.Fatal(err)
	}
	stored, err := e.db.SourceSettings(e.ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored["langs"] != `["en"]` {
		t.Fatalf("stored settings after v1->v2 = %v, want only langs", stored)
	}

	// v3 re-declares mirror and token; old values must not resurrect.
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, map[string]string{
		"mihonIDs": "42", "version": "1.2.0",
	})); err != nil {
		t.Fatal(err)
	}
	got, err := e.m.Settings(e.ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Set || got[0].Value != "a" || got[1].Set || !got[2].Set || got[2].Value != `["en"]` {
		t.Fatalf("settings after v2->v3 = %+v, want mirror/token unset and langs kept", got)
	}

	// Rename source while dropping all preferences: migrated settings must be cleared.
	if err := e.m.SetSettings(e.ctx, src, map[string]*string{"token": ptr("synthetic-secret-v3")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, map[string]string{
		"mihonIDs": "42", "version": "1.3.0", "sourceKey": "renamed", "prefs": "none",
	})); err != nil {
		t.Fatal(err)
	}
	renamed := e.sourceID(t, "renamed")
	stored, err = e.db.SourceSettings(e.ctx, renamed)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 0 {
		t.Fatalf("stored settings after rename with no preferences = %v, want empty", stored)
	}
}

func TestInstallUpgradePrunesDowngradedSecretSettings(t *testing.T) {
	t.Parallel()

	t.Run("downgrade secret to non-secret types", func(t *testing.T) {
		e := newEnv(t)
		v1 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-downgrade",
			"version": "1.0.0",
			"sources": [{
				"key": "sec-src",
				"name": "Secret Site",
				"lang": "zh",
				"preferences": [
					{"key": "sec_text", "type": "secret", "name": "Secret Text"},
					{"key": "sec_select", "type": "secret", "name": "Secret Select"},
					{"key": "sec_toggle", "type": "secret", "name": "Secret Toggle"},
					{"key": "sec_multi", "type": "secret", "name": "Secret Multi"},
					{"key": "keep_secret", "type": "secret", "name": "Keep Secret"},
					{"key": "plain_keep", "type": "text", "name": "Plain Keep"},
					{"key": "upgrade_to_secret", "type": "text", "name": "Upgrade Secret"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := e.sourceID(t, "sec-src")
		if err := e.m.SetSettings(e.ctx, src, map[string]*string{
			"sec_text":          ptr("synthetic-secret-text"),
			"sec_select":        ptr("a"),
			"sec_toggle":        ptr("true"),
			"sec_multi":         ptr(`["x"]`),
			"keep_secret":       ptr("synthetic-keep-secret"),
			"plain_keep":        ptr("plain-v1"),
			"upgrade_to_secret": ptr("upgraded-v1"),
		}); err != nil {
			t.Fatal(err)
		}

		v2 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-downgrade",
			"version": "1.1.0",
			"sources": [{
				"key": "sec-src",
				"name": "Secret Site",
				"lang": "zh",
				"preferences": [
					{"key": "sec_text", "type": "text", "name": "Secret Text"},
					{"key": "sec_select", "type": "select", "name": "Secret Select", "default": "b", "options": [{"value": "a", "name": "A"}, {"value": "b", "name": "B"}]},
					{"key": "sec_toggle", "type": "toggle", "name": "Secret Toggle", "default": "false"},
					{"key": "sec_multi", "type": "multi", "name": "Secret Multi", "default": "[\"y\"]", "options": [{"value": "x", "name": "X"}, {"value": "y", "name": "Y"}]},
					{"key": "keep_secret", "type": "secret", "name": "Keep Secret"},
					{"key": "plain_keep", "type": "text", "name": "Plain Keep"},
					{"key": "upgrade_to_secret", "type": "secret", "name": "Upgrade Secret"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v2); err != nil {
			t.Fatal(err)
		}

		stored, err := e.db.SourceSettings(e.ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		wantStored := map[string]string{
			"keep_secret":       "synthetic-keep-secret",
			"plain_keep":        "plain-v1",
			"upgrade_to_secret": "upgraded-v1",
		}
		if len(stored) != len(wantStored) {
			t.Fatalf("stored settings after downgrade = %v, want %v", stored, wantStored)
		}
		for k, want := range wantStored {
			if stored[k] != want {
				t.Fatalf("stored[%q] = %q, want %q", k, stored[k], want)
			}
		}

		got, err := e.m.Settings(e.ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		byKey := map[string]sources.Setting{}
		for _, s := range got {
			if s.Key != "" {
				byKey[s.Key] = s
			}
		}
		for _, tc := range []struct {
			key   string
			value string
			set   bool
		}{
			{"sec_text", "", false},
			{"sec_select", "b", false},
			{"sec_toggle", "false", false},
			{"sec_multi", `["y"]`, false},
			{"keep_secret", "", true},
			{"plain_keep", "plain-v1", true},
			{"upgrade_to_secret", "", true},
		} {
			s, ok := byKey[tc.key]
			if !ok {
				t.Fatalf("missing setting %q in %+v", tc.key, got)
			}
			if s.Set != tc.set || s.Value != tc.value {
				t.Fatalf("setting %q = {Value:%q Set:%v}, want {Value:%q Set:%v}", tc.key, s.Value, s.Set, tc.value, tc.set)
			}
		}
	})

	t.Run("downgrade secret nested in stored old FieldGroup", func(t *testing.T) {
		e := newEnv(t)
		v1 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-group",
			"version": "1.0.0",
			"sources": [{
				"key": "grp-src",
				"name": "Group Site",
				"lang": "zh",
				"preferences": [
					{"key": "grp_sec", "type": "secret", "name": "Group Secret"},
					{"key": "plain_keep", "type": "text", "name": "Plain Keep"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := e.sourceID(t, "grp-src")
		if err := e.m.SetSettings(e.ctx, src, map[string]*string{
			"grp_sec":    ptr("synthetic-group-secret"),
			"plain_keep": ptr("keep-me"),
		}); err != nil {
			t.Fatal(err)
		}
		// Simulate an existing stored manifest where grp_sec was nested inside a FieldGroup.
		raw, err := sql.Open("sqlite", filepath.Join(filepath.Dir(e.dir), "shiki.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { raw.Close() })
		groupedOld := `{"abi":1,"id":"sec-group","version":"1.0.0","sources":[{"key":"grp-src","name":"Group Site","lang":"zh","preferences":[{"type":"group","name":"Auth","fields":[{"key":"grp_sec","type":"secret","name":"Group Secret"}]},{"key":"plain_keep","type":"text","name":"Plain Keep"}]}]}`
		if _, err := raw.Exec(`UPDATE plugin SET manifest = ? WHERE id = 'sec-group'`, groupedOld); err != nil {
			t.Fatal(err)
		}

		v2 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-group",
			"version": "1.1.0",
			"sources": [{
				"key": "grp-src",
				"name": "Group Site",
				"lang": "zh",
				"preferences": [
					{"key": "grp_sec", "type": "text", "name": "Group Secret"},
					{"key": "plain_keep", "type": "text", "name": "Plain Keep"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v2); err != nil {
			t.Fatal(err)
		}
		stored, err := e.db.SourceSettings(e.ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) != 1 || stored["plain_keep"] != "keep-me" {
			t.Fatalf("stored after group-secret downgrade = %v, want only plain_keep=keep-me", stored)
		}
		got, err := e.m.Settings(e.ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range got {
			if s.Key == "grp_sec" && (s.Set || s.Value != "") {
				t.Fatalf("downgraded group secret leaked in Settings: %+v", s)
			}
		}
	})

	t.Run("source rename via mihon ids prunes downgraded secrets", func(t *testing.T) {
		e := newEnv(t)
		v1 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-rename",
			"version": "1.0.0",
			"sources": [{
				"key": "old-src",
				"name": "Old",
				"lang": "zh",
				"mihonIds": [91001],
				"preferences": [
					{"key": "token", "type": "secret", "name": "Token"},
					{"key": "mirror", "type": "text", "name": "Mirror"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v1); err != nil {
			t.Fatal(err)
		}
		oldID := e.sourceID(t, "old-src")
		if err := e.m.SetSettings(e.ctx, oldID, map[string]*string{
			"token":  ptr("synthetic-rename-secret"),
			"mirror": ptr("m1"),
		}); err != nil {
			t.Fatal(err)
		}

		v2 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-rename",
			"version": "1.1.0",
			"sources": [{
				"key": "new-src",
				"name": "New",
				"lang": "zh",
				"mihonIds": [91001],
				"preferences": [
					{"key": "token", "type": "text", "name": "Token"},
					{"key": "mirror", "type": "text", "name": "Mirror"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v2); err != nil {
			t.Fatal(err)
		}
		newID := e.sourceID(t, "new-src")
		stored, err := e.db.SourceSettings(e.ctx, newID)
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) != 1 || stored["mirror"] != "m1" {
			t.Fatalf("stored after rename+downgrade = %v, want only mirror=m1", stored)
		}

		// A rename can downgrade every preference at once.
		v3 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-rename-all",
			"version": "1.0.0",
			"sources": [{
				"key": "only-sec",
				"name": "OnlySec",
				"lang": "zh",
				"mihonIds": [91002],
				"preferences": [
					{"key": "token", "type": "secret", "name": "Token"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v3); err != nil {
			t.Fatal(err)
		}
		onlyID := e.sourceID(t, "only-sec")
		if err := e.m.SetSettings(e.ctx, onlyID, map[string]*string{"token": ptr("synthetic-only-secret")}); err != nil {
			t.Fatal(err)
		}
		v4 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-rename-all",
			"version": "1.1.0",
			"sources": [{
				"key": "only-sec-renamed",
				"name": "OnlySecRenamed",
				"lang": "zh",
				"mihonIds": [91002],
				"preferences": [
					{"key": "token", "type": "text", "name": "Token"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v4); err != nil {
			t.Fatal(err)
		}
		renamedID := e.sourceID(t, "only-sec-renamed")
		stored, err = e.db.SourceSettings(e.ctx, renamedID)
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) != 0 {
			t.Fatalf("stored after all-downgraded rename = %v, want empty", stored)
		}
	})

	t.Run("split mihon ids only prunes actual remap destination", func(t *testing.T) {
		e := newEnv(t)
		v1 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-split",
			"version": "1.0.0",
			"sources": [
				{
					"key": "src-a",
					"name": "Source A",
					"lang": "zh",
					"mihonIds": [92001, 92002],
					"preferences": [
						{"key": "mirror", "type": "secret", "name": "Mirror Secret"},
						{"key": "keep_a", "type": "text", "name": "Keep A"}
					]
				},
				{
					"key": "src-b",
					"name": "Source B",
					"lang": "zh",
					"mihonIds": [92003],
					"preferences": [
						{"key": "mirror", "type": "text", "name": "Mirror URL"}
					]
				}
			]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v1); err != nil {
			t.Fatal(err)
		}
		aID := e.sourceID(t, "src-a")
		bID := e.sourceID(t, "src-b")
		if err := e.m.SetSettings(e.ctx, aID, map[string]*string{
			"mirror": ptr("synthetic-a-secret"),
			"keep_a": ptr("from-a"),
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.m.SetSettings(e.ctx, bID, map[string]*string{
			"mirror": ptr("https://b.example"),
		}); err != nil {
			t.Fatal(err)
		}

		// Upgrade drops src-a and splits its Mihon IDs: src-c takes 92001
		// (smallest ID -> receives remapSource from src-a), while retained
		// src-b takes 92002 (only repoints source_alias, receives no settings).
		v2 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-split",
			"version": "1.1.0",
			"sources": [
				{
					"key": "src-b",
					"name": "Source B",
					"lang": "zh",
					"mihonIds": [92002, 92003],
					"preferences": [
						{"key": "mirror", "type": "text", "name": "Mirror URL"}
					]
				},
				{
					"key": "src-c",
					"name": "Source C",
					"lang": "zh",
					"mihonIds": [92001],
					"preferences": [
						{"key": "mirror", "type": "text", "name": "Mirror URL"},
						{"key": "keep_a", "type": "text", "name": "Keep A"}
					]
				}
			]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v2); err != nil {
			t.Fatal(err)
		}

		cID := e.sourceID(t, "src-c")
		cStored, err := e.db.SourceSettings(e.ctx, cID)
		if err != nil {
			t.Fatal(err)
		}
		if len(cStored) != 1 || cStored["keep_a"] != "from-a" {
			t.Fatalf("src-c stored settings = %v, want only keep_a=from-a (downgraded mirror pruned)", cStored)
		}
		cSettings, err := e.m.Settings(e.ctx, cID)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range cSettings {
			if s.Key == "mirror" && (s.Set || s.Value != "") {
				t.Fatalf("src-c leaked downgraded secret mirror: %+v", s)
			}
		}

		bStored, err := e.db.SourceSettings(e.ctx, bID)
		if err != nil {
			t.Fatal(err)
		}
		if bStored["mirror"] != "https://b.example" {
			t.Fatalf("src-b stored settings = %v, want mirror=https://b.example preserved", bStored)
		}
		bSettings, err := e.m.Settings(e.ctx, bID)
		if err != nil {
			t.Fatal(err)
		}
		foundB := false
		for _, s := range bSettings {
			if s.Key == "mirror" {
				foundB = true
				if !s.Set || s.Value != "https://b.example" {
					t.Fatalf("src-b mirror setting = {Value:%q Set:%v}, want {Value:\"https://b.example\" Set:true}", s.Value, s.Set)
				}
			}
		}
		if !foundB {
			t.Fatalf("src-b missing mirror setting in %+v", bSettings)
		}
	})

	t.Run("split mihon import alias only prunes actual remap destination", func(t *testing.T) {
		e := newEnv(t)
		v1 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-split-alias",
			"version": "1.0.0",
			"sources": [
				{
					"key": "src-a",
					"name": "Source A",
					"lang": "zh",
					"mihonIds": [92020],
					"mihonImportAliases": [{"id": 92010, "chapterUrlRule": "comic-uuid-path"}],
					"preferences": [
						{"key": "mirror", "type": "secret", "name": "Mirror Secret"}
					]
				},
				{
					"key": "src-b",
					"name": "Source B",
					"lang": "zh",
					"mihonIds": [92030],
					"preferences": [
						{"key": "mirror", "type": "text", "name": "Mirror URL"}
					]
				}
			]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v1); err != nil {
			t.Fatal(err)
		}
		aID := e.sourceID(t, "src-a")
		bID := e.sourceID(t, "src-b")
		if err := e.m.SetSettings(e.ctx, aID, map[string]*string{
			"mirror": ptr("synthetic-alias-secret"),
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.m.SetSettings(e.ctx, bID, map[string]*string{
			"mirror": ptr("https://b-alias.example"),
		}); err != nil {
			t.Fatal(err)
		}

		// src-c claims the smaller import alias 92010 (receives remapSource),
		// while retained src-b claims the larger canonical ID 92020.
		v2 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-split-alias",
			"version": "1.1.0",
			"sources": [
				{
					"key": "src-b",
					"name": "Source B",
					"lang": "zh",
					"mihonIds": [92020, 92030],
					"preferences": [
						{"key": "mirror", "type": "text", "name": "Mirror URL"}
					]
				},
				{
					"key": "src-c",
					"name": "Source C",
					"lang": "zh",
					"mihonIds": [92099],
					"mihonImportAliases": [{"id": 92010, "chapterUrlRule": "comic-uuid-path"}],
					"preferences": [
						{"key": "mirror", "type": "text", "name": "Mirror URL"}
					]
				}
			]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v2); err != nil {
			t.Fatal(err)
		}

		cID := e.sourceID(t, "src-c")
		cStored, err := e.db.SourceSettings(e.ctx, cID)
		if err != nil {
			t.Fatal(err)
		}
		if len(cStored) != 0 {
			t.Fatalf("src-c stored settings = %v, want empty (downgraded mirror pruned)", cStored)
		}
		bStored, err := e.db.SourceSettings(e.ctx, bID)
		if err != nil {
			t.Fatal(err)
		}
		if bStored["mirror"] != "https://b-alias.example" {
			t.Fatalf("src-b stored settings = %v, want mirror=https://b-alias.example preserved", bStored)
		}
	})

	t.Run("dropped secret remapped into retained source preserves target non-secret and drops migrated secret", func(t *testing.T) {
		// Case 1: retained src-b already has its own non-secret value for "token";
		// dropped src-a had secret "token" and remaps directly into src-b.
		// src-b's own non-secret value must be preserved while src-a's secret is discarded.
		e := newEnv(t)
		v1 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-remap-collision",
			"version": "1.0.0",
			"sources": [
				{
					"key": "src-a",
					"name": "Source A",
					"lang": "zh",
					"mihonIds": [92101],
					"preferences": [
						{"key": "token", "type": "secret", "name": "Secret Token"},
						{"key": "extra_a", "type": "text", "name": "Extra A"}
					]
				},
				{
					"key": "src-b",
					"name": "Source B",
					"lang": "zh",
					"mihonIds": [92102],
					"preferences": [
						{"key": "token", "type": "text", "name": "Public Token"},
						{"key": "extra_a", "type": "text", "name": "Extra A"}
					]
				}
			]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v1); err != nil {
			t.Fatal(err)
		}
		aID := e.sourceID(t, "src-a")
		bID := e.sourceID(t, "src-b")
		if err := e.m.SetSettings(e.ctx, aID, map[string]*string{
			"token":   ptr("synthetic-a-secret-token"),
			"extra_a": ptr("migrated-from-a"),
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.m.SetSettings(e.ctx, bID, map[string]*string{
			"token": ptr("b-public-value"),
		}); err != nil {
			t.Fatal(err)
		}

		v2 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-remap-collision",
			"version": "1.1.0",
			"sources": [
				{
					"key": "src-b",
					"name": "Source B",
					"lang": "zh",
					"mihonIds": [92101, 92102],
					"preferences": [
						{"key": "token", "type": "text", "name": "Public Token"},
						{"key": "extra_a", "type": "text", "name": "Extra A"}
					]
				}
			]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v2); err != nil {
			t.Fatal(err)
		}

		bStored, err := e.db.SourceSettings(e.ctx, bID)
		if err != nil {
			t.Fatal(err)
		}
		if bStored["token"] != "b-public-value" {
			t.Fatalf("src-b stored settings = %v, want token=b-public-value preserved", bStored)
		}
		if bStored["extra_a"] != "migrated-from-a" {
			t.Fatalf("src-b stored settings = %v, want extra_a=migrated-from-a migrated from src-a", bStored)
		}
		bSettings, err := e.m.Settings(e.ctx, bID)
		if err != nil {
			t.Fatal(err)
		}
		foundToken := false
		for _, s := range bSettings {
			if s.Key == "token" {
				foundToken = true
				if !s.Set || s.Value != "b-public-value" {
					t.Fatalf("src-b token setting = {Value:%q Set:%v}, want {Value:\"b-public-value\" Set:true}", s.Value, s.Set)
				}
			}
		}
		if !foundToken {
			t.Fatalf("src-b missing token setting in %+v", bSettings)
		}

		// Case 2: retained src-b has NO stored value for "token"; dropped src-a's
		// downgraded secret "token" must NOT be migrated into src-b.
		e2 := newEnv(t)
		if _, err := e2.m.InstallFile(e2.ctx, v1); err != nil {
			t.Fatal(err)
		}
		aID2 := e2.sourceID(t, "src-a")
		bID2 := e2.sourceID(t, "src-b")
		if err := e2.m.SetSettings(e2.ctx, aID2, map[string]*string{
			"token":   ptr("synthetic-a-secret-token"),
			"extra_a": ptr("migrated-from-a"),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := e2.m.InstallFile(e2.ctx, v2); err != nil {
			t.Fatal(err)
		}
		bStored2, err := e2.db.SourceSettings(e2.ctx, bID2)
		if err != nil {
			t.Fatal(err)
		}
		if _, leaked := bStored2["token"]; leaked {
			t.Fatalf("src-b leaked dropped src-a secret token: %v", bStored2)
		}
		if bStored2["extra_a"] != "migrated-from-a" {
			t.Fatalf("src-b stored settings = %v, want extra_a=migrated-from-a", bStored2)
		}
	})

	t.Run("corrupt old manifest fails safely on upgrade", func(t *testing.T) {
		e := newEnv(t)
		v1 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-corrupt",
			"version": "1.0.0",
			"sources": [{
				"key": "corrupt-src",
				"name": "Corrupt",
				"lang": "zh",
				"preferences": [
					{"key": "token", "type": "secret", "name": "Token"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := e.sourceID(t, "corrupt-src")
		if err := e.m.SetSettings(e.ctx, src, map[string]*string{"token": ptr("synthetic-corrupt-secret")}); err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", filepath.Join(filepath.Dir(e.dir), "shiki.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { raw.Close() })
		v2 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "sec-corrupt",
			"version": "1.1.0",
			"sources": [{
				"key": "corrupt-src",
				"name": "Corrupt",
				"lang": "zh",
				"preferences": [
					{"key": "token", "type": "text", "name": "Token"}
				]
			}]
		}`)
		// null and a mismatched manifest both decode without an error.
		for _, broken := range []string{"{corrupt", "null", `{"id":"other","version":"1.0.0","sources":[{"key":"x"}]}`} {
			if _, err := raw.Exec(`UPDATE plugin SET manifest = ? WHERE id = 'sec-corrupt'`, broken); err != nil {
				t.Fatal(err)
			}
			_, err := e.m.InstallFile(e.ctx, v2)
			if !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "sec-corrupt") {
				t.Errorf("upgrade should identify the unreadable installed manifest: %v", err)
			}
			rec, err := e.db.Plugin(e.ctx, "sec-corrupt")
			if err != nil || rec.Version != "1.0.0" {
				t.Fatalf("upgrade changed the installed version: %q, %v", rec.Version, err)
			}
			settings, err := e.db.SourceSettings(e.ctx, src)
			if err != nil || settings["token"] != "synthetic-corrupt-secret" {
				t.Fatalf("upgrade changed existing settings: %v", err)
			}
		}
	})
}

func TestInstallUpgradeKeepsSettingsByOrigin(t *testing.T) {
	t.Parallel()
	source := func(key string, kind plugin.FieldType, ids ...int64) plugin.SourceInfo {
		return plugin.SourceInfo{Key: key, Name: key, Lang: "en", MihonIDs: ids,
			Preferences: []plugin.Field{{Key: "mirror", Name: "Mirror", Type: kind}}}
	}
	module := func(t *testing.T, id, version string, srcs ...plugin.SourceInfo) []byte {
		t.Helper()
		raw, err := json.Marshal(plugin.Manifest{ABI: 1, ID: id, Version: version, Sources: srcs})
		if err != nil {
			t.Fatal(err)
		}
		return plugintest.ManifestStub(string(raw))
	}
	install := func(t *testing.T, e *env, version string, srcs ...plugin.SourceInfo) {
		t.Helper()
		_, err := e.m.InstallFile(e.ctx, module(t, "fiction", version, srcs...))
		if err != nil {
			t.Fatal(err)
		}
	}
	set := func(t *testing.T, e *env, key, value string) {
		t.Helper()
		if err := e.m.SetSettings(e.ctx, e.sourceID(t, key), map[string]*string{"mirror": &value}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(t *testing.T, e *env, key, want string) {
		t.Helper()
		id := e.sourceID(t, key)
		stored, err := e.db.SourceSettings(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if value, set := stored["mirror"]; set != (want != "") || value != want {
			t.Errorf("%s: wrong stored setting after upgrade (set=%t)", key, set)
		}
		got, err := e.m.Settings(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Set != (want != "") || got[0].Value != want {
			t.Errorf("%s: expected mirror to be set=%t with its own value", key, want != "")
		}
	}

	e := newEnv(t)
	old := source("sensitive", plugin.FieldSecret, 11)
	old.MihonImportAliases = []plugin.MihonImportAlias{{ID: 10, ChapterURLRule: "comic-uuid-path"}}
	plain := source("plain", plugin.FieldText, 20)
	install(t, e, "1.0.0", old, plain)
	oldID := e.sourceID(t, old.Key)
	set(t, e, old.Key, "synthetic")
	set(t, e, plain.Key, "keep")

	// Both input settings have been processed by the time the third ID
	// collides. The old mappings, value and masking must roll back together.
	if _, err := e.m.InstallFile(e.ctx, module(t, "another", "1.0.0", source("other", plugin.FieldText, 30))); err != nil {
		t.Fatal(err)
	}
	bad := module(t, "fiction", "1.1.0", source("merged", plugin.FieldText, 10, 20, 30))
	if _, err := e.m.InstallFile(e.ctx, bad); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("upgrade error = %v, want conflict", err)
	}
	if id, err := e.db.ResolveMihonSource(e.ctx, 10, ""); err != nil || id != oldID {
		t.Fatalf("original source = %d, %v, want %d", id, err, oldID)
	}
	if got, err := e.m.Settings(e.ctx, oldID); err != nil || len(got) != 1 || !got[0].Set || got[0].Value != "" {
		t.Fatalf("original setting should still be masked: %v", err)
	}
	check(t, e, plain.Key, "keep")

	// The first input is now public and its secret must be removed before
	// the second input's ordinary value is merged into the same key.
	merged := source("merged", plugin.FieldText, 10)
	merged.MihonImportAliases = []plugin.MihonImportAlias{{ID: 20, ChapterURLRule: "comic-uuid-path"}}
	install(t, e, "1.1.0", merged)
	check(t, e, merged.Key, "keep")
	install(t, e, "1.2.0", merged, source(old.Key, plugin.FieldText, 11))
	check(t, e, old.Key, "")
}

func TestLoginConcurrentUpgradeRace(t *testing.T) {
	t.Parallel()
	fictionV1 := plugintest.Fiction(t, nil)

	newLoginEnv := func(t *testing.T) (*env, chan struct{}, chan struct{}) {
		t.Helper()
		ctx := context.Background()
		dir := t.TempDir()
		db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
		inLogin := make(chan struct{})
		releaseLogin := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
			close(inLogin)
			<-releaseLogin
			fmt.Fprint(w, `{"token":"synthetic-login-token"}`)
		})
		rt, err := plugin.NewRuntime(ctx, plugin.Config{
			CacheDir:    plugintest.CacheDir(t),
			SharedCache: true,
			Transport:   plugintest.Site(t, mux),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rt.Close(ctx) })
		e := &env{ctx: ctx, db: db, rt: rt, dir: filepath.Join(dir, "plugins")}
		e.m = e.manager(t)
		return e, inLogin, releaseLogin
	}

	t.Run("upgrade downgrades token to text during login", func(t *testing.T) {
		e, inLogin, releaseLogin := newLoginEnv(t)
		if _, err := e.m.InstallFile(e.ctx, fictionV1); err != nil {
			t.Fatal(err)
		}
		src := e.sourceID(t, "fiction")

		loginErr := make(chan error, 1)
		go func() {
			loginErr <- e.m.Login(e.ctx, src, map[string]string{"user": "alice", "password": "pw"})
		}()
		<-inLogin

		v2 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "fiction",
			"version": "1.1.0",
			"sources": [{
				"key": "fiction",
				"name": "Race",
				"lang": "zh",
				"preferences": [
					{"key": "token", "type": "text", "name": "Token"},
					{"key": "other_secret", "type": "secret", "name": "Other"}
				],
				"login": [
					{"key": "user", "type": "text", "name": "User"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v2); err != nil {
			close(releaseLogin)
			t.Fatal(err)
		}
		close(releaseLogin)

		if err := <-loginErr; !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("Login err = %v, want ErrInvalid", err)
		}
		stored, err := e.db.SourceSettings(e.ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := stored["token"]; ok {
			t.Fatalf("downgraded token was written to source_setting: %v", stored)
		}
		got, err := e.m.Settings(e.ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range got {
			if s.Key == "token" && (s.Set || s.Value != "") {
				t.Fatalf("downgraded token leaked in Settings: %+v", s)
			}
		}
	})

	t.Run("upgrade removes login during login", func(t *testing.T) {
		e, inLogin, releaseLogin := newLoginEnv(t)
		if _, err := e.m.InstallFile(e.ctx, fictionV1); err != nil {
			t.Fatal(err)
		}
		src := e.sourceID(t, "fiction")

		loginErr := make(chan error, 1)
		go func() {
			loginErr <- e.m.Login(e.ctx, src, map[string]string{"user": "alice", "password": "pw"})
		}()
		<-inLogin

		v2 := plugintest.ManifestStub(`{
			"abi": 1,
			"id": "fiction",
			"version": "1.1.0",
			"sources": [{
				"key": "fiction",
				"name": "Race",
				"lang": "zh",
				"preferences": [
					{"key": "token", "type": "secret", "name": "Token"}
				]
			}]
		}`)
		if _, err := e.m.InstallFile(e.ctx, v2); err != nil {
			close(releaseLogin)
			t.Fatal(err)
		}
		close(releaseLogin)

		if err := <-loginErr; !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("Login err = %v, want ErrInvalid", err)
		}
		stored, err := e.db.SourceSettings(e.ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := stored["token"]; ok {
			t.Fatalf("token was written after login removal: %v", stored)
		}
	})

	// A source can keep its database ID across an uninstall. Neither a new
	// owner nor a fresh installation should inherit an earlier login.
	for _, replacement := range []string{"other", "fiction"} {
		t.Run("source reclaimed by "+replacement, func(t *testing.T) {
			e, inLogin, releaseLogin := newLoginEnv(t)
			if _, err := e.m.InstallFile(e.ctx, fictionV1); err != nil {
				t.Fatal(err)
			}
			src := e.sourceID(t, "fiction")
			release := sync.OnceFunc(func() { close(releaseLogin) })
			defer release()
			result := make(chan error, 1)
			go func() {
				result <- e.m.Login(e.ctx, src, map[string]string{"user": "alice", "password": "pw"})
			}()
			select {
			case <-inLogin:
			case err := <-result:
				t.Fatalf("login exited before the request: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("login did not reach the test site")
			}
			if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
				t.Fatal(err)
			}
			module := fictionV1
			if replacement != "fiction" {
				module = plugintest.ManifestStub(`{
					"abi":1, "id":"other", "version":"1.0.0",
					"sources":[{"key":"fiction", "name":"Replacement", "lang":"en",
						"login":[{"key":"user", "type":"text", "name":"User"}],
						"preferences":[{"key":"token","type":"secret","name":"Token"}]}]
				}`)
			}
			if _, err := e.m.InstallFile(e.ctx, module); err != nil {
				t.Fatal(err)
			}
			if e.sourceID(t, "fiction") != src {
				t.Fatal("source was not reclaimed")
			}
			release()
			if err := <-result; !errors.Is(err, model.ErrConflict) {
				t.Errorf("login result = %v, want conflict", err)
			}
			stored, err := e.db.SourceSettings(e.ctx, src)
			if err != nil || len(stored) != 0 {
				t.Fatalf("replacement received settings from a previous login: %v", err)
			}
		})
	}

	t.Run("uninstall during login", func(t *testing.T) {
		e, inLogin, releaseLogin := newLoginEnv(t)
		if _, err := e.m.InstallFile(e.ctx, fictionV1); err != nil {
			t.Fatal(err)
		}
		src := e.sourceID(t, "fiction")

		loginErr := make(chan error, 1)
		go func() {
			loginErr <- e.m.Login(e.ctx, src, map[string]string{"user": "alice", "password": "pw"})
		}()
		<-inLogin

		if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
			close(releaseLogin)
			t.Fatal(err)
		}
		close(releaseLogin)

		if err := <-loginErr; !errors.Is(err, model.ErrUnavailable) {
			t.Fatalf("Login err = %v, want ErrUnavailable", err)
		}
		stored, err := e.db.SourceSettings(e.ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) != 0 {
			t.Fatalf("settings written after uninstall: %v", stored)
		}
	})
}

func ptr[T any](v T) *T { return &v }

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// TestImportThenInstallKeepsReadingData is the milestone's acceptance case:
// a backup from a Mihon extension whose chapter URLs differ from the plugin's
// is imported first; installing the plugin takes the manga over, and the
// first refresh moves every chapter's reading data onto the new URLs.
// Uninstalling and reinstalling then loses nothing.
func TestImportThenInstallKeepsReadingData(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	b := &mihon.Backup{Sources: []mihon.Source{{Name: "虚构漫画", SourceID: 42}}}
	m := mihon.Manga{Source: 42, URL: "/m/1", Title: "甲", Favorite: true, DateAdded: 1_700_000_000_000}
	for n := 1; n <= 3; n++ {
		m.Chapters = append(m.Chapters, mihon.Chapter{URL: fmt.Sprintf("/old/1/%d", n), Name: fmt.Sprintf("第%d话", n),
			ChapterNumber: float32(n), Read: n < 3, Bookmark: n == 2, LastPageRead: int64(n * 10)})
	}
	m.History = []mihon.History{{URL: "/old/1/2", LastRead: 1_700_000_100_000, ReadDuration: 60_000}}
	b.Manga = append(b.Manga, m)
	if _, err := backup.Import(e.ctx, e.db, e.alice, b, backup.Options{}, nil); err != nil {
		t.Fatal(err)
	}

	before := snapshot(t, e)
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, map[string]string{"mihonIDs": "42"})); err != nil {
		t.Fatal(err)
	}
	lib, _ := e.db.LibraryItems(e.ctx, e.alice)
	if len(lib) != 1 {
		t.Fatalf("library = %+v", lib)
	}
	id := lib[0].Manga.ID
	if src, _ := e.db.Source(e.ctx, lib[0].Manga.SourceID); src.Key != "fiction" {
		t.Fatalf("manga not taken over: %+v", src)
	}
	res, err := e.m.Refresh(e.ctx, id)
	if err != nil || res.Transferred != 3 {
		t.Fatalf("refresh = %+v, %v", res, err)
	}
	after := snapshot(t, e)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("reading data changed:\nbefore %v\nafter  %v", before, after)
	}
	chs, err := e.db.Chapters(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	missing := map[string]bool{}
	for _, ch := range chs {
		if ch.MissingSince.IsZero() {
			listed = append(listed, ch.URL)
		} else {
			missing[ch.URL] = true
		}
	}
	if !slices.Equal(listed, []string{"/c/c3", "/c/c2", "/c/c1"}) ||
		len(missing) != 3 || !missing["/old/1/1"] || !missing["/old/1/2"] || !missing["/old/1/3"] {
		t.Fatalf("listed chapters = %v, missing chapters = %v", listed, missing)
	}

	if err := e.m.Uninstall(e.ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(snapshot(t, e)) != fmt.Sprint(after) {
		t.Fatal("uninstall changed reading data")
	}
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, map[string]string{"mihonIDs": "42", "version": "1.0.1"})); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Refresh(e.ctx, id); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(snapshot(t, e)) != fmt.Sprint(after) {
		t.Fatal("reinstall changed reading data")
	}
}

// snapshot is alice's reading data keyed by chapter number, which is what
// must survive URL changes.
func snapshot(t *testing.T, e *env) map[float64]string {
	t.Helper()
	lib, err := e.db.LibraryItems(e.ctx, e.alice)
	if err != nil || len(lib) != 1 {
		t.Fatalf("library = %+v, %v", lib, err)
	}
	id := lib[0].Manga.ID
	chs, _ := e.db.Chapters(e.ctx, id)
	states, _ := e.db.ChapterStates(e.ctx, e.alice, id)
	hist, _, err := e.db.History(e.ctx, e.alice, store.HistoryQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	out := map[float64]string{}
	for _, c := range chs {
		s, ok := states[c.ID]
		if !ok {
			continue
		}
		out[c.Number] = fmt.Sprintf("read=%v bm=%v page=%d at=%v", s.Read, s.Bookmarked, s.LastPage, s.LastReadAt.UnixMilli())
	}
	for _, h := range hist {
		out[-1] = fmt.Sprintf("history=%v@%d", h.Chapter.Number, h.State.LastReadAt.UnixMilli())
	}
	return out
}

// TestIconBackfill: a plugin installed before Shiki kept icons gets its
// icon recorded once the manager starts.
func TestIconBackfill(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.m.InstallFile(e.ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(filepath.Dir(e.dir), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`UPDATE plugin SET icon = NULL`) // as migration 0014 left it
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	if rec, _ := e.db.Plugin(e.ctx, "fiction"); rec.HasIcon {
		t.Fatal("icon still recorded")
	}
	e.manager(t)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if rec, err := e.db.Plugin(e.ctx, "fiction"); err == nil && rec.HasIcon {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("icon not backfilled")
		}
	}
	if left, err := e.db.IconUnknown(e.ctx); err != nil || len(left) != 0 {
		t.Fatalf("still unknown: %+v, %v", left, err)
	}
}

// TestInstalledPluginInvalidLangStillLoads verifies that a plugin installed
// before strict Lang validation (for example with lang "") still loads and
// serves requests via Manager.loadPlugin, while newly installing the same
// module is rejected with model.ErrInvalid.
func TestInstalledPluginInvalidLangStillLoads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:    plugintest.CacheDir(t),
		SharedCache: true,
		Transport:   fictionSite(t),
		Log:         logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })

	pluginDir := filepath.Join(dir, "plugins")
	m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: pluginDir, Log: logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	// Build a module with an empty Lang (previously allowed by ^[A-Za-z0-9-]{0,16}$).
	wasm := plugintest.Fiction(t, map[string]string{"lang": ""})
	if _, err := m.InstallFile(ctx, wasm); !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "invalid language") {
		t.Fatalf("InstallFile with empty lang = %v, want model.ErrInvalid (invalid language)", err)
	}

	// Simulate an already-installed plugin from before the upgrade by placing
	// the module on disk and inserting its DB record directly.
	sum := sha(wasm)
	if err := os.WriteFile(filepath.Join(pluginDir, plugin.ModuleFilename("fiction", sum)), wasm, 0o600); err != nil {
		t.Fatal(err)
	}
	storedMan, err := json.Marshal(plugin.Manifest{
		ABI:     1,
		ID:      "fiction",
		Version: "1.0.0",
		Sources: []plugin.SourceInfo{{Key: "fiction", Name: "虚构漫画", Lang: ""}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InstallPlugin(ctx,
		store.PluginRecord{ID: "fiction", Version: "1.0.0", SHA256: sum, Manifest: storedMan},
		[]store.PluginSource{{Key: "fiction", Name: "虚构漫画", Lang: ""}},
	); err != nil {
		t.Fatal(err)
	}

	// Loading and using the already-installed plugin must succeed with a warning.
	all, err := db.Sources(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("Sources = %+v, %v", all, err)
	}
	logBuf.Reset()
	ms, _, err := m.Browse(ctx, all[0].ID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil {
		t.Fatalf("Browse on already-installed plugin with empty lang failed: %v", err)
	}
	if len(ms) == 0 {
		t.Fatal("Browse returned no manga")
	}
	if !strings.Contains(logBuf.String(), "keeping non-standard language") {
		t.Errorf("expected warning log for non-standard language, got: %s", logBuf.String())
	}

	// Stored manifests normalize valid casing on read while keeping invalid values intact.
	legacyMan, err := sources.Manifest(store.PluginRecord{
		Manifest: []byte(`{"abi":1,"id":"p","version":"1.0.0","sources":[{"key":"a","name":"A","lang":"ZH-HANT"},{"key":"b","name":"B","lang":""}]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if legacyMan.Sources[0].Lang != "zh-Hant" || legacyMan.Sources[1].Lang != "" {
		t.Fatalf("sources.Manifest langs = %q, %q; want %q, %q", legacyMan.Sources[0].Lang, legacyMan.Sources[1].Lang, "zh-Hant", "")
	}
}

func TestVerifyIndexContractAndLangNormalization(t *testing.T) {
	t.Parallel()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	validSum := sha([]byte("synthetic-wasm-payload"))
	validEntry := func(id string) sources.IndexEntry {
		return sources.IndexEntry{
			ID:      id,
			Version: "1.0.0",
			ABI:     1,
			SHA256:  validSum,
			Size:    22,
			URL:     id + "-1.0.0.wasm",
			Sources: []sources.IndexSource{{
				Key:  "main",
				Name: "Synthetic Source",
				Lang: "en",
			}},
		}
	}

	rejectCases := []struct {
		name string
		ix   sources.Index
	}{
		{
			name: "duplicate plugin id",
			ix: sources.Index{
				Name: "synthetic-repo",
				Plugins: []sources.IndexEntry{
					validEntry("dup-plugin"),
					func() sources.IndexEntry {
						e := validEntry("dup-plugin")
						e.Version = "1.1.0"
						e.URL = "dup-plugin-1.1.0.wasm"
						return e
					}(),
				},
			},
		},
		{
			name: "empty module sha256",
			ix: sources.Index{
				Name: "synthetic-repo",
				Plugins: []sources.IndexEntry{func() sources.IndexEntry {
					e := validEntry("alpha")
					e.SHA256 = ""
					return e
				}()},
			},
		},
		{
			name: "non-hex module sha256",
			ix: sources.Index{
				Name: "synthetic-repo",
				Plugins: []sources.IndexEntry{func() sources.IndexEntry {
					e := validEntry("alpha")
					e.SHA256 = "NOT-A-VALID-SHA256"
					return e
				}()},
			},
		},
		{
			name: "uppercase module sha256",
			ix: sources.Index{
				Name: "synthetic-repo",
				Plugins: []sources.IndexEntry{func() sources.IndexEntry {
					e := validEntry("alpha")
					e.SHA256 = strings.ToUpper(validSum)
					return e
				}()},
			},
		},
		{
			name: "empty source key",
			ix: sources.Index{
				Name: "synthetic-repo",
				Plugins: []sources.IndexEntry{func() sources.IndexEntry {
					e := validEntry("alpha")
					e.Sources[0].Key = ""
					return e
				}()},
			},
		},
		{
			name: "invalid source key",
			ix: sources.Index{
				Name: "synthetic-repo",
				Plugins: []sources.IndexEntry{func() sources.IndexEntry {
					e := validEntry("alpha")
					e.Sources[0].Key = "BAD KEY!"
					return e
				}()},
			},
		},
		{
			name: "duplicate source key within plugin",
			ix: sources.Index{
				Name: "synthetic-repo",
				Plugins: []sources.IndexEntry{func() sources.IndexEntry {
					e := validEntry("alpha")
					e.Sources = append(e.Sources, sources.IndexSource{
						Key:  "main",
						Name: "Duplicate Key",
						Lang: "ja",
					})
					return e
				}()},
			},
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			data, sig, err := sources.SignIndex(priv, tc.ix)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sources.VerifyIndex(pub, data, sig); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("VerifyIndex(%s) = %v, want model.ErrInvalid", tc.name, err)
			}
		})
	}

	// Distinct plugins may share the same source key; valid BCP-47 tags are
	// canonicalized while empty/non-standard legacy tags are preserved intact.
	validIx := sources.Index{
		Name: "synthetic-repo",
		Plugins: []sources.IndexEntry{
			{
				ID:      "plugin-a",
				Version: "1.0.0",
				ABI:     1,
				SHA256:  validSum,
				Size:    22,
				URL:     "plugin-a-1.0.0.wasm",
				Sources: []sources.IndexSource{
					{Key: "main", Name: "A Main", Lang: "ZH-HANT"},
					{Key: "alt", Name: "A Alt", Lang: "en-us"},
					{Key: "legacy-empty", Name: "A Legacy Empty", Lang: ""},
					{Key: "legacy-raw", Name: "A Legacy Raw", Lang: "not_a_lang"},
				},
			},
			{
				ID:      "plugin-b",
				Version: "1.0.0",
				ABI:     1,
				SHA256:  validSum,
				Size:    22,
				URL:     "plugin-b-1.0.0.wasm",
				Sources: []sources.IndexSource{
					{Key: "main", Name: "B Main", Lang: "JA"},
				},
			},
		},
	}
	data, sig, err := sources.SignIndex(priv, validIx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := sources.VerifyIndex(pub, data, sig)
	if err != nil {
		t.Fatalf("VerifyIndex(valid) = %v", err)
	}
	gotLangs := []string{
		got.Plugins[0].Sources[0].Lang,
		got.Plugins[0].Sources[1].Lang,
		got.Plugins[0].Sources[2].Lang,
		got.Plugins[0].Sources[3].Lang,
		got.Plugins[1].Sources[0].Lang,
	}
	wantLangs := []string{"zh-Hant", "en-US", "", "not_a_lang", "ja"}
	for i := range wantLangs {
		if gotLangs[i] != wantLangs[i] {
			t.Fatalf("VerifyIndex langs = %q, want %q", gotLangs, wantLangs)
		}
	}
}

func TestIndexEntryForNormalizesLang(t *testing.T) {
	t.Parallel()
	man := plugin.Manifest{
		ID:      "synthetic-plugin",
		Version: "1.0.0",
		ABI:     1,
		Sources: []plugin.SourceInfo{
			{Key: "a", Name: "A", Lang: "ZH-HANT"},
			{Key: "b", Name: "B", Lang: "en-us"},
			{Key: "c", Name: "C", Lang: ""},
		},
	}
	sum := sha([]byte("synthetic-wasm"))
	entry := sources.IndexEntryFor(man, sum, 14, "synthetic-plugin-1.0.0.wasm")
	if len(entry.Sources) != 3 {
		t.Fatalf("len(Sources) = %d, want 3", len(entry.Sources))
	}
	if entry.Sources[0].Lang != "zh-Hant" || entry.Sources[1].Lang != "en-US" || entry.Sources[2].Lang != "" {
		t.Fatalf("IndexEntryFor langs = [%q, %q, %q], want [zh-Hant, en-US, \"\"]",
			entry.Sources[0].Lang, entry.Sources[1].Lang, entry.Sources[2].Lang)
	}
}

func TestStoredIndexNormalizesLangTolerantly(t *testing.T) {
	t.Parallel()
	legacy := []byte(`{"format":1,"name":"legacy-repo","plugins":[{"id":"legacy-plugin","version":"1.0.0","url":"legacy-1.0.0.wasm","sources":[{"key":"a","name":"A","lang":"ZH-HANT","nsfw":true},{"key":"b","name":"B","lang":"en-us"},{"key":"c","name":"C","lang":""},{"key":"d","name":"D","lang":"not_a_lang"}]}]}`)
	ix := sources.StoredIndex(store.Repo{Index: legacy})
	if len(ix.Plugins) != 1 || len(ix.Plugins[0].Sources) != 4 {
		t.Fatalf("StoredIndex plugins = %+v", ix.Plugins)
	}
	srcs := ix.Plugins[0].Sources
	if srcs[0].Lang != "zh-Hant" || srcs[0].ContentRating != model.RatingMixed || !srcs[0].NSFW {
		t.Fatalf("source[0] = %+v, want lang=zh-Hant rating=mixed nsfw=true", srcs[0])
	}
	if srcs[1].Lang != "en-US" {
		t.Fatalf("source[1].Lang = %q, want en-US", srcs[1].Lang)
	}
	if srcs[2].Lang != "" {
		t.Fatalf("source[2].Lang = %q, want empty", srcs[2].Lang)
	}
	if srcs[3].Lang != "not_a_lang" {
		t.Fatalf("source[3].Lang = %q, want not_a_lang preserved", srcs[3].Lang)
	}
}
