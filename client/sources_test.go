package client_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/httpapi"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
)

// pluginServer serves the API with plugin support whose plugins reach a
// fake site, and returns an admin client and a regular user's client.
func pluginServer(t *testing.T) (admin, reader *client.Client, rt *plugin.Runtime) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	site := http.NewServeMux()
	site.HandleFunc("GET /list", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":"1","title":"甲"}],"more":false}`)
	})
	site.HandleFunc("GET /search", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	})
	site.HandleFunc("GET /manga/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"1","title":"甲","author":"某人","status":2}`)
	})
	site.HandleFunc("GET /manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"chapters":[{"id":"2","name":"第2话"},{"id":"1","name":"第1话"}]}`)
	})
	site.HandleFunc("GET /chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"images":["https://img.fiction.test/1.jpg"]}`)
	})
	cache, err := os.MkdirTemp("", "shiki-client-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(cache) })
	rt, err = plugin.NewRuntime(ctx, plugin.Config{CacheDir: cache, Transport: plugintest.Site(t, site)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })
	m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: filepath.Join(dir, "plugins")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	h := httpapi.New(httpapi.Config{DB: db, SetupToken: "tok", Sources: m})
	t.Cleanup(h.Close)
	admin = client.NewInProcess(h)
	if _, err := admin.Setup(ctx, "admin", "admin-pass-1", "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	reader = client.NewInProcess(h)
	if _, err := reader.Login(ctx, "reader", "reader-pass"); err != nil {
		t.Fatal(err)
	}
	return admin, reader, rt
}

func TestPluginsAndBrowsing(t *testing.T) {
	ctx := context.Background()
	admin, reader, _ := pluginServer(t)

	if _, err := reader.UploadPlugin(ctx, plugintest.Fiction(t, nil)); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("user uploads plugin: %v", err)
	}
	if _, err := admin.UploadPlugin(ctx, []byte("junk")); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("junk upload: %v", err)
	}
	inst := must[api.InstallResult](t)(admin.UploadPlugin(ctx, plugintest.Fiction(t, map[string]string{"mihonIDs": "7238667504044899585"})))
	if inst.Plugin.ID != "fiction" || inst.Plugin.RepoID != 0 || inst.Plugin.Sources[0].MihonIDs[0] != "7238667504044899585" {
		t.Fatalf("install = %+v", inst)
	}

	srcs := must[[]api.Source](t)(reader.Sources(ctx))
	if len(srcs) != 1 || !srcs[0].Available || srcs[0].Plugin != "fiction" || len(srcs[0].Filters) != 1 || srcs[0].Filters[0].Default != "hot" {
		t.Fatalf("sources = %+v", srcs)
	}
	src := srcs[0].ID
	page := must[api.BrowsePage](t)(reader.Browse(ctx, src, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
	if len(page.Manga) != 1 || page.Manga[0].Title != "甲" || page.HasNext {
		t.Fatalf("browse = %+v", page)
	}
	if _, err := reader.Browse(ctx, src, api.BrowseRequest{Listing: api.ListingSearch, Page: 1, Query: "x"}); !client.IsCode(err, api.CodeUpstream) {
		t.Fatalf("failing site: %v", err)
	} else if e := err.(*client.Error); e.Status != http.StatusBadGateway {
		t.Fatalf("status %d", e.Status)
	}
	if _, err := reader.Browse(ctx, src, api.BrowseRequest{Listing: "nope", Page: 1}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("bad listing: %v", err)
	}

	d := must[api.MangaDetail](t)(reader.RefreshManga(ctx, page.Manga[0].ID))
	if d.Manga.Author != "某人" || !d.Manga.Initialized || len(d.Chapters) != 2 || d.Chapters[0].Number != 2 || !d.Source.Available {
		t.Fatalf("refresh = %+v", d)
	}
	pages := must[[]api.Page](t)(reader.Pages(ctx, d.Chapters[0].ID))
	if len(pages) != 1 || pages[0].Index != 0 || pages[0].Headers["Referer"] == "" {
		t.Fatalf("pages = %+v", pages)
	}

	if _, err := reader.SourceSettings(ctx, src); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("user reads settings: %v", err)
	}
	tok := "secret-token"
	if err := admin.SetSourceSettings(ctx, src, map[string]*string{"token": &tok}); err != nil {
		t.Fatal(err)
	}
	set := must[[]api.Setting](t)(admin.SourceSettings(ctx, src))
	if len(set) != 2 || set[1].Key != "token" || !set[1].Set || set[1].Value != "" || set[0].Value != "a" {
		t.Fatalf("settings = %+v", set)
	}

	if err := admin.UninstallPlugin(ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.RefreshManga(ctx, d.Manga.ID); !client.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("refresh without plugin: %v", err)
	}
	if got := must[api.MangaDetail](t)(reader.Manga(ctx, d.Manga.ID)); len(got.Chapters) != 2 || got.Source.Available {
		t.Fatalf("manga after uninstall = %+v", got)
	}
}

