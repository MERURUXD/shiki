package client_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/httpapi"
	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

// pluginServer serves the API with plugin support whose plugins reach a
// fake site, and returns an admin client and a regular user's client.
func pluginServer(t *testing.T) (admin, reader *client.Client, rt *plugin.Runtime) {
	t.Helper()
	return pluginServerOver(t, false)
}

// pluginServerOver is pluginServer over TCP when tcp is set, in process
// otherwise.
func pluginServerOver(t *testing.T, tcp bool) (admin, reader *client.Client, rt *plugin.Runtime) {
	t.Helper()
	admin, reader, rt, _ = pluginHandler(t, tcp)
	return admin, reader, rt
}

// pluginHandler is pluginServerOver that also returns the API.
func pluginHandler(t *testing.T, tcp bool) (admin, reader *client.Client, rt *plugin.Runtime, h *httpapi.Handler) {
	t.Helper()
	admin, reader, rt, h = pluginHandlerLogging(t, tcp, t.TempDir(), nil)
	return admin, reader, rt, h
}

// The account the fake site's login takes, and the token it answers with.
const fictionUser, fictionPassword, fictionToken = "alice", "fictional-pass-1", "fictional.jwt.token"

// pluginHandlerLogging is pluginHandler with its data in dir, logging every
// component to log when it is not nil.
func pluginHandlerLogging(t *testing.T, tcp bool, dir string, log *slog.Logger) (admin, reader *client.Client, rt *plugin.Runtime, h *httpapi.Handler) {
	t.Helper()
	ctx := context.Background()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
	site := http.NewServeMux()
	site.HandleFunc("GET /list", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":"1","title":"甲","cover":"https://img.fiction.test/img/cover.png"}],"more":false}`)
	})
	site.HandleFunc("GET /search", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	})
	site.HandleFunc("GET /manga/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"1","title":"甲","author":"某人","status":2,"cover":"https://img.fiction.test/img/cover.png","web":"https://fiction.test/comic/1"}`)
	})
	site.HandleFunc("GET /manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"chapters":[{"id":"2","name":"第2话"},{"id":"1","name":"第1话"}]}`)
	})
	site.HandleFunc("GET /chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"images":["https://img.fiction.test/img/1.png"]}`)
	})
	site.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		sum := md5.Sum([]byte(fictionPassword))
		if r.PostFormValue("user") != fictionUser || r.PostFormValue("passwd") != hex.EncodeToString(sum[:]) {
			fmt.Fprint(w, `{"error":"用户名或密码错误"}`)
			return
		}
		fmt.Fprintf(w, `{"token":%q}`, fictionToken)
	})
	site.HandleFunc("GET /img/{f}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain") // the bytes decide
		fmt.Fprint(w, "\x89PNG\r\n\x1a\n"+r.PathValue("f"))
	})
	var err error
	rt, err = plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true, Transport: plugintest.Site(t, site), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })
	imgs, err := images.Open(filepath.Join(dir, "images"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	// Trusts the certificate every httptest TLS server presents, for
	// repositories served over HTTPS.
	secure := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(secure.Close)
	m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: filepath.Join(dir, "plugins"), Images: imgs, HTTP: secure.Client(),
		Downloads: filepath.Join(dir, "downloads"), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	set, err := settings.Open(ctx, db, log)
	if err != nil {
		t.Fatal(err)
	}
	h = httpapi.New(httpapi.Config{DB: db, Settings: set, SetupToken: "tok", Sources: m, Log: log})
	t.Cleanup(h.Close)
	newClient := func() *client.Client { return client.NewInProcess(h) }
	if tcp {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		newClient = func() *client.Client { return client.New(srv.URL, srv.Client()) }
	}
	admin = newClient()
	if _, err := admin.Setup(ctx, "admin", "admin-pass-1", "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	reader = newClient()
	if _, err := reader.Login(ctx, "reader", "reader-pass"); err != nil {
		t.Fatal(err)
	}
	return admin, reader, rt, h
}

func TestPluginsAndBrowsing(t *testing.T) {
	t.Parallel()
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
	if len(srcs) != 1 || !srcs[0].Available || srcs[0].Plugin != "fiction" || len(srcs[0].Filters) != 4 || srcs[0].Filters[0].Default != "hot" ||
		!slices.Equal(srcs[0].MihonIDs, []string{"7238667504044899585"}) {
		t.Fatalf("sources = %+v", srcs)
	}
	// The plugin's icon stands for it and its sources.
	if srcs[0].IconURL == "" {
		t.Fatalf("source without icon: %+v", srcs[0])
	}
	if resp, body := readAll(t)(reader.Open(ctx, srcs[0].IconURL, "")); body != "\x89PNG\r\n\x1a\nfiction-icon" ||
		resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("icon = %q, %v", body, resp.Header)
	}
	if ps := must[[]api.Plugin](t)(admin.Plugins(ctx)); ps[0].IconURL != srcs[0].IconURL {
		t.Fatalf("plugin icon %q, source icon %q", ps[0].IconURL, srcs[0].IconURL)
	}
	if _, err := reader.Open(ctx, "/api/v1/plugins/nope/icon", ""); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("icon of no plugin: %v", err)
	}
	if g := srcs[0].Filters[3]; g.Type != "group" || len(g.Fields) != 2 || g.Fields[1].Key != "tags" || len(g.Fields[1].Options) != 2 {
		t.Fatalf("filter group = %+v", g)
	}
	src := srcs[0].ID
	// The plugin gets every filter, with defaults for those not sent; a
	// filter in a group is set by its own key.
	search := func(filters map[string]string) (string, error) {
		p, err := reader.Browse(ctx, src, api.BrowseRequest{Listing: api.ListingSearch, Page: 1, Query: "filters", Filters: filters})
		if err != nil {
			return "", err
		}
		return p.Manga[0].Title, nil
	}
	if got, err := search(nil); err != nil || got != `done=ignore order={ false}/false tags=[] langs=["zh"]` {
		t.Fatalf("default filters = %q, %v", got, err)
	}
	if got, err := search(map[string]string{"tags": `["b","a"]`, "order": "num:desc"}); err != nil || got != `done=ignore order={num false}/true tags=["b" "a"] langs=["zh"]` {
		t.Fatalf("set filters = %q, %v", got, err)
	}
	for _, bad := range []map[string]string{{"tags": `["c"]`}, {"done": "yes"}, {"order": "num"}} {
		if _, err := search(bad); !client.IsCode(err, api.CodeInvalid) {
			t.Fatalf("filters %v: %v", bad, err)
		}
	}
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
	if d.Manga.Author != "某人" || !d.Manga.Initialized || len(d.Chapters) != 2 || d.Chapters[0].Number != 2 || !d.Source.Available || d.Source.IconURL != srcs[0].IconURL ||
		d.Manga.WebURL != "https://fiction.test/comic/1" {
		t.Fatalf("refresh = %+v", d)
	}
	pages := must[[]api.Page](t)(reader.Pages(ctx, d.Chapters[0].ID))
	if len(pages) != 1 || pages[0].Index != 0 || pages[0].URL != fmt.Sprintf("/api/v1/chapters/%d/pages/0", d.Chapters[0].ID) {
		t.Fatalf("pages = %+v", pages)
	}

	if _, err := reader.SourceSettings(ctx, src); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("user reads settings: %v", err)
	}
	tok := "secret-token"
	if err := reader.SetSourceSettings(ctx, src, map[string]*string{"token": &tok}); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("user patches settings: %v", err)
	}
	if err := admin.SetSourceSettings(ctx, src, map[string]*string{"token": &tok}); err != nil {
		t.Fatal(err)
	}
	set := must[[]api.Setting](t)(admin.SourceSettings(ctx, src))
	if len(set) != 3 || set[1].Key != "token" || !set[1].Set || set[1].Value != "" || set[0].Value != "a" || set[2].Value != `["zh"]` {
		t.Fatalf("settings = %+v", set)
	}
	langs, bad := `["en","zh"]`, `["fr"]`
	if err := admin.SetSourceSettings(ctx, src, map[string]*string{"langs": &bad}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("unknown option: %v", err)
	}
	if err := admin.SetSourceSettings(ctx, src, map[string]*string{"langs": &langs}); err != nil {
		t.Fatal(err)
	}
	if got, err := search(nil); err != nil || !strings.HasSuffix(got, `langs=["en" "zh"]`) {
		t.Fatalf("multi preference = %q, %v", got, err)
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
	t.Parallel()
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
	// publish lists the module's icon in the index; the served icon file
	// is served instead when given.
	publish := func(version string, served []byte) {
		wasm := plugintest.Fiction(t, map[string]string{"version": version, "contentRating": api.RatingMixed})
		p, err := rt.Load(ctx, wasm)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(wasm)
		e := sources.IndexEntryFor(p.Manifest(), hex.EncodeToString(sum[:]), int64(len(wasm)), "m/fiction.wasm")
		icon := p.Manifest().Icon
		iconSum := sha256.Sum256(icon)
		e.Icon = &sources.IndexFile{URL: "m/icon.png", SHA256: hex.EncodeToString(iconSum[:])}
		p.Close()
		data, sig, err := sources.SignIndex(priv, sources.Index{Name: "仓库", Plugins: []sources.IndexEntry{e}})
		if err != nil {
			t.Fatal(err)
		}
		if served != nil {
			icon = served
		}
		mu.Lock()
		files["/index.json"], files["/index.json.sig"], files["/m/fiction.wasm"], files["/m/icon.png"] = data, sig, wasm, icon
		mu.Unlock()
	}
	swapped := []byte("\x89PNG\r\n\x1a\nswapped")
	publish("1.0.0", swapped)

	if _, err := reader.AddRepo(ctx, srv.URL+"/index.json", sources.FormatPublicKey(pub)); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("user adds repo: %v", err)
	}
	if _, err := admin.AddRepo(ctx, srv.URL+"/missing.json", sources.FormatPublicKey(pub)); !client.IsCode(err, api.CodeUpstream) {
		t.Fatalf("unreachable index: %v", err)
	}
	repo := must[api.Repo](t)(admin.AddRepo(ctx, srv.URL+"/index.json", sources.FormatPublicKey(pub)))
	if repo.Name != "仓库" || len(repo.Plugins) != 1 || repo.Plugins[0].Installed != "" || repo.FetchedAt == nil ||
		repo.Plugins[0].IconURL == "" {
		t.Fatalf("repo = %+v", repo)
	}
	if src := repo.Plugins[0].Sources[0]; src.ContentRating != api.RatingMixed || !src.NSFW {
		t.Fatalf("repository source: %+v", src)
	}
	// The icon of a plugin not yet installed: checked against the signed
	// index, then kept.
	iconURL := repo.Plugins[0].IconURL
	if _, err := admin.Open(ctx, iconURL, ""); !client.IsCode(err, api.CodeUpstream) {
		t.Fatalf("icon not matching the index: %v", err)
	}
	publish("1.0.0", nil)
	if resp, body := readAll(t)(admin.Open(ctx, iconURL, "")); body != "\x89PNG\r\n\x1a\nfiction-icon" || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("repo icon = %q, %v", body, resp.Header)
	}
	if _, err := reader.Open(ctx, iconURL, ""); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("user reads repo icon: %v", err)
	}
	mu.Lock()
	files["/m/icon.png"] = swapped
	mu.Unlock()
	if _, body := readAll(t)(admin.Open(ctx, iconURL, "")); body != "\x89PNG\r\n\x1a\nfiction-icon" {
		t.Fatalf("cached repo icon = %q", body)
	}
	if _, err := admin.Open(ctx, "/api/v1/repos/"+strconv.FormatInt(repo.ID, 10)+"/plugins/nope/icon", ""); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("icon of an unlisted plugin: %v", err)
	}
	inst := must[api.InstallResult](t)(admin.InstallPlugin(ctx, repo.ID, "fiction"))
	if inst.Plugin.Version != "1.0.0" || inst.Plugin.RepoID != repo.ID {
		t.Fatalf("install = %+v", inst)
	}
	publish("1.1.0", nil)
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
	t.Parallel()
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

func readAll(t *testing.T) func(*http.Response, error) (*http.Response, string) {
	return func(resp *http.Response, err error) (*http.Response, string) {
		t.Helper()
		return readResponse(t, resp, err)
	}
}

func readResponse(t *testing.T, resp *http.Response, err error) (*http.Response, string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

func TestImagesOverTransports(t *testing.T) {
	t.Parallel()
	for _, tcp := range []bool{false, true} {
		t.Run(map[bool]string{false: "in-process", true: "tcp"}[tcp], func(t *testing.T) {
			ctx := context.Background()
			admin, reader, _ := pluginServerOver(t, tcp)
			if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
				t.Fatal(err)
			}
			srcs, _ := reader.Sources(ctx)
			page := must[api.BrowsePage](t)(reader.Browse(ctx, srcs[0].ID, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
			cover := page.Manga[0].Cover
			if !strings.HasPrefix(cover, fmt.Sprintf("/api/v1/manga/%d/cover?v=", page.Manga[0].ID)) {
				t.Fatalf("cover path %q", cover)
			}
			resp, body := readAll(t)(reader.Open(ctx, cover, ""))
			if resp.StatusCode != http.StatusOK || body != "\x89PNG\r\n\x1a\ncover.png" || resp.Header.Get("Content-Type") != "image/png" ||
				resp.Header.Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("cover: %d %q %v", resp.StatusCode, body, resp.Header)
			}

			d := must[api.MangaDetail](t)(reader.RefreshManga(ctx, page.Manga[0].ID))
			pages := must[[]api.Page](t)(reader.Pages(ctx, d.Chapters[0].ID))
			resp, body = readAll(t)(reader.Open(ctx, pages[0].URL, ""))
			etag := resp.Header.Get("ETag")
			if resp.StatusCode != http.StatusOK || body != "\x89PNG\r\n\x1a\n1.png" || etag == "" {
				t.Fatalf("page: %d %q %v", resp.StatusCode, body, resp.Header)
			}
			if resp, body := readAll(t)(reader.Open(ctx, pages[0].URL, etag)); resp.StatusCode != http.StatusNotModified || body != "" {
				t.Fatalf("revalidation: %d %q", resp.StatusCode, body)
			}
			if d := must[api.MangaDetail](t)(reader.Manga(ctx, d.Manga.ID)); d.Chapters[0].PageCount != 1 {
				t.Fatalf("page count %d", d.Chapters[0].PageCount)
			}
			if _, err := reader.Open(ctx, fmt.Sprintf("/api/v1/chapters/%d/pages/5", d.Chapters[0].ID), ""); !client.IsCode(err, api.CodeNotFound) {
				t.Fatalf("missing page: %v", err)
			}
			if _, err := reader.Open(ctx, "https://img.fiction.test/img/1.png", ""); err == nil {
				t.Fatal("opened an absolute URL")
			}
		})
	}
}

func TestDownloadsOverAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	admin, reader, _, _ := pluginHandlerLogging(t, false, dir, nil)
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs, _ := reader.Sources(ctx)
	page := must[api.BrowsePage](t)(reader.Browse(ctx, srcs[0].ID, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
	d := must[api.MangaDetail](t)(reader.RefreshManga(ctx, page.Manga[0].ID))
	ch := d.Chapters[0].ID

	evCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := must[<-chan api.Event](t)(admin.Events(evCtx)) // another user sees shared downloads
	queued := must[api.DownloadEnqueued](t)(reader.QueueDownloads(ctx, false, ch))
	if queued.Queued != 1 || len(queued.Tasks) != 1 || queued.Tasks[0].ChapterID != ch || queued.Tasks[0].TaskID == "" {
		t.Fatalf("enqueue = %+v", queued)
	}
	if _, err := reader.EnqueueDownloads(ctx, 999_999); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("unknown chapter: %v", err)
	}
	if n, err := reader.EnqueueDownloads(ctx); err != nil || n != 0 {
		t.Fatalf("empty batch: %d, %v", n, err)
	}
	for done := false; !done; {
		select {
		case ev := <-events:
			done = ev.Type == api.EventDownload && ev.Download.ChapterID == ch && ev.Download.State == api.DownloadDone
		case <-time.After(10 * time.Second):
			t.Fatal("no done event")
		}
	}
	if q := must[[]api.Download](t)(reader.Downloads(ctx)); len(q) != 0 {
		t.Fatalf("queue = %+v", q)
	}
	if info := must[api.ServerInfo](t)(reader.Info(ctx)); info.APILevel < 31 {
		t.Fatalf("completed download pages require API level 31, got %d", info.APILevel)
	}
	saved := must[api.CompletedDownloadPage](t)(admin.CompletedDownloads(ctx, "", 200))
	if len(saved.Items) != 1 || saved.Next != "" {
		t.Fatalf("completed downloads = %+v", saved)
	}
	item, chapter := saved.Items[0], d.Chapters[0]
	if item.TaskID != queued.Tasks[0].TaskID || item.ChapterID != ch || item.MangaID != d.Manga.ID || item.SourceID != d.Manga.SourceID ||
		item.MangaTitle != d.Manga.Title || item.Cover == "" || item.Cover != d.Manga.Cover ||
		item.ChapterName != chapter.Name || item.Number != chapter.Number || item.Scanlator != chapter.Scanlator ||
		item.SourceOrder != chapter.SourceOrder || !item.FetchedAt.Equal(chapter.FetchedAt) ||
		item.CompletedAt.IsZero() || item.Pages != 1 || item.Size <= 0 || item.Missing || item.Retained {
		t.Fatalf("completed download = %+v, manga = %+v", item, d)
	}
	if _, err := reader.CompletedDownloads(ctx, "bad&limit=1", 200); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("invalid cursor: %v", err)
	}
	if _, err := reader.CompletedDownloads(ctx, "", 501); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("excessive limit: %v", err)
	}
	if n := must[int](t)(reader.EnqueueKeptDownloads(ctx, ch)); n != 0 {
		t.Fatalf("promotion queued %d new downloads", n)
	}
	if err := admin.UninstallPlugin(ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	saved = must[api.CompletedDownloadPage](t)(reader.CompletedDownloads(ctx, "", 0))
	if len(saved.Items) != 1 || !saved.Items[0].Retained || saved.Items[0].ChapterID != ch {
		t.Fatalf("retained after plugin removal = %+v", saved)
	}
	if d := must[api.MangaDetail](t)(reader.Manga(ctx, d.Manga.ID)); !d.Chapters[0].Downloaded {
		t.Fatal("chapter not downloaded")
	}
	pages := must[[]api.Page](t)(reader.Pages(ctx, saved.Items[0].ChapterID))
	if len(pages) != item.Pages || pages[0].URL != fmt.Sprintf("/api/v1/chapters/%d/pages/0", ch) {
		t.Fatalf("downloaded pages = %+v", pages)
	}
	if _, body := readAll(t)(reader.Open(ctx, pages[0].URL, "")); body != "\x89PNG\r\n\x1a\n1.png" {
		t.Fatalf("downloaded page %q", body)
	}
	// Model opaque IDs and a pre-receipt row with the plugin gone.
	db := must[*sql.DB](t)(sql.Open("sqlite", filepath.Join(dir, "shiki.db")))
	defer db.Close()
	for _, id := range []string{"a+/b&taskId=x?#%", ""} {
		if _, err := db.ExecContext(ctx, "UPDATE download SET task_id = ? WHERE chapter_id = ?", id, ch); err != nil {
			t.Fatal(err)
		}
		task := api.DownloadTask{ChapterID: ch, TaskID: id}
		saved := must[[]api.Page](t)(reader.CompletedDownloadPages(ctx, task))
		if len(saved) != 1 || !strings.Contains(saved[0].URL, "taskId="+url.QueryEscape(id)) {
			t.Fatalf("task %q pages = %+v", id, saved)
		}
		resp, body := readAll(t)(admin.Open(ctx, saved[0].URL, ""))
		if body != "\x89PNG\r\n\x1a\n1.png" || resp.Header.Get("Cache-Control") != "private, no-store" || resp.Header.Get("ETag") == "" {
			t.Fatalf("task %q image = %q, %v", id, body, resp.Header)
		}
		if _, err := reader.CompletedDownloadPages(ctx, queued.Tasks[0]); !client.IsCode(err, api.CodeDownloadChanged) {
			t.Fatalf("wrong task ID: %v", err)
		}
	}
	if _, err := reader.DeleteDownloads(ctx, ch); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("reader deleted a download: %v", err)
	}
	if err := reader.CancelDownloads(ctx, ch); err != nil {
		t.Fatal(err)
	}
	gone, err := admin.DeleteDownloads(ctx, ch, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	if want := []api.MangaDownloads{{ID: d.Manga.ID, ChapterIDs: []int64{ch}}}; !reflect.DeepEqual(gone, want) {
		t.Fatalf("delete answered %+v, want %+v", gone, want)
	}
	if d := must[api.MangaDetail](t)(reader.Manga(ctx, d.Manga.ID)); d.Chapters[0].Downloaded {
		t.Fatal("deleted download still marked")
	}
	if saved := must[api.CompletedDownloadPage](t)(reader.CompletedDownloads(ctx, "", 0)); saved.Items == nil || len(saved.Items) != 0 || saved.Next != "" {
		t.Fatalf("after deletion = %+v", saved)
	}
}