func TestRepositories(t *testing.T) {
	ctx := context.Background()
	admin, reader, rt := pluginServer(t)
	pub, priv, _ := ed25519.GenerateKey(nil)
	var mu sync.Mutex
	files := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b, ok := files[r.URL.Path]
		mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	defer srv.Close()
	publish := func(version string) {
		wasm := plugintest.Fiction(t, map[string]string{"version": version})
		p, err := rt.Load(ctx, wasm)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(wasm)
		ix := sources.Index{Name: "仓库", Plugins: []sources.IndexEntry{sources.IndexEntryFor(p.Manifest(), hex.EncodeToString(sum[:]), int64(len(wasm)), "m/fiction.wasm")}}
		p.Close()
		data, sig, err := sources.SignIndex(priv, ix)
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		files["/index.json"], files["/index.json.sig"], files["/m/fiction.wasm"] = data, sig, wasm
		mu.Unlock()
	}
	publish("1.0.0")

	if _, err := reader.AddRepo(ctx, srv.URL+"/index.json", sources.FormatPublicKey(pub)); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("user adds repo: %v", err)
	}
	if _, err := admin.AddRepo(ctx, srv.URL+"/missing.json", sources.FormatPublicKey(pub)); !client.IsCode(err, api.CodeUpstream) {
		t.Fatalf("unreachable index: %v", err)
	}
	repo := must[api.Repo](t)(admin.AddRepo(ctx, srv.URL+"/index.json", sources.FormatPublicKey(pub)))
	if repo.Name != "仓库" || len(repo.Plugins) != 1 || repo.Plugins[0].Installed != "" || repo.FetchedAt == nil {
		t.Fatalf("repo = %+v", repo)
	}
	inst := must[api.InstallResult](t)(admin.InstallPlugin(ctx, repo.ID, "fiction"))
	if inst.Plugin.Version != "1.0.0" || inst.Plugin.RepoID != repo.ID {
		t.Fatalf("install = %+v", inst)
	}
	publish("1.1.0")
	repo = must[api.Repo](t)(admin.RefreshRepo(ctx, repo.ID))
	if repo.Plugins[0].Installed != "1.0.0" || repo.Plugins[0].Version != "1.1.0" {
		t.Fatalf("refreshed repo = %+v", repo)
	}
	if ps := must[[]api.Plugin](t)(admin.Plugins(ctx)); len(ps) != 1 || ps[0].Latest != "1.1.0" {
		t.Fatalf("plugins = %+v", ps)
	}
	if inst := must[api.InstallResult](t)(admin.UpdatePlugin(ctx, "fiction")); inst.Plugin.Version != "1.1.0" || inst.Plugin.Latest != "" {
		t.Fatalf("update = %+v", inst)
	}
	if _, err := admin.UpdatePlugin(ctx, "fiction"); !client.IsCode(err, api.CodeConflict) {
		t.Fatalf("update to the same version: %v", err)
	}
	if err := admin.DeleteRepo(ctx, repo.ID); !client.IsCode(err, api.CodeConflict) {
		t.Fatalf("delete repo in use: %v", err)
	}
	if err := admin.UninstallPlugin(ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	if err := admin.DeleteRepo(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}
	if rs := must[[]api.Repo](t)(admin.Repos(ctx)); len(rs) != 0 {
		t.Fatalf("repos = %+v", rs)
	}
}

func TestSourcesWithoutPlugins(t *testing.T) {
	ctx := context.Background()
	_, admin := apiServer(t, 0)
	if _, err := admin.UploadPlugin(ctx, []byte("junk")); !client.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("upload without support: %v", err)
	} else if e := err.(*client.Error); e.Status != http.StatusServiceUnavailable {
		t.Fatalf("status %d", e.Status)
	}
	if _, err := admin.Browse(ctx, 1, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}); !client.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("browse without support: %v", err)
	}
}