func TestDeleteOnlyConfirmedDownload(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	admin, reader, _ := pluginServerOver(t, false)
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	sources := must[[]api.Source](t)(reader.Sources(ctx))
	page := must[api.BrowsePage](t)(reader.Browse(ctx, sources[0].ID, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
	d := must[api.MangaDetail](t)(reader.RefreshManga(ctx, page.Manga[0].ID))
	ch := d.Chapters[0].ID
	events := must[<-chan api.Event](t)(admin.Events(ctx))
	enqueue := func() api.DownloadTask {
		t.Helper()
		r := must[api.DownloadEnqueued](t)(reader.QueueDownloads(ctx, true, ch))
		if len(r.Tasks) != 1 || r.Tasks[0].TaskID == "" {
			t.Fatalf("enqueue = %+v", r)
		}
		return r.Tasks[0]
	}
	wait := func() {
		t.Helper()
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					t.Fatal("stream closed before completion")
				}
				if ev.Type == api.EventDownload && ev.Download.ChapterID == ch && ev.Download.State == api.DownloadDone {
					return
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	read := func() api.CompletedDownload {
		t.Helper()
		p := must[api.CompletedDownloadPage](t)(admin.CompletedDownloads(ctx, "", 1))
		if len(p.Items) != 1 || p.Items[0].Unavailable {
			t.Fatalf("expected one available file: %+v", p)
		}
		return p.Items[0]
	}
	if info := must[api.ServerInfo](t)(reader.Info(ctx)); info.APILevel < 30 {
		t.Fatalf("conditional deletion requires API level 30, got %d", info.APILevel)
	}
	if _, err := admin.DeleteCompletedDownload(ctx, api.DownloadTask{}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("empty task: %v", err)
	}
	first := enqueue()
	wait()
	pages := must[[]api.Page](t)(reader.CompletedDownloadPages(ctx, first))
	if len(pages) != 1 {
		t.Fatalf("confirmed pages = %+v", pages)
	}
	resp, _ := readAll(t)(reader.Open(ctx, pages[0].URL, ""))
	ordinary := must[[]api.Page](t)(reader.Pages(ctx, ch))
	staleRead := func() {
		t.Helper()
		if _, err := reader.CompletedDownloadPages(ctx, first); !client.IsCode(err, api.CodeDownloadChanged) {
			t.Fatalf("listed a removed download: %v", err)
		}
		if _, err := reader.Open(ctx, pages[0].URL, resp.Header.Get("ETag")); !client.IsCode(err, api.CodeDownloadChanged) {
			t.Fatalf("opened a removed download: %v", err)
		}
	}
	if _, err := reader.DeleteCompletedDownload(ctx, first); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("non-admin deletion: %v", err)
	}
	if err := admin.SetDownloadsPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.DeleteDownloads(ctx, ch); err != nil {
		t.Fatal(err)
	}
	// Ordinary reading still works and warms the cache. Neither that cache
	// nor the replacement (even with the same ETag) can satisfy the old URL.
	if _, body := readAll(t)(reader.Open(ctx, ordinary[0].URL, "")); body != "\x89PNG\r\n\x1a\n1.png" {
		t.Fatalf("ordinary page after removal = %q", body)
	}
	staleRead()
	second := enqueue()
	staleRead()
	if first == second {
		t.Fatal("requeue reused the first task")
	}
	for _, stale := range []api.DownloadTask{first, second} {
		if _, err := admin.DeleteCompletedDownload(ctx, stale); !client.IsCode(err, api.CodeConflict) {
			t.Fatalf("deleted a queued replacement: %v", err)
		}
	}
	if q := must[[]api.Download](t)(reader.Downloads(ctx)); len(q) != 1 || q[0].TaskID != second.TaskID {
		t.Fatalf("lost replacement: %+v", q)
	}
	if err := admin.SetDownloadsPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	wait()
	staleRead()
	replacement := must[[]api.Page](t)(reader.CompletedDownloadPages(ctx, second))
	if _, body := readAll(t)(reader.Open(ctx, replacement[0].URL, "")); body != "\x89PNG\r\n\x1a\n1.png" {
		t.Fatalf("replacement page = %q", body)
	}
	if _, err := admin.DeleteCompletedDownload(ctx, first); !client.IsCode(err, api.CodeConflict) {
		t.Fatalf("stale confirmation after replacement: %v", err)
	}
	if got := read(); got.TaskID != second.TaskID {
		t.Fatalf("wrong file retained: %+v", got)
	}
	gone := must[[]api.MangaDownloads](t)(admin.DeleteCompletedDownload(ctx, second))
	if want := []api.MangaDownloads{{ID: d.Manga.ID, ChapterIDs: []int64{ch}}}; !reflect.DeepEqual(gone, want) {
		t.Fatalf("deleted = %+v, want %+v", gone, want)
	}
	if _, err := admin.DeleteCompletedDownload(ctx, second); !client.IsCode(err, api.CodeConflict) {
		t.Fatalf("replayed confirmation: %v", err)
	}
}

// TestDeleteAfterReadOverAPI: finishing a chapter in a reader deletes its
// download once every follower of the manga wants read downloads deleted
// and has read it; marking chapters read by hand deletes nothing.
func TestDeleteAfterReadOverAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin, reader, _ := pluginServerOver(t, false)
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs, _ := reader.Sources(ctx)
	page := must[api.BrowsePage](t)(reader.Browse(ctx, srcs[0].ID, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
	d := must[api.MangaDetail](t)(reader.RefreshManga(ctx, page.Manga[0].ID))
	manga, ch := d.Manga.ID, d.Chapters[0].ID
	for _, c := range []*client.Client{admin, reader} {
		if err := c.AddToLibrary(ctx, manga); err != nil {
			t.Fatal(err)
		}
	}
	if s := must[api.UserSettings](t)(reader.UpdateSettings(ctx, api.UserSettingsPatch{DeleteAfterRead: ptr(true)})); !s.DeleteAfterRead {
		t.Fatalf("settings = %+v", s)
	}
	if _, err := reader.EnqueueDownloads(ctx, ch); err != nil {
		t.Fatal(err)
	}
	downloaded := func() bool {
		return must[api.MangaDetail](t)(reader.Manga(ctx, manga)).Chapters[0].Downloaded
	}
	for deadline := time.Now().Add(10 * time.Second); !downloaded(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the chapter never downloaded")
		}
	}
	at := time.Now().UTC()
	finish := func(c *client.Client) {
		t.Helper()
		if _, err := c.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{ch}, Read: ptr(true), ReadAt: &at}); err != nil {
			t.Fatal(err)
		}
	}
	mark := func(c *client.Client) {
		t.Helper()
		if _, err := c.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{ch}, Read: ptr(true)}); err != nil {
			t.Fatal(err)
		}
	}

	finish(reader)
	if !downloaded() {
		t.Fatal("deleted though the admin follows the manga and keeps downloads")
	}
	must[api.UserSettings](t)(admin.UpdateSettings(ctx, api.UserSettingsPatch{DeleteAfterRead: ptr(true)}))
	mark(admin)
	if !downloaded() {
		t.Fatal("marking read by hand deleted the download")
	}
	evCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := must[<-chan api.Event](t)(admin.Events(evCtx))
	finish(reader)
	if downloaded() {
		t.Fatal("both followers read it and want it deleted, yet it stayed")
	}
	for {
		select {
		case ev := <-events:
			if ev.Type == api.EventManga && ev.Changed != nil && slices.Contains(ev.Changed.MangaIDs, manga) {
				return
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the other follower was not told the manga changed")
		}
	}
}

func TestLibraryUpdateOverAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin, reader, _ := pluginServerOver(t, false)
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs, _ := reader.Sources(ctx)
	page := must[api.BrowsePage](t)(reader.Browse(ctx, srcs[0].ID, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
	if err := reader.AddToLibrary(ctx, page.Manga[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.UpdateLibrary(ctx, api.LibraryUpdateRequest{CategoryID: ptr[int64](42)}); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("unknown category: %v", err)
	}
	if st := must[api.LibraryUpdateStatus](t)(reader.LibraryUpdateStatus(ctx)); st.LastUpdatedAt != nil || len(st.Running) != 0 {
		t.Fatalf("status before any update = %+v", st)
	}
	before := time.Now()
	j := waitJob(t, reader, must[api.Job](t)(reader.UpdateLibrary(ctx, api.LibraryUpdateRequest{})))
	var res api.LibraryUpdateResult
	if err := json.Unmarshal(j.Result, &res); err != nil || j.State != api.JobSucceeded || res.Refreshed != 1 || res.NewChapters != 0 || j.Kind != "library.update" {
		t.Fatalf("job = %+v, %+v, %v", j, res, err)
	}
	if j.Shared || j.StartedAt.Before(before.Add(-time.Second)) || j.FinishedAt == nil || j.FinishedAt.Before(j.StartedAt) {
		t.Fatalf("job times = %+v", j)
	}
	st := must[api.LibraryUpdateStatus](t)(reader.LibraryUpdateStatus(ctx))
	if st.LastUpdatedAt == nil || st.LastUpdatedAt.Before(j.StartedAt.Truncate(time.Millisecond)) || len(st.Running) != 0 {
		t.Fatalf("status after the update = %+v", st)
	}
	// Each user's library has its own time.
	if st := must[api.LibraryUpdateStatus](t)(admin.LibraryUpdateStatus(ctx)); st.LastUpdatedAt != nil {
		t.Fatalf("another user's status = %+v", st)
	}
	if d := must[api.MangaDetail](t)(reader.Manga(ctx, page.Manga[0].ID)); len(d.Chapters) != 2 {
		t.Fatalf("chapters after update: %d", len(d.Chapters))
	}
	// The first chapter list of a manga is not news.
	if u := must[api.UpdatesPage](t)(reader.Updates(ctx, "", 10)); len(u.Entries) != 0 || u.Next != "" {
		t.Fatalf("updates = %+v", u)
	}
	if _, err := reader.Updates(ctx, "bad", 10); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("bad cursor: %v", err)
	}

	update := func(req api.LibraryUpdateRequest) api.LibraryUpdateResult {
		t.Helper()
		j := waitJob(t, reader, must[api.Job](t)(reader.UpdateLibrary(ctx, req)))
		var res api.LibraryUpdateResult
		if err := json.Unmarshal(j.Result, &res); err != nil || j.State != api.JobSucceeded {
			t.Fatalf("job = %+v, %v", j, err)
		}
		return res
	}
	// Now it is a completed series with chapters, none read, which Mihon's
	// defaults skip.
	if res := update(api.LibraryUpdateRequest{}); res.Refreshed != 0 || res.Skipped != 1 {
		t.Fatalf("with default skips: %+v", res)
	}
	must[api.UserSettings](t)(reader.UpdateSettings(ctx, api.UserSettingsPatch{UpdateSkipCompleted: ptr(false), UpdateSkipUnread: ptr(false), UpdateSkipUnstarted: ptr(false)}))
	if res := update(api.LibraryUpdateRequest{}); res.Refreshed != 1 || res.Skipped != 0 {
		t.Fatalf("without skips: %+v", res)
	}
	// An excluded category keeps it out of whole-library updates, but not
	// out of an update of that category.
	cat := must[api.Category](t)(reader.CreateCategory(ctx, "Paused"))
	must[api.Category](t)(reader.UpdateCategory(ctx, cat.ID, api.CategoryPatch{IncludeInUpdate: ptr("exclude")}))
	if err := reader.SetMangaCategories(ctx, page.Manga[0].ID, []int64{cat.ID}); err != nil {
		t.Fatal(err)
	}
	if res := update(api.LibraryUpdateRequest{}); res.Refreshed != 0 || res.Skipped != 0 {
		t.Fatalf("excluded: %+v", res)
	}
	last := must[api.LibraryUpdateStatus](t)(reader.LibraryUpdateStatus(ctx)).LastUpdatedAt
	if res := update(api.LibraryUpdateRequest{CategoryID: &cat.ID}); res.Refreshed != 1 {
		t.Fatalf("the excluded category itself: %+v", res)
	}
	// Updating one category does not check the whole library.
	if st := must[api.LibraryUpdateStatus](t)(reader.LibraryUpdateStatus(ctx)); !st.LastUpdatedAt.Equal(*last) {
		t.Fatalf("a category update moved the library's time from %v to %v", last, st.LastUpdatedAt)
	}
}

func waitJob(t *testing.T, c *client.Client, j api.Job) api.Job {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); j.State == api.JobRunning; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("job %s did not finish", j.Kind)
		}
		j = must[api.Job](t)(c.Job(context.Background(), j.ID))
	}
	return j
}

// TestMigrateOverAPI moves an imported manga whose source has no plugin
// onto the same series of an installed source.
func TestMigrateOverAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin, reader, _ := pluginServerOver(t, false)
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, reader, must[api.Job](t)(reader.ImportBackup(ctx, fictionalBackup(t)))); j.State != api.JobSucceeded {
		t.Fatalf("import = %+v", j)
	}
	lib := must[api.Library](t)(reader.Library(ctx))
	var old int64
	for _, e := range lib.Entries {
		if e.Manga.Title == "甲" {
			old = e.Manga.ID
		}
	}
	srcs, _ := reader.Sources(ctx)
	var fiction int64
	for _, s := range srcs {
		if s.Available {
			fiction = s.ID
		}
	}
	page := must[api.BrowsePage](t)(reader.Browse(ctx, fiction, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
	target := page.Manga[0].ID

	evCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := must[<-chan api.Event](t)(reader.Events(evCtx))
	res, err := reader.Migrate(ctx, old, api.MigrateRequest{TargetID: target, RemoveOld: true})
	if err != nil || res.Matched != 1 || res.MarkedRead != 0 || res.Unmatched != 0 || res.TargetID != target {
		t.Fatalf("migrate = %+v, %v", res, err)
	}
	// The target's refresh reaches nobody: no one followed it yet.
	for _, want := range []api.Event{
		{Type: api.EventLibrary, Changed: &api.Changed{MangaIDs: []int64{old, target}}},
		{Type: api.EventManga, Changed: &api.Changed{MangaIDs: []int64{old, target}}},
		{Type: api.EventMeta, Changed: &api.Changed{}},
	} {
		if ev := nextChange(t, events); ev.Type != want.Type || !slices.Equal(ev.Changed.MangaIDs, want.Changed.MangaIDs) {
			t.Fatalf("event %s %+v, want %s %+v", ev.Type, ev.Changed, want.Type, want.Changed)
		}
	}
	d := must[api.MangaDetail](t)(reader.Manga(ctx, target))
	for _, c := range d.Chapters {
		if c.State.Read != (c.Number == 1) {
			t.Fatalf("chapter %v read = %v", c.Number, c.State.Read)
		}
	}
	if !d.InLibrary || len(d.Categories) != 1 {
		t.Fatalf("target in library %v, categories %v", d.InLibrary, d.Categories)
	}
	if d := must[api.MangaDetail](t)(reader.Manga(ctx, old)); d.InLibrary || !d.Chapters[len(d.Chapters)-1].State.Read {
		t.Fatalf("old manga: in library %v", d.InLibrary)
	}
	if _, err := reader.Migrate(ctx, old, api.MigrateRequest{TargetID: old}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("migrate to itself: %v", err)
	}
	// Refreshing the target needs its plugin: an imported manga cannot be one.
	if _, err := reader.Migrate(ctx, target, api.MigrateRequest{TargetID: old}); !client.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("migrate to a manga no plugin serves: %v", err)
	}
}

// TestScheduledUpdateIsShared: the scheduled update is a job every user
// sees, and counts as an update of every user's library.
func TestScheduledUpdateIsShared(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin, reader, _, h := pluginHandler(t, false)
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs, _ := reader.Sources(ctx)
	page := must[api.BrowsePage](t)(reader.Browse(ctx, srcs[0].ID, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
	if err := reader.AddToLibrary(ctx, page.Manga[0].ID); err != nil {
		t.Fatal(err)
	}
	evCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := must[<-chan api.Event](t)(admin.Events(evCtx)) // admin follows nothing, yet sees it
	readerEvents := must[<-chan api.Event](t)(reader.Events(evCtx))
	type ran struct {
		rep sources.UpdateReport
		err error
	}
	done := make(chan ran, 1)
	go func() {
		rep, err := h.UpdateEveryLibrary(ctx, []model.MangaID{model.MangaID(page.Manga[0].ID)})
		done <- ran{rep, err}
	}()
	var end api.Job
	for end.State == "" || end.State == api.JobRunning {
		select {
		case ev := <-events:
			if ev.Type == api.EventJob {
				end = *ev.Job
			}
			if ev.Changed != nil { // the manga is the reader's business
				t.Fatalf("admin told of a change: %s %+v", ev.Type, ev.Changed)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no end of the shared job")
		}
	}
	var res api.LibraryUpdateResult
	if err := json.Unmarshal(end.Result, &res); err != nil || end.State != api.JobSucceeded || !end.Shared ||
		end.Kind != "library.update" || res.Refreshed != 1 || res.Failed == nil || len(res.Failed) != res.FailedCount {
		t.Fatalf("shared job = %+v, %+v, %v", end, res, err)
	}
	if r := <-done; r.err != nil || r.rep.Refreshed != 1 {
		t.Fatalf("run = %+v", r)
	}
	if j := must[api.Job](t)(reader.Job(ctx, end.ID)); !j.Shared || j.State != api.JobSucceeded {
		t.Fatalf("reader's view = %+v", j)
	}
	// The refresh brought the manga's details and chapters: its follower hears.
	if ev := nextChange(t, readerEvents); ev.Type != api.EventManga || !slices.Equal(ev.Changed.MangaIDs, []int64{page.Manga[0].ID}) {
		t.Fatalf("reader's change event %s %+v", ev.Type, ev.Changed)
	}
	for _, c := range []*client.Client{admin, reader} {
		if st := must[api.LibraryUpdateStatus](t)(c.LibraryUpdateStatus(ctx)); st.LastUpdatedAt == nil || st.LastUpdatedAt.After(*end.FinishedAt) {
			t.Fatalf("status = %+v", st)
		}
	}
}

// TestDownloaderOverAPI: any user pauses the shared queue, every user
// hears of it, and the queue can be reordered.
func TestDownloaderOverAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin, reader, _ := pluginServerOver(t, false)
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs, _ := reader.Sources(ctx)
	page := must[api.BrowsePage](t)(reader.Browse(ctx, srcs[0].ID, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
	d := must[api.MangaDetail](t)(reader.RefreshManga(ctx, page.Manga[0].ID))
	if st := must[api.Downloader](t)(reader.Downloader(ctx)); st.Paused {
		t.Fatal("paused from the start")
	}
	evCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := must[<-chan api.Event](t)(admin.Events(evCtx))
	if err := reader.SetDownloadsPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	for paused := false; !paused; {
		select {
		case ev := <-events:
			paused = ev.Type == api.EventDownloader && ev.Downloader.Paused
		case <-time.After(10 * time.Second):
			t.Fatal("no downloader event")
		}
	}
	if st := must[api.Downloader](t)(admin.Downloader(ctx)); !st.Paused {
		t.Fatal("another user sees it running")
	}
	first, second := d.Chapters[0].ID, d.Chapters[1].ID
	if _, err := reader.EnqueueDownloads(ctx, first, second); err != nil {
		t.Fatal(err)
	}
	if err := reader.MoveDownload(ctx, second, 0); err != nil {
		t.Fatal(err)
	}
	if q := must[[]api.Download](t)(reader.Downloads(ctx)); len(q) != 2 || q[0].ChapterID != second || q[0].State != api.DownloadQueued {
		t.Fatalf("queue = %+v", q)
	}
	if err := reader.MoveDownload(ctx, 999_999, 0); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("moving what is not queued: %v", err)
	}
	if err := admin.SetDownloadsPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	waitFor := func(ok func() bool) {
		for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("queue not done after resuming")
			}
		}
	}
	waitFor(func() bool { return len(must[[]api.Download](t)(reader.Downloads(ctx))) == 0 })
}

// TestSourceLogin logs the fiction source in to the fake site. Only the
// token the site answers with is kept: the password, and its MD5 the site
// takes in its place, appear nowhere on disk, in the log or in replies,
// whether the login works or not.
func TestSourceLogin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	var logged bytes.Buffer
	var logMu sync.Mutex
	log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return logged.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug}))
	admin, reader, _, _ := pluginHandlerLogging(t, true, dir, log)
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs := must[[]api.Source](t)(admin.Sources(ctx))
	if len(srcs) != 1 || len(srcs[0].Login) != 2 || srcs[0].Login[1].Key != "password" || srcs[0].Login[1].Type != "secret" {
		t.Fatalf("login form = %+v", srcs)
	}
	src := srcs[0].ID
	wrong := "fictional-wrong-2"
	secrets := func(pass string) []string {
		sum := md5.Sum([]byte(pass))
		return []string{pass, hex.EncodeToString(sum[:])}
	}

	if err := reader.SourceLogin(ctx, src, map[string]string{"user": fictionUser, "password": fictionPassword}); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("a user logs a source in: %v", err)
	}
	if err := admin.SourceLogin(ctx, src, map[string]string{"user": fictionUser, "pin": "1"}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("unknown field: %v", err)
	}
	if err := admin.SourceLogin(ctx, src, map[string]string{"user": fictionUser, "password": strings.Repeat("x", 4097)}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("overlong password: %v", err)
	}
	err := admin.SourceLogin(ctx, src, map[string]string{"user": fictionUser, "password": wrong})
	if !client.IsCode(err, api.CodeUpstream) || !strings.Contains(err.Error(), "用户名或密码错误") {
		t.Fatalf("wrong password: %v", err)
	}
	for _, v := range secrets(wrong) {
		if strings.Contains(err.Error(), v) {
			t.Fatal("the refusal repeats the password")
		}
	}
	if set := must[[]api.Setting](t)(admin.SourceSettings(ctx, src)); set[1].Key != "token" || set[1].Set {
		t.Fatalf("a refused login stored %+v", set[1])
	}

	// The form's user name defaults to the account the site takes.
	if err := admin.SourceLogin(ctx, src, map[string]string{"password": fictionPassword}); err != nil {
		t.Fatal(err)
	}
	if set := must[[]api.Setting](t)(admin.SourceSettings(ctx, src)); !set[1].Set || set[1].Value != "" {
		t.Fatalf("token after login = %+v", set[1])
	}

	var disk []byte
	for _, f := range []string{"shiki.db", "shiki.db-wal"} {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		disk = append(disk, b...)
	}
	if !bytes.Contains(disk, []byte(fictionToken)) {
		t.Fatal("the token is not on disk, so the search for the password proves nothing")
	}
	logMu.Lock()
	text := logged.String()
	logMu.Unlock()
	for _, v := range append(secrets(fictionPassword), secrets(wrong)...) {
		if bytes.Contains(disk, []byte(v)) {
			t.Errorf("%d-byte secret stored on disk", len(v))
		}
		if strings.Contains(text, v) {
			t.Errorf("%d-byte secret in the log", len(v))
		}
	}

	// Logging out is clearing the token.
	if err := admin.SetSourceSettings(ctx, src, map[string]*string{"token": nil}); err != nil {
		t.Fatal(err)
	}
	if set := must[[]api.Setting](t)(admin.SourceSettings(ctx, src)); set[1].Set {
		t.Fatal("token kept after logging out")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestSourceContentRatings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	admin, reader, _ := pluginServer(t)
	if info := must[api.ServerInfo](t)(reader.Info(ctx)); info.APILevel < 9 {
		t.Fatalf("level %d", info.APILevel)
	}
	var adult []int64
	for i, tc := range []struct{ rating, warning, want string }{
		{"", "", api.RatingSafe}, {"", "true", api.RatingMixed}, {"other", "true", api.RatingMixed},
		{api.RatingMixed, "", api.RatingMixed}, {api.RatingAdult, "", api.RatingAdult},
	} {
		key := fmt.Sprintf("fiction%d", i)
		mod := plugintest.ManifestStub(fmt.Sprintf(`{"abi":1,"id":%q,"version":"1.0.0","sources":[{"key":%q,"name":"Fiction","lang":"zh","contentRating":%q,"nsfw":%v}]}`,
			key, key, tc.rating, tc.warning == "true"))
		inst := must[api.InstallResult](t)(admin.UploadPlugin(ctx, mod))
		ps := inst.Plugin.Sources[0]
		if ps.ContentRating != tc.want || ps.NSFW != (tc.want != api.RatingSafe) {
			t.Fatalf("%s: %+v", key, ps)
		}
		srcs := must[[]api.Source](t)(reader.Sources(ctx))
		n := slices.IndexFunc(srcs, func(s api.Source) bool { return s.Key == key })
		if n < 0 || srcs[n].ContentRating != tc.want || srcs[n].NSFW != ps.NSFW {
			t.Fatalf("%s: %+v", key, srcs)
		}
		id := srcs[n].ID
		if tc.want == api.RatingAdult {
			adult = append(adult, id)
		}
		if err := admin.UninstallPlugin(ctx, key); err != nil {
			t.Fatal(err)
		}
		marks := must[api.WorkMarks](t)(reader.WorkMarks(ctx))
		if marks.SourceRatings[strconv.FormatInt(id, 10)] != tc.want || !slices.Equal(marks.AdultSources, adult) {
			t.Fatalf("after uninstall %s: %+v", key, marks)
		}
	}
}

// A repository added by URL alone, and its key change as a client sees it
// and accepts it.
func TestRepositoryKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin, reader, _ := pluginServer(t)
	var mu sync.Mutex
	files := map[string][]byte{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b, ok := files[r.URL.Path]
		mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	})
	srv := httptest.NewTLSServer(handler)
	defer srv.Close()
	// publish signs an empty index with a new key and publishes that key.
	publish := func() string {
		pub, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		data, sig, err := sources.SignIndex(priv, sources.Index{Name: "仓库"})
		if err != nil {
			t.Fatal(err)
		}
		key := sources.FormatPublicKey(pub)
		mu.Lock()
		files["/index.json"], files["/index.json.sig"], files["/repo.pub"] = data, sig, []byte(key+"\n")
		mu.Unlock()
		return key
	}
	first := publish()

	plain := httptest.NewServer(handler)
	defer plain.Close()
	if _, err := admin.AddRepo(ctx, plain.URL+"/index.json", ""); !client.IsCode(err, api.CodeNoPublicKey) {
		t.Fatalf("add over http without a key: %v", err)
	}
	repo := must[api.Repo](t)(admin.AddRepo(ctx, srv.URL+"/index.json", ""))
	if repo.PublicKey != first || !strings.HasPrefix(repo.Fingerprint, "SHA256:") {
		t.Fatalf("repo = %+v", repo)
	}

	second := publish()
	_, err := admin.RefreshRepo(ctx, repo.ID)
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Code != api.CodeKeyChanged || ce.Status != http.StatusConflict || ce.KeyChange == nil {
		t.Fatalf("refresh after rotation: %v", err)
	}
	change := *ce.KeyChange
	if change.RepoID != repo.ID || change.PublicKey != first || change.NewPublicKey != second ||
		change.Fingerprint != repo.Fingerprint || change.NewFingerprint == repo.Fingerprint {
		t.Fatalf("key change = %+v", change)
	}
	if _, err := reader.SetRepoKey(ctx, repo.ID, second, first); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("user replaces the key: %v", err)
	}
	got := must[api.Repo](t)(admin.SetRepoKey(ctx, repo.ID, change.NewPublicKey, change.PublicKey))
	if got.PublicKey != second || got.Fingerprint != change.NewFingerprint {
		t.Fatalf("after accepting = %+v", got)
	}
}
