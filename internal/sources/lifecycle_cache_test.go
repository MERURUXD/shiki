package sources_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

type lifecycleSite struct {
	mu       sync.Mutex
	headers  map[string]http.Header
	v1Lists  atomic.Int32
	v2Lists  atomic.Int32
	imgCount atomic.Int32
	// onList, if set, runs once while v1 answers a browse listing.
	onList atomic.Pointer[func()]
	// onDetail, if set, runs once while a manga's details are fetched.
	onDetail atomic.Pointer[func()]
	// onV2Refresh, if set, runs on every api-v2.fiction.test manga detail or
	// chapter request.
	onV2Refresh atomic.Pointer[func(path string)]
	// onImage, if set, runs once before a page image is answered.
	onImage atomic.Pointer[func()]
	// onCover, if set, handles cover.png requests instead of the default response.
	onCover atomic.Pointer[func(w http.ResponseWriter, r *http.Request)]
}

func (s *lifecycleSite) handler() http.Handler {
	mux := http.NewServeMux()
	for _, host := range []string{"api.fiction.test", "api-v2.fiction.test"} {
		mux.HandleFunc("GET "+host+"/list", func(w http.ResponseWriter, r *http.Request) {
			if host == "api.fiction.test" {
				if fn := s.onList.Swap(nil); fn != nil {
					(*fn)()
				}
			}
			fmt.Fprint(w, `{"items":[{"id":"1","title":"甲","cover":"https://img.fiction.test/cover.png"}]}`)
		})
		mux.HandleFunc("GET "+host+"/manga/1", func(w http.ResponseWriter, r *http.Request) {
			if host == "api-v2.fiction.test" {
				if fn := s.onV2Refresh.Load(); fn != nil {
					(*fn)(r.URL.Path)
				}
			}
			if fn := s.onDetail.Swap(nil); fn != nil {
				(*fn)()
			}
			fmt.Fprint(w, `{"id":"1","title":"甲","cover":"https://img.fiction.test/cover.png"}`)
		})
		mux.HandleFunc("GET "+host+"/manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
			if host == "api-v2.fiction.test" {
				if fn := s.onV2Refresh.Load(); fn != nil {
					(*fn)(r.URL.Path)
				}
			}
			fmt.Fprint(w, `{"chapters":[{"id":"c1","name":"第1话"}]}`)
		})
	}
	mux.HandleFunc("GET api.fiction.test/chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.v1Lists.Add(1)
		if r.Header.Get("Mirror") == "b" {
			fmt.Fprint(w, `{"images":["https://img.fiction.test/v1-b-p0.png","https://img.fiction.test/v1-b-p1.png","https://img.fiction.test/v1-b-p2.png"]}`)
			return
		}
		fmt.Fprint(w, `{"images":["https://img.fiction.test/v1-a-p0.png","https://img.fiction.test/v1-a-p1.png"]}`)
	})
	mux.HandleFunc("GET api-v2.fiction.test/chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.v2Lists.Add(1)
		fmt.Fprint(w, `{"images":["https://img.fiction.test/v2-p0.png","https://img.fiction.test/v2-p1.png","https://img.fiction.test/v2-p2.png","https://img.fiction.test/v2-p3.png"]}`)
	})
	mux.HandleFunc("GET img.fiction.test/{file}", func(w http.ResponseWriter, r *http.Request) {
		f := r.PathValue("file")
		s.imgCount.Add(1)
		if f == "cover.png" {
			if fn := s.onCover.Load(); fn != nil {
				(*fn)(w, r)
				return
			}
		}
		if fn := s.onImage.Swap(nil); fn != nil {
			(*fn)()
		}
		s.mu.Lock()
		if s.headers == nil {
			s.headers = map[string]http.Header{}
		}
		s.headers[f] = r.Header.Clone()
		s.mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png(f))
	})
	return mux
}

func (s *lifecycleSite) header(file, key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.headers == nil {
		return ""
	}
	return s.headers[file].Get(key)
}

func newLifecycleEnv(t *testing.T, withCache bool) (context.Context, *store.DB, *sources.Manager, *lifecycleSite) {
	t.Helper()
	return newLifecycleEnvWithInstances(t, withCache, 0)
}

func newLifecycleEnvWithInstances(t *testing.T, withCache bool, maxInstances int) (context.Context, *store.DB, *sources.Manager, *lifecycleSite) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
	site := &lifecycleSite{}
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:     plugintest.CacheDir(t),
		SharedCache:  true,
		MaxInstances: maxInstances,
		Transport:    plugintest.Site(t, site.handler()),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })
	var cache *images.Cache
	if withCache {
		cache, err = images.Open(filepath.Join(dir, "cache"), 16<<20)
		if err != nil {
			t.Fatal(err)
		}
	}
	m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: filepath.Join(dir, "plugins"), Images: cache})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return ctx, db, m, site
}

func readPageBody(t *testing.T, im *images.Image) string {
	t.Helper()
	defer im.Close()
	b, err := io.ReadAll(im.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func findSourceID(t *testing.T, ctx context.Context, db *store.DB, key string) model.SourceID {
	t.Helper()
	all, err := db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if s.Key == key {
			return s.ID
		}
	}
	t.Fatalf("source %q not found", key)
	return 0
}

func TestLifecycleCacheInvalidation(t *testing.T) {
	t.Parallel()
	ctx, db, m, site := newLifecycleEnv(t, true)
	v1 := plugintest.Fiction(t, nil)
	v2 := plugintest.Fiction(t, map[string]string{
		"version": "1.1.0",
		"api":     "https://api-v2.fiction.test",
		"hosts":   "api-v2.fiction.test",
	})

	if _, err := m.InstallFile(ctx, v1); err != nil {
		t.Fatal(err)
	}
	src := findSourceID(t, ctx, db, "fiction")
	manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(manga) == 0 {
		t.Fatalf("browse = %+v, %v", manga, err)
	}
	if _, err := m.Refresh(ctx, manga[0].ID); err != nil {
		t.Fatal(err)
	}
	chs, err := db.Chapters(ctx, manga[0].ID)
	if err != nil || len(chs) == 0 {
		t.Fatalf("chapters = %+v, %v", chs, err)
	}
	ch := chs[0].ID

	// Configure non-default preference and populate both m.lists and disk image cache.
	if err := m.SetSettings(ctx, src, map[string]*string{"mirror": ptr("b")}); err != nil {
		t.Fatal(err)
	}
	if n, err := m.PageCount(ctx, ch); err != nil || n != 3 {
		t.Fatalf("PageCount(mirror=b) = %d, %v; want 3", n, err)
	}
	im, err := m.PageImage(ctx, ch, 0)
	if err != nil {
		t.Fatalf("PageImage(mirror=b, 0) = %v", err)
	}
	if got := readPageBody(t, im); got != string(png("v1-b-p0.png")) {
		t.Fatalf("PageImage(mirror=b, 0) body = %q, want %q", got, string(png("v1-b-p0.png")))
	}

	// 1. Uninstall must immediately invalidate m.lists and m.prefHash.
	if err := m.Uninstall(ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	if n, err := m.PageCount(ctx, ch); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("PageCount after uninstall = (%d, %v), want ErrUnavailable", n, err)
	}
	if im, err := m.PageImage(ctx, ch, 0); !errors.Is(err, model.ErrUnavailable) {
		if im != nil {
			im.Close()
		}
		t.Fatalf("PageImage after uninstall = %v, want ErrUnavailable", err)
	}

	// 2. Reinstall clears preferences (source_setting was deleted on uninstall),
	// so prefHash must reset to default ("0") and serve mirror=a pages/images.
	if _, err := m.InstallFile(ctx, v1); err != nil {
		t.Fatal(err)
	}
	if n, err := m.PageCount(ctx, ch); err != nil || n != 2 {
		t.Fatalf("PageCount after reinstall = %d, %v; want 2 (default mirror=a)", n, err)
	}
	im, err = m.PageImage(ctx, ch, 0)
	if err != nil {
		t.Fatalf("PageImage after reinstall = %v", err)
	}
	if got := readPageBody(t, im); got != string(png("v1-a-p0.png")) {
		t.Fatalf("PageImage after reinstall body = %q, want %q", got, string(png("v1-a-p0.png")))
	}
	if got := site.header("v1-a-p0.png", "Referer"); got != "https://api.fiction.test/" {
		t.Fatalf("v1 image Referer = %q, want %q", got, "https://api.fiction.test/")
	}

	// 3. Upgrade must immediately invalidate m.lists so new page list & headers apply.
	if _, err := m.InstallFile(ctx, v2); err != nil {
		t.Fatal(err)
	}
	if n, err := m.PageCount(ctx, ch); err != nil || n != 4 {
		t.Fatalf("PageCount after upgrade = %d, %v; want 4", n, err)
	}
	im, err = m.PageImage(ctx, ch, 2)
	if err != nil {
		t.Fatalf("PageImage(2) after upgrade = %v", err)
	}
	if got := readPageBody(t, im); got != string(png("v2-p2.png")) {
		t.Fatalf("PageImage(2) after upgrade body = %q, want %q", got, string(png("v2-p2.png")))
	}
	if got := site.header("v2-p2.png", "Referer"); got != "https://api-v2.fiction.test/" {
		t.Fatalf("v2 image Referer = %q, want %q", got, "https://api-v2.fiction.test/")
	}
}

func TestLifecycleCacheInvalidationOnSourceRenameAndRelease(t *testing.T) {
	t.Parallel()
	ctx, db, m, site := newLifecycleEnv(t, false)
	v1 := plugintest.Fiction(t, map[string]string{
		"version":   "1.0.0",
		"sourceKey": "fiction",
		"mihonIDs":  "42",
	})
	v2Rename := plugintest.Fiction(t, map[string]string{
		"version":   "1.1.0",
		"sourceKey": "renamed",
		"mihonIDs":  "42",
		"api":       "https://api-v2.fiction.test",
		"hosts":     "api-v2.fiction.test",
	})
	v3Release := plugintest.Fiction(t, map[string]string{
		"version":   "1.2.0",
		"sourceKey": "other",
		"api":       "https://api-v2.fiction.test",
		"hosts":     "api-v2.fiction.test",
	})

	if _, err := m.InstallFile(ctx, v1); err != nil {
		t.Fatal(err)
	}
	src := findSourceID(t, ctx, db, "fiction")
	manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(manga) == 0 {
		t.Fatalf("browse = %+v, %v", manga, err)
	}
	if _, err := m.Refresh(ctx, manga[0].ID); err != nil {
		t.Fatal(err)
	}
	chs, err := db.Chapters(ctx, manga[0].ID)
	if err != nil || len(chs) == 0 {
		t.Fatalf("chapters = %+v, %v", chs, err)
	}
	ch := chs[0].ID

	// Populate page list cache under the original source ID.
	if n, err := m.PageCount(ctx, ch); err != nil || n != 2 {
		t.Fatalf("PageCount v1 = %d, %v; want 2", n, err)
	}

	// Rename source via Mihon ID remap: old source is merged into new source ID.
	if _, err := m.InstallFile(ctx, v2Rename); err != nil {
		t.Fatal(err)
	}
	if n, err := m.PageCount(ctx, ch); err != nil || n != 4 {
		t.Fatalf("PageCount after rename/remap = %d, %v; want 4", n, err)
	}
	im, err := m.PageImage(ctx, ch, 0)
	if err != nil {
		t.Fatalf("PageImage after rename/remap = %v", err)
	}
	if got := readPageBody(t, im); got != string(png("v2-p0.png")) {
		t.Fatalf("PageImage after rename/remap = %q, want %q", got, string(png("v2-p0.png")))
	}
	if got := site.header("v2-p0.png", "Referer"); got != "https://api-v2.fiction.test/" {
		t.Fatalf("renamed image Referer = %q, want %q", got, "https://api-v2.fiction.test/")
	}

	// Release the renamed source by switching to an unrelated source key.
	if _, err := m.InstallFile(ctx, v3Release); err != nil {
		t.Fatal(err)
	}
	if n, err := m.PageCount(ctx, ch); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("PageCount after source release = (%d, %v), want ErrUnavailable", n, err)
	}
}

// TestPageReadAfterReinstallStartsAfresh: a page fetch begun before the
// plugin was reinstalled may already have seen it gone, or be stuck on what
// the old plugin listed. A read after the reinstall must not share its fate.
func TestPageReadAfterReinstallStartsAfresh(t *testing.T) {
	t.Parallel()
	ctx, db, m, site := newLifecycleEnv(t, true)
	v1 := plugintest.Fiction(t, nil)
	if _, err := m.InstallFile(ctx, v1); err != nil {
		t.Fatal(err)
	}
	src := findSourceID(t, ctx, db, "fiction")
	manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(manga) == 0 {
		t.Fatalf("browse = %+v, %v", manga, err)
	}
	if _, err := m.Refresh(ctx, manga[0].ID); err != nil {
		t.Fatal(err)
	}
	chs, err := db.Chapters(ctx, manga[0].ID)
	if err != nil || len(chs) == 0 {
		t.Fatalf("chapters = %+v, %v", chs, err)
	}
	ch := chs[0].ID

	started, release := make(chan struct{}), make(chan struct{})
	hold := func() { close(started); <-release }
	site.onImage.Store(&hold)
	old := make(chan struct{})
	go func() {
		defer close(old)
		if im, err := m.PageImage(ctx, ch, 0); err == nil {
			im.Close()
		}
	}()
	defer func() { close(release); <-old }()
	<-started
	if err := m.Uninstall(ctx, "fiction"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.InstallFile(ctx, v1); err != nil {
		t.Fatal(err)
	}

	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	im, err := m.PageImage(readCtx, ch, 0)
	if err != nil {
		t.Fatalf("PageImage after reinstall = %v", err)
	}
	if got := readPageBody(t, im); got != string(png("v1-a-p0.png")) {
		t.Fatalf("PageImage after reinstall = %q", got)
	}
}

func TestLifecycleCacheConcurrentRace(t *testing.T) {
	ctx, db, m, _ := newLifecycleEnv(t, true)
	v1 := plugintest.Fiction(t, nil)
	if _, err := m.InstallFile(ctx, v1); err != nil {
		t.Fatal(err)
	}
	src := findSourceID(t, ctx, db, "fiction")
	manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(manga) == 0 {
		t.Fatalf("browse = %+v, %v", manga, err)
	}
	if _, err := m.Refresh(ctx, manga[0].ID); err != nil {
		t.Fatal(err)
	}
	chs, err := db.Chapters(ctx, manga[0].ID)
	if err != nil || len(chs) == 0 {
		t.Fatalf("chapters = %+v, %v", chs, err)
	}
	ch := chs[0].ID

	readCtx, stopReaders := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for readCtx.Err() == nil {
				_, _ = m.PageCount(readCtx, ch)
				if im, err := m.PageImage(readCtx, ch, 0); err == nil && im != nil {
					im.Close()
				}
			}
		}()
	}

	for range 3 {
		if err := m.SetSettings(ctx, src, map[string]*string{"mirror": ptr("b")}); err != nil {
			stopReaders()
			wg.Wait()
			t.Fatal(err)
		}
		if err := m.Uninstall(ctx, "fiction"); err != nil {
			stopReaders()
			wg.Wait()
			t.Fatal(err)
		}
		if _, err := m.InstallFile(ctx, v1); err != nil {
			stopReaders()
			wg.Wait()
			t.Fatal(err)
		}
	}

	stopReaders()
	wg.Wait()

	// After final clean reinstall, cache must reflect default settings (mirror=a, 2 pages).
	if n, err := m.PageCount(ctx, ch); err != nil || n != 2 {
		t.Fatalf("PageCount after concurrent lifecycle = %d, %v; want 2", n, err)
	}
	im, err := m.PageImage(ctx, ch, 0)
	if err != nil {
		t.Fatalf("PageImage after concurrent lifecycle = %v", err)
	}
	if got := readPageBody(t, im); !strings.HasSuffix(got, "v1-a-p0.png") {
		t.Fatalf("PageImage after concurrent lifecycle = %q, want v1-a-p0.png", got)
	}
}

// TestRefreshOutlivesPluginChange: an update closes the plugin a refresh is
// using between its two calls; the refresh goes on with the new version, and
// after an uninstall it fails as any other without a plugin.
func TestRefreshOutlivesPluginChange(t *testing.T) {
	t.Parallel()
	ctx, db, m, site := newLifecycleEnv(t, false)
	if _, err := m.InstallFile(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	src := findSourceID(t, ctx, db, "fiction")
	manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(manga) == 0 {
		t.Fatalf("browse = %+v, %v", manga, err)
	}
	during := func(change func() error) (store.SyncResult, error) {
		t.Helper()
		var changeErr error
		changed := false
		fn := func() { changed, changeErr = true, change() }
		site.onDetail.Store(&fn)
		res, err := m.Refresh(ctx, manga[0].ID)
		if !changed || changeErr != nil {
			t.Fatalf("plugin change during the refresh: ran %v, %v", changed, changeErr)
		}
		return res, err
	}

	if _, err := during(func() error { return m.Uninstall(ctx, "fiction") }); !errors.Is(err, model.ErrUnavailable) {
		t.Errorf("refresh during uninstall = %v, want ErrUnavailable", err)
	}
	if _, err := m.InstallFile(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	res, err := during(func() error {
		_, err := m.InstallFile(ctx, plugintest.Fiction(t, map[string]string{
			"version": "1.1.0", "api": "https://api-v2.fiction.test", "hosts": "api-v2.fiction.test",
		}))
		return err
	})
	if err != nil || len(res.IDs) != 1 {
		t.Fatalf("refresh during update = %+v, %v; want one chapter", res, err)
	}
}

// TestRefreshOutlivesSourceKeyRenameUpgrade: when a plugin upgrade renames a
// sourceKey while keeping a matching MihonID, store.remapSource migrates
// manga.source_id and deletes the old source row. An in-flight Refresh must
// re-resolve the manga's latest SourceID before retrying instead of returning
// model.ErrNotFound, while a release without a matching MihonID still returns
// model.ErrUnavailable.
func TestRefreshOutlivesSourceKeyRenameUpgrade(t *testing.T) {
	t.Parallel()
	ctx, db, m, site := newLifecycleEnv(t, false)
	v1 := plugintest.Fiction(t, map[string]string{
		"version":   "1.0.0",
		"sourceKey": "fiction",
		"mihonIDs":  "42",
	})
	v2Rename := plugintest.Fiction(t, map[string]string{
		"version":   "1.1.0",
		"sourceKey": "renamed",
		"mihonIDs":  "42",
		"api":       "https://api-v2.fiction.test",
		"hosts":     "api-v2.fiction.test",
	})
	v3Release := plugintest.Fiction(t, map[string]string{
		"version":   "1.2.0",
		"sourceKey": "other",
		"api":       "https://api-v2.fiction.test",
		"hosts":     "api-v2.fiction.test",
	})

	if _, err := m.InstallFile(ctx, v1); err != nil {
		t.Fatal(err)
	}
	oldSrcID := findSourceID(t, ctx, db, "fiction")
	manga, _, err := m.Browse(ctx, oldSrcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(manga) == 0 {
		t.Fatalf("browse = %+v, %v", manga, err)
	}

	during := func(change func() error) (store.SyncResult, error) {
		t.Helper()
		var changeErr error
		changed := false
		fn := func() { changed, changeErr = true, change() }
		site.onDetail.Store(&fn)
		res, err := m.Refresh(ctx, manga[0].ID)
		if !changed || changeErr != nil {
			t.Fatalf("plugin change during refresh: ran %v, %v", changed, changeErr)
		}
		return res, err
	}

	res, err := during(func() error {
		_, err := m.InstallFile(ctx, v2Rename)
		return err
	})
	if err != nil || len(res.IDs) != 1 {
		t.Fatalf("refresh during sourceKey-renaming upgrade = %+v, %v; want 1 synced chapter", res, err)
	}
	newSrcID := findSourceID(t, ctx, db, "renamed")
	if newSrcID == oldSrcID {
		t.Fatalf("expected new source ID after rename, still %d", newSrcID)
	}
	if _, err := db.Source(ctx, oldSrcID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("old source %d lookup = %v, want ErrNotFound", oldSrcID, err)
	}
	after, err := db.Manga(ctx, manga[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.SourceID != newSrcID {
		t.Fatalf("manga.SourceID = %d, want %d", after.SourceID, newSrcID)
	}

	// Releasing the source without a matching MihonID must fail cleanly with ErrUnavailable.
	if _, err := during(func() error {
		_, err := m.InstallFile(ctx, v3Release)
		return err
	}); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("refresh during source release = %v, want ErrUnavailable", err)
	}
}

// TestPageFetchOutlivesSourceKeyRenameUpgrade verifies that in-flight
// PageCount and PageImage calls survive a plugin upgrade that renames
// sourceKey via MihonIDs, return the new plugin's pages, and bind the cached
// pageList snapshot to the new SourceID.
func TestPageFetchOutlivesSourceKeyRenameUpgrade(t *testing.T) {
	t.Parallel()
	runCase := func(t *testing.T, op string) {
		t.Helper()
		ctx, db, m, site := newLifecycleEnvWithInstances(t, true, 1)
		v1 := plugintest.Fiction(t, map[string]string{
			"version":   "1.0.0",
			"sourceKey": "fiction",
			"mihonIDs":  "42",
		})
		v2Rename := plugintest.Fiction(t, map[string]string{
			"version":   "1.1.0",
			"sourceKey": "renamed",
			"mihonIDs":  "42",
			"api":       "https://api-v2.fiction.test",
			"hosts":     "api-v2.fiction.test",
		})
		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		oldSrcID := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, oldSrcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		if _, err := m.Refresh(ctx, manga[0].ID); err != nil {
			t.Fatal(err)
		}
		chs, err := db.Chapters(ctx, manga[0].ID)
		if err != nil || len(chs) == 0 {
			t.Fatalf("chapters = %+v, %v", chs, err)
		}
		ch := chs[0].ID

		// Occupy v1's sole plugin instance slot so the concurrent page fetch
		// acquires v1 under oldSrcID, blocks on its semaphore, and receives
		// plugin.ErrClosed once v2Rename closes v1.
		busy, release := make(chan struct{}), make(chan struct{})
		hold := func() { close(busy); <-release }
		site.onList.Store(&hold)
		browseDone := make(chan struct{})
		go func() {
			defer close(browseDone)
			_, _, _ = m.Browse(ctx, oldSrcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		}()
		<-busy

		type result struct {
			count int
			body  string
			err   error
		}
		resCh := make(chan result, 1)
		go func() {
			if op == "PageCount" {
				n, err := m.PageCount(ctx, ch)
				resCh <- result{count: n, err: err}
				return
			}
			im, err := m.PageImage(ctx, ch, 0)
			if err != nil {
				resCh <- result{err: err}
				return
			}
			resCh <- result{body: readPageBody(t, im)}
		}()

		// Give the goroutine a moment to enter sourcePages and wait on v1's
		// instance semaphore before installing v2Rename.
		time.Sleep(30 * time.Millisecond)
		if _, err := m.InstallFile(ctx, v2Rename); err != nil {
			close(release)
			<-browseDone
			t.Fatal(err)
		}
		close(release)
		<-browseDone

		res := <-resCh
		if res.err != nil {
			t.Fatalf("%s during sourceKey-renaming upgrade = %v", op, res.err)
		}
		if op == "PageCount" {
			if res.count != 4 {
				t.Fatalf("PageCount during rename upgrade = %d, want 4", res.count)
			}
		} else {
			if res.body != string(png("v2-p0.png")) {
				t.Fatalf("PageImage during rename upgrade = %q, want %q", res.body, string(png("v2-p0.png")))
			}
			if got := site.header("v2-p0.png", "Referer"); got != "https://api-v2.fiction.test/" {
				t.Fatalf("renamed image Referer = %q, want %q", got, "https://api-v2.fiction.test/")
			}
		}

		// Verify the pageList cache snapshot was refreshed to the new SourceID:
		// a follow-up PageCount must hit the cache without re-querying v2.
		if got := site.v2Lists.Load(); got != 1 {
			t.Fatalf("v2 page list calls = %d, want 1", got)
		}
		if n, err := m.PageCount(ctx, ch); err != nil || n != 4 {
			t.Fatalf("cached PageCount after rename upgrade = %d, %v; want 4", n, err)
		}
		if got := site.v2Lists.Load(); got != 1 {
			t.Fatalf("cached PageCount triggered extra v2 page list call: got %d, want 1", got)
		}
		if op == "PageCount" {
			im, err := m.PageImage(ctx, ch, 0)
			if err != nil {
				t.Fatalf("PageImage after PageCount rename upgrade = %v", err)
			}
			if got := readPageBody(t, im); got != string(png("v2-p0.png")) {
				t.Fatalf("PageImage after rename upgrade = %q, want %q", got, string(png("v2-p0.png")))
			}
			if got := site.header("v2-p0.png", "Referer"); got != "https://api-v2.fiction.test/" {
				t.Fatalf("renamed image Referer = %q, want %q", got, "https://api-v2.fiction.test/")
			}
		}
	}

	t.Run("PageCount", func(t *testing.T) {
		t.Parallel()
		runCase(t, "PageCount")
	})
	t.Run("PageImage", func(t *testing.T) {
		t.Parallel()
		runCase(t, "PageImage")
	})
}

// TestRefreshLockFollowsSourceKeyRenameUpgrade proves deterministically that
// when an in-flight Refresh retries after a sourceKey-renaming upgrade
// (matching MihonIDs), it releases the old source lock and acquires the new
// source lock so two refreshes never execute concurrently on the new site.
func TestRefreshLockFollowsSourceKeyRenameUpgrade(t *testing.T) {
	t.Parallel()

	v1 := plugintest.Fiction(t, map[string]string{
		"version":   "1.0.0",
		"sourceKey": "fiction",
		"mihonIDs":  "42",
	})
	v2Rename := plugintest.Fiction(t, map[string]string{
		"version":   "1.1.0",
		"sourceKey": "renamed",
		"mihonIDs":  "42",
		"api":       "https://api-v2.fiction.test",
		"hosts":     "api-v2.fiction.test",
	})

	t.Run("SerializesConcurrentRefresh", func(t *testing.T) {
		t.Parallel()
		// MaxInstances=2 ensures the plugin runtime itself does not serialize
		// the two v2 requests, isolating Manager's per-source lock invariant.
		ctx, db, m, site := newLifecycleEnvWithInstances(t, false, 2)
		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		oldSrcID := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, oldSrcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID

		v1Entered := make(chan struct{})
		releaseV1 := make(chan struct{})
		v1Hook := func() {
			close(v1Entered)
			<-releaseV1
		}
		site.onDetail.Store(&v1Hook)

		var v2InFlight, v2MaxInFlight, v2DetailCalls atomic.Int32
		v2FirstEntered := make(chan struct{})
		v2SecondEntered := make(chan struct{})
		releaseV2First := make(chan struct{})
		v2Hook := func(path string) {
			cur := v2InFlight.Add(1)
			defer v2InFlight.Add(-1)
			for {
				prev := v2MaxInFlight.Load()
				if cur <= prev || v2MaxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			if path != "/manga/1" {
				return
			}
			switch v2DetailCalls.Add(1) {
			case 1:
				close(v2FirstEntered)
				<-releaseV2First
			case 2:
				close(v2SecondEntered)
			}
		}
		site.onV2Refresh.Store(&v2Hook)

		type refreshResult struct {
			res store.SyncResult
			err error
		}
		r1Ch := make(chan refreshResult, 1)
		go func() {
			res, err := m.Refresh(ctx, mangaID)
			r1Ch <- refreshResult{res: res, err: err}
		}()
		<-v1Entered

		// Upgrade with a renamed sourceKey + matching MihonID while Refresh 1
		// is in flight on v1.
		if _, err := m.InstallFile(ctx, v2Rename); err != nil {
			close(releaseV1)
			<-r1Ch
			t.Fatal(err)
		}

		// Start Refresh 2 targeting the newly remapped source and park it
		// inside v2 Details while holding newSrcID's lock.
		r2Ch := make(chan refreshResult, 1)
		go func() {
			res, err := m.Refresh(ctx, mangaID)
			r2Ch <- refreshResult{res: res, err: err}
		}()
		<-v2FirstEntered

		// Unblock Refresh 1 from v1; it will hit ErrClosed on v1 Chapters,
		// re-resolve to newSrcID, release oldSrcID's lock, and block waiting
		// for Refresh 2 to finish and release newSrcID's lock.
		close(releaseV1)

		select {
		case <-v2SecondEntered:
			close(releaseV2First)
			<-r1Ch
			<-r2Ch
			t.Fatal("Refresh 1 executed on renamed source concurrently while Refresh 2 held the new source lock")
		case <-time.After(50 * time.Millisecond):
		}

		close(releaseV2First)
		<-v2SecondEntered

		r1 := <-r1Ch
		r2 := <-r2Ch
		if r1.err != nil {
			t.Fatalf("Refresh 1 failed: %v", r1.err)
		}
		if r2.err != nil {
			t.Fatalf("Refresh 2 failed: %v", r2.err)
		}
		if got := v2DetailCalls.Load(); got != 2 {
			t.Fatalf("v2 detail calls = %d, want 2", got)
		}
		if got := v2MaxInFlight.Load(); got != 1 {
			t.Fatalf("max concurrent v2 refresh calls = %d, want 1", got)
		}

		newSrcID := findSourceID(t, ctx, db, "renamed")
		if newSrcID == oldSrcID {
			t.Fatalf("expected new source ID after rename, still %d", newSrcID)
		}
		if _, err := db.Source(ctx, oldSrcID); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("old source %d lookup = %v, want ErrNotFound", oldSrcID, err)
		}
		after, err := db.Manga(ctx, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if after.SourceID != newSrcID {
			t.Fatalf("manga.SourceID = %d, want %d", after.SourceID, newSrcID)
		}
		chs, err := db.Chapters(ctx, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if len(chs) != 1 || chs[0].Name != "第1话" {
			t.Fatalf("persisted chapters = %+v, want 1 chapter named 第1话", chs)
		}
	})

	t.Run("CancelWhileWaitingForNewSourceLock", func(t *testing.T) {
		t.Parallel()
		ctx, db, m, site := newLifecycleEnvWithInstances(t, false, 2)
		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		oldSrcID := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, oldSrcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID

		v1Entered := make(chan struct{})
		releaseV1 := make(chan struct{})
		v1Hook := func() {
			close(v1Entered)
			<-releaseV1
		}
		site.onDetail.Store(&v1Hook)

		var v2DetailCalls atomic.Int32
		v2FirstEntered := make(chan struct{})
		releaseV2First := make(chan struct{})
		v2Hook := func(path string) {
			if path != "/manga/1" {
				return
			}
			if v2DetailCalls.Add(1) == 1 {
				close(v2FirstEntered)
				<-releaseV2First
			}
		}
		site.onV2Refresh.Store(&v2Hook)

		ctx1, cancel1 := context.WithCancel(ctx)
		defer cancel1()
		r1Err := make(chan error, 1)
		go func() {
			_, err := m.Refresh(ctx1, mangaID)
			r1Err <- err
		}()
		<-v1Entered

		if _, err := m.InstallFile(ctx, v2Rename); err != nil {
			close(releaseV1)
			<-r1Err
			t.Fatal(err)
		}

		r2Err := make(chan error, 1)
		go func() {
			_, err := m.Refresh(ctx, mangaID)
			r2Err <- err
		}()
		<-v2FirstEntered

		close(releaseV1)
		time.Sleep(30 * time.Millisecond)
		cancel1()

		if err := <-r1Err; !errors.Is(err, context.Canceled) {
			close(releaseV2First)
			<-r2Err
			t.Fatalf("cancelled Refresh 1 = %v, want context.Canceled", err)
		}
		close(releaseV2First)
		if err := <-r2Err; err != nil {
			t.Fatalf("Refresh 2 failed: %v", err)
		}
		if got := v2DetailCalls.Load(); got != 1 {
			t.Fatalf("v2 detail calls = %d, want 1", got)
		}

		// Verify no source lock was leaked after cancellation.
		if _, err := m.Refresh(ctx, mangaID); err != nil {
			t.Fatalf("follow-up Refresh after cancellation failed: %v", err)
		}
	})
}

// TestCoverAfterUpgradeStartsAfreshAndIgnoresStaleStore verifies that upgrading
// a plugin isolates new Cover flights by prefGen and prevents late-returning
// stale-generation cover responses from poisoning or overwriting the disk cache.
func TestCoverAfterUpgradeStartsAfreshAndIgnoresStaleStore(t *testing.T) {
	t.Parallel()

	v1 := plugintest.Fiction(t, nil)
	v2 := plugintest.Fiction(t, map[string]string{
		"version":      "1.1.0",
		"api":          "https://api-v2.fiction.test",
		"hosts":        "api-v2.fiction.test",
		"imageReferer": "https://api-v2.fiction.test/",
	})

	waitCh := func(t *testing.T, ch <-chan struct{}, desc string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", desc)
		}
	}

	t.Run("in_flight_upgrade", func(t *testing.T) {
		t.Parallel()
		ctx, db, m, site := newLifecycleEnv(t, true)
		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID

		v1Started := make(chan struct{})
		v1Release := make(chan struct{})
		var releaseOnce sync.Once
		releaseV1 := func() { releaseOnce.Do(func() { close(v1Release) }) }
		t.Cleanup(releaseV1)

		var v1Reqs, v2Reqs atomic.Int32
		handler := func(w http.ResponseWriter, r *http.Request) {
			ref := r.Header.Get("Referer")
			w.Header().Set("Content-Type", "image/png")
			if ref == "https://api-v2.fiction.test/" {
				v2Reqs.Add(1)
				_, _ = w.Write(png("v2-cover.png"))
				return
			}
			if v1Reqs.Add(1) == 1 {
				close(v1Started)
				<-v1Release
			}
			_, _ = w.Write(png("v1-cover.png"))
		}
		site.onCover.Store(&handler)

		oldDone := make(chan struct{})
		go func() {
			defer close(oldDone)
			if im, err := m.Cover(ctx, mangaID); err == nil {
				im.Close()
			}
		}()
		t.Cleanup(func() {
			releaseV1()
			waitCh(t, oldDone, "v1 cover goroutine to exit")
		})

		waitCh(t, v1Started, "v1 cover request to start")

		// Upgrade plugin while v1 cover request is still in flight.
		if _, err := m.InstallFile(ctx, v2); err != nil {
			t.Fatal(err)
		}

		// New Cover must not block on v1; it must immediately fetch with v2 headers.
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		im, err := m.Cover(readCtx, mangaID)
		if err != nil {
			t.Fatalf("Cover after upgrade = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-cover.png")) {
			t.Fatalf("Cover after upgrade = %q, want %q", got, string(png("v2-cover.png")))
		}
		if v2Reqs.Load() != 1 {
			t.Fatalf("v2 cover requests = %d, want 1", v2Reqs.Load())
		}

		// Release stale v1 cover so it finishes late after v2 has cached.
		releaseV1()
		waitCh(t, oldDone, "late v1 cover to finish")

		// Subsequent Cover must hit the disk cache and still return v2's cover.
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("cached Cover after late v1 = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-cover.png")) {
			t.Fatalf("cached Cover after late v1 = %q, want %q (cache poisoned by v1)", got, string(png("v2-cover.png")))
		}
		if v1Reqs.Load() != 1 || v2Reqs.Load() != 1 {
			t.Fatalf("cover request counts = (v1=%d, v2=%d), want (1, 1)", v1Reqs.Load(), v2Reqs.Load())
		}
	})

	t.Run("detached_late_return_before_v2", func(t *testing.T) {
		t.Parallel()
		ctx, db, m, site := newLifecycleEnv(t, true)
		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID

		v1Started := make(chan struct{})
		v1Release := make(chan struct{})
		v1Written := make(chan struct{})
		var releaseOnce sync.Once
		releaseV1 := func() { releaseOnce.Do(func() { close(v1Release) }) }
		t.Cleanup(releaseV1)

		var v1Reqs, v2Reqs atomic.Int32
		handler := func(w http.ResponseWriter, r *http.Request) {
			ref := r.Header.Get("Referer")
			w.Header().Set("Content-Type", "image/png")
			if ref == "https://api-v2.fiction.test/" {
				v2Reqs.Add(1)
				_, _ = w.Write(png("v2-cover.png"))
				return
			}
			if v1Reqs.Add(1) == 1 {
				close(v1Started)
				<-v1Release
				_, _ = w.Write(png("v1-cover.png"))
				close(v1Written)
				return
			}
			_, _ = w.Write(png("v1-cover.png"))
		}
		site.onCover.Store(&handler)

		// Start v1 Cover and cancel its caller context so the flight becomes detached.
		v1Ctx, cancelV1 := context.WithCancel(ctx)
		v1ErrCh := make(chan error, 1)
		go func() {
			im, err := m.Cover(v1Ctx, mangaID)
			if im != nil {
				im.Close()
			}
			v1ErrCh <- err
		}()

		waitCh(t, v1Started, "detached v1 cover request to start")
		cancelV1()
		select {
		case err := <-v1ErrCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled v1 Cover = %v, want context.Canceled", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for cancelled v1 Cover to return")
		}

		// Upgrade plugin while v1 flight is detached, then let v1 finish late.
		if _, err := m.InstallFile(ctx, v2); err != nil {
			t.Fatal(err)
		}
		releaseV1()
		waitCh(t, v1Written, "detached v1 cover response to be written")

		// v2 Cover must not see a v1-poisoned cache and must fetch with v2 headers.
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		im, err := m.Cover(readCtx, mangaID)
		if err != nil {
			t.Fatalf("Cover after detached v1 + upgrade = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-cover.png")) {
			t.Fatalf("Cover after detached v1 + upgrade = %q, want %q", got, string(png("v2-cover.png")))
		}
		if v2Reqs.Load() != 1 {
			t.Fatalf("v2 cover requests = %d, want 1", v2Reqs.Load())
		}

		// Subsequent Cover must hit the disk cache and still return v2's cover.
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("cached Cover after v2 = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-cover.png")) {
			t.Fatalf("cached Cover after v2 = %q, want %q", got, string(png("v2-cover.png")))
		}
		if v1Reqs.Load() != 1 || v2Reqs.Load() != 1 {
			t.Fatalf("cover request counts = (v1=%d, v2=%d), want (1, 1)", v1Reqs.Load(), v2Reqs.Load())
		}
	})

	t.Run("uninstalled_no_plugin_fallback", func(t *testing.T) {
		t.Parallel()
		ctx, db, m, site := newLifecycleEnv(t, true)
		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID

		if err := m.Uninstall(ctx, "fiction"); err != nil {
			t.Fatal(err)
		}

		var gotReferer atomic.Value
		var reqs atomic.Int32
		handler := func(w http.ResponseWriter, r *http.Request) {
			reqs.Add(1)
			gotReferer.Store(r.Header.Get("Referer"))
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png("no-plugin-cover.png"))
		}
		site.onCover.Store(&handler)

		im, err := m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("Cover without plugin = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("no-plugin-cover.png")) {
			t.Fatalf("Cover without plugin = %q, want %q", got, string(png("no-plugin-cover.png")))
		}
		if ref, _ := gotReferer.Load().(string); ref != "" {
			t.Fatalf("Cover without plugin Referer = %q, want empty", ref)
		}

		// Second call must hit cache.
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("cached Cover without plugin = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("no-plugin-cover.png")) {
			t.Fatalf("cached Cover without plugin = %q, want %q", got, string(png("no-plugin-cover.png")))
		}
		if reqs.Load() != 1 {
			t.Fatalf("cover requests without plugin = %d, want 1", reqs.Load())
		}
	})

	t.Run("stale_store_after_upgrade_barrier", func(t *testing.T) {
		t.Parallel()
		ctx, db, m, site := newLifecycleEnv(t, true)
		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID

		var v1Reqs, v2Reqs atomic.Int32
		handler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			if r.Header.Get("Referer") == "https://api-v2.fiction.test/" {
				v2Reqs.Add(1)
				_, _ = w.Write(png("v2-cover.png"))
				return
			}
			v1Reqs.Add(1)
			_, _ = w.Write(png("v1-cover.png"))
		}
		site.onCover.Store(&handler)

		v1BeforeStore := make(chan struct{})
		v1AllowStore := make(chan struct{})
		var allowOnce sync.Once
		allowV1Store := func() { allowOnce.Do(func() { close(v1AllowStore) }) }
		t.Cleanup(allowV1Store)

		var pausedFirst atomic.Bool
		sources.SetBeforeCoverStore(m, func() {
			if pausedFirst.CompareAndSwap(false, true) {
				close(v1BeforeStore)
				<-v1AllowStore
			}
		})
		t.Cleanup(func() { sources.SetBeforeCoverStore(m, nil) })

		v1Done := make(chan struct{})
		go func() {
			defer close(v1Done)
			if im, err := m.Cover(ctx, mangaID); err == nil {
				im.Close()
			}
		}()
		t.Cleanup(func() {
			allowV1Store()
			waitCh(t, v1Done, "v1 cover goroutine to finish")
		})

		// Wait until v1 has passed settingsCurrent and is paused right before m.store.
		waitCh(t, v1BeforeStore, "v1 cover to reach pre-store barrier")

		// Upgrade plugin and complete a v2 Cover while v1's disk write is still paused.
		if _, err := m.InstallFile(ctx, v2); err != nil {
			t.Fatal(err)
		}
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		im, err := m.Cover(readCtx, mangaID)
		if err != nil {
			t.Fatalf("v2 Cover during paused v1 store = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-cover.png")) {
			t.Fatalf("v2 Cover during paused v1 store = %q, want %q", got, string(png("v2-cover.png")))
		}
		if v2Reqs.Load() != 1 {
			t.Fatalf("v2 cover requests = %d, want 1", v2Reqs.Load())
		}

		// Now let v1 complete its delayed disk write.
		allowV1Store()
		waitCh(t, v1Done, "delayed v1 cover store to finish")

		// Subsequent Cover must still hit the v2 cache entry without extra network fetches.
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("cached v2 Cover after delayed v1 store = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-cover.png")) {
			t.Fatalf("cached v2 Cover after delayed v1 store = %q, want %q (overwritten by stale v1 store)", got, string(png("v2-cover.png")))
		}
		if v1Reqs.Load() != 1 || v2Reqs.Load() != 1 {
			t.Fatalf("cover request counts = (v1=%d, v2=%d), want (1, 1)", v1Reqs.Load(), v2Reqs.Load())
		}
	})

	t.Run("stale_store_after_settings_change_barrier", func(t *testing.T) {
		t.Parallel()
		ctx, db, m, site := newLifecycleEnv(t, true)
		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID

		var reqs atomic.Int32
		handler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			if reqs.Add(1) == 1 {
				_, _ = w.Write(png("settings-gen1-cover.png"))
				return
			}
			_, _ = w.Write(png("settings-gen2-cover.png"))
		}
		site.onCover.Store(&handler)

		gen1BeforeStore := make(chan struct{})
		gen1AllowStore := make(chan struct{})
		var allowOnce sync.Once
		allowGen1Store := func() { allowOnce.Do(func() { close(gen1AllowStore) }) }
		t.Cleanup(allowGen1Store)

		var pausedFirst atomic.Bool
		sources.SetBeforeCoverStore(m, func() {
			if pausedFirst.CompareAndSwap(false, true) {
				close(gen1BeforeStore)
				<-gen1AllowStore
			}
		})
		t.Cleanup(func() { sources.SetBeforeCoverStore(m, nil) })

		gen1Done := make(chan struct{})
		go func() {
			defer close(gen1Done)
			if im, err := m.Cover(ctx, mangaID); err == nil {
				im.Close()
			}
		}()
		t.Cleanup(func() {
			allowGen1Store()
			waitCh(t, gen1Done, "gen1 cover goroutine to finish")
		})

		waitCh(t, gen1BeforeStore, "gen1 cover to reach pre-store barrier")

		// Update source settings and complete a new-generation Cover while gen1's store is paused.
		if err := m.SetSettings(ctx, src, map[string]*string{"mirror": ptr("b")}); err != nil {
			t.Fatal(err)
		}
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		im, err := m.Cover(readCtx, mangaID)
		if err != nil {
			t.Fatalf("gen2 Cover after SetSettings = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("settings-gen2-cover.png")) {
			t.Fatalf("gen2 Cover after SetSettings = %q, want %q", got, string(png("settings-gen2-cover.png")))
		}
		if reqs.Load() != 2 {
			t.Fatalf("cover requests after SetSettings = %d, want 2", reqs.Load())
		}

		// Let gen1 finish its delayed disk write.
		allowGen1Store()
		waitCh(t, gen1Done, "delayed gen1 cover store to finish")

		// Subsequent Cover must hit the gen2 cache entry without extra network fetches.
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("cached gen2 Cover after delayed gen1 store = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("settings-gen2-cover.png")) {
			t.Fatalf("cached gen2 Cover after delayed gen1 store = %q, want %q (overwritten by stale gen1 store)", got, string(png("settings-gen2-cover.png")))
		}
		if reqs.Load() != 2 {
			t.Fatalf("cover requests after cached gen2 hit = %d, want 2", reqs.Load())
		}
	})

	t.Run("restart_reuses_persistent_cover_cache", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		dir := t.TempDir()
		db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
		site := &lifecycleSite{}
		rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true, Transport: plugintest.Site(t, site.handler())})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rt.Close(ctx) })
		cacheDir := filepath.Join(dir, "cache")
		pluginsDir := filepath.Join(dir, "plugins")

		var reqs atomic.Int32
		handler := func(w http.ResponseWriter, r *http.Request) {
			reqs.Add(1)
			w.Header().Set("Content-Type", "image/png")
			if r.Header.Get("Referer") == "" {
				_, _ = w.Write(png("no-plugin-cover.png"))
				return
			}
			_, _ = w.Write(png("v1-cover.png"))
		}
		site.onCover.Store(&handler)

		newMgr := func() *sources.Manager {
			cache, err := images.Open(cacheDir, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: pluginsDir, Images: cache})
			if err != nil {
				t.Fatal(err)
			}
			return m
		}

		// Process 1: install plugin and warm cover cache.
		m1 := newMgr()
		if _, err := m1.InstallFile(ctx, v1); err != nil {
			m1.Close()
			t.Fatal(err)
		}
		src := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m1.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			m1.Close()
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID

		im, err := m1.Cover(ctx, mangaID)
		if err != nil {
			m1.Close()
			t.Fatal(err)
		}
		if got := readPageBody(t, im); got != string(png("v1-cover.png")) {
			m1.Close()
			t.Fatalf("m1 Cover = %q, want %q", got, string(png("v1-cover.png")))
		}
		m1.Close()
		if reqs.Load() != 1 {
			t.Fatalf("m1 cover requests = %d, want 1", reqs.Load())
		}

		// Process 2 (fresh Manager, prefGen reset to 0): must hit persisted disk cache.
		m2 := newMgr()
		im, err = m2.Cover(ctx, mangaID)
		if err != nil {
			m2.Close()
			t.Fatal(err)
		}
		if got := readPageBody(t, im); got != string(png("v1-cover.png")) {
			m2.Close()
			t.Fatalf("m2 Cover after restart = %q, want %q", got, string(png("v1-cover.png")))
		}
		if reqs.Load() != 1 {
			m2.Close()
			t.Fatalf("cover requests after restart = %d, want 1 (missed persistent cache)", reqs.Load())
		}

		// Uninstall plugin -> fetches no-plugin cover and persists it across restart too.
		if err := m2.Uninstall(ctx, "fiction"); err != nil {
			m2.Close()
			t.Fatal(err)
		}
		im, err = m2.Cover(ctx, mangaID)
		if err != nil {
			m2.Close()
			t.Fatal(err)
		}
		if got := readPageBody(t, im); got != string(png("no-plugin-cover.png")) {
			m2.Close()
			t.Fatalf("m2 Cover after uninstall = %q, want %q", got, string(png("no-plugin-cover.png")))
		}
		m2.Close()
		if reqs.Load() != 2 {
			t.Fatalf("cover requests after uninstall = %d, want 2", reqs.Load())
		}

		// Process 3: no-plugin cover must also hit persisted disk cache across restart.
		m3 := newMgr()
		defer m3.Close()
		im, err = m3.Cover(ctx, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if got := readPageBody(t, im); got != string(png("no-plugin-cover.png")) {
			t.Fatalf("m3 Cover after restart (no plugin) = %q, want %q", got, string(png("no-plugin-cover.png")))
		}
		if reqs.Load() != 2 {
			t.Fatalf("cover requests after no-plugin restart = %d, want 2", reqs.Load())
		}
	})

	t.Run("transient_source_plugin_error_bypasses_cache", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		dir := t.TempDir()
		db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
		site := &lifecycleSite{}
		rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true, Transport: plugintest.Site(t, site.handler())})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rt.Close(ctx) })
		cache, err := images.Open(filepath.Join(dir, "cache"), 16<<20)
		if err != nil {
			t.Fatal(err)
		}
		var logMu sync.Mutex
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelWarn}))
		m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: filepath.Join(dir, "plugins"), Images: cache, Log: logger})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)

		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID

		var reqs atomic.Int32
		handler := func(w http.ResponseWriter, r *http.Request) {
			n := reqs.Add(1)
			w.Header().Set("Content-Type", "image/png")
			if r.Header.Get("Referer") == "" {
				_, _ = w.Write(png("no-plugin-cover.png"))
				return
			}
			if n == 1 {
				_, _ = w.Write(png("transient-v1-cover.png"))
				return
			}
			_, _ = w.Write(png("v1-cover.png"))
		}
		site.onCover.Store(&handler)

		// 1. Inject an unexpected transient DB error during SourcePlugin lookup.
		// The source has no custom settings (pref.hash == "0"), so a broken
		// fallback would collide with the real no-plugin identity "0".
		sources.SetCoverSourcePlugin(m, func(context.Context, model.SourceID) (model.Source, store.PluginRecord, error) {
			return model.Source{}, store.PluginRecord{}, errors.New("sqlite I/O error")
		})
		t.Cleanup(func() { sources.SetCoverSourcePlugin(m, nil) })

		im, err := m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("Cover during transient SourcePlugin error = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("transient-v1-cover.png")) {
			t.Fatalf("Cover during transient SourcePlugin error = %q, want %q", got, string(png("transient-v1-cover.png")))
		}
		if reqs.Load() != 1 {
			t.Fatalf("cover requests after transient error = %d, want 1", reqs.Load())
		}
		logMu.Lock()
		warnLogs := logBuf.String()
		logMu.Unlock()
		if !strings.Contains(warnLogs, "cover identity lookup failed") || !strings.Contains(warnLogs, "sqlite I/O error") {
			t.Fatalf("expected Warn log for transient SourcePlugin error, got %q", warnLogs)
		}

		// 2. Context cancellation during SourcePlugin must return ctx.Err()
		// directly without fetching or logging an extra Warn.
		cancelCtx, cancel := context.WithCancel(ctx)
		sources.SetCoverSourcePlugin(m, func(context.Context, model.SourceID) (model.Source, store.PluginRecord, error) {
			cancel()
			return model.Source{}, store.PluginRecord{}, cancelCtx.Err()
		})
		if im, err := m.Cover(cancelCtx, mangaID); !errors.Is(err, context.Canceled) {
			if im != nil {
				im.Close()
			}
			t.Fatalf("Cover with cancelled SourcePlugin = %v, want context.Canceled", err)
		}
		if reqs.Load() != 1 {
			t.Fatalf("cover requests after cancelled SourcePlugin = %d, want 1", reqs.Load())
		}
		logMu.Lock()
		warnLogsAfterCancel := logBuf.String()
		logMu.Unlock()
		if warnLogsAfterCancel != warnLogs {
			t.Fatalf("unexpected extra Warn log on cancelled SourcePlugin: %q", warnLogsAfterCancel[len(warnLogs):])
		}

		// 3. Recover SourcePlugin: Cover must fetch fresh (not hit a poisoned
		// cache) and then serve subsequent calls from the plugin's persistent cache.
		sources.SetCoverSourcePlugin(m, nil)
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("Cover after SourcePlugin recovery = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v1-cover.png")) {
			t.Fatalf("Cover after SourcePlugin recovery = %q, want %q", got, string(png("v1-cover.png")))
		}
		if reqs.Load() != 2 {
			t.Fatalf("cover requests after recovery = %d, want 2", reqs.Load())
		}
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("cached plugin Cover after recovery = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v1-cover.png")) {
			t.Fatalf("cached plugin Cover after recovery = %q, want %q", got, string(png("v1-cover.png")))
		}
		if reqs.Load() != 2 {
			t.Fatalf("cover requests after cached plugin hit = %d, want 2", reqs.Load())
		}

		// 4. Uninstall plugin so the source's true identity becomes "0".
		// The no-plugin cache key must NOT have been polluted by step 1.
		if err := m.Uninstall(ctx, "fiction"); err != nil {
			t.Fatal(err)
		}
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("Cover after uninstall = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("no-plugin-cover.png")) {
			t.Fatalf("Cover after uninstall = %q, want %q (no-plugin cache polluted by transient DB error)", got, string(png("no-plugin-cover.png")))
		}
		if reqs.Load() != 3 {
			t.Fatalf("cover requests after uninstall = %d, want 3", reqs.Load())
		}
		// Second no-plugin call hits the true "0" cache.
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("cached no-plugin Cover = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("no-plugin-cover.png")) {
			t.Fatalf("cached no-plugin Cover = %q, want %q", got, string(png("no-plugin-cover.png")))
		}
		if reqs.Load() != 3 {
			t.Fatalf("cover requests after cached no-plugin hit = %d, want 3", reqs.Load())
		}
	})

	t.Run("concurrent_settings_error_does_not_pollute_cover_cache", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		dir := t.TempDir()
		db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
		site := &lifecycleSite{}
		rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true, Transport: plugintest.Site(t, site.handler())})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rt.Close(ctx) })
		cache, err := images.Open(filepath.Join(dir, "cache"), 16<<20)
		if err != nil {
			t.Fatal(err)
		}
		var logMu sync.Mutex
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelWarn}))
		m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: filepath.Join(dir, "plugins"), Images: cache, Log: logger})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)

		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		src := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil || len(manga) == 0 {
			t.Fatalf("browse = %+v, %v", manga, err)
		}
		mangaID := manga[0].ID
		if _, err := m.Refresh(ctx, mangaID); err != nil {
			t.Fatalf("refresh = %v", err)
		}
		chapters, err := db.Chapters(ctx, mangaID)
		if err != nil || len(chapters) == 0 {
			t.Fatalf("chapters = %+v, %v", chapters, err)
		}
		chapterID := chapters[0].ID

		// Set a non-empty custom setting so the real prefHash is non-"0",
		// invalidating both m.prefHash and m.coverHash for this source.
		if err := m.SetSettings(ctx, src, map[string]*string{"mirror": ptr("b")}); err != nil {
			t.Fatal(err)
		}

		var reqs atomic.Int32
		handler := func(w http.ResponseWriter, r *http.Request) {
			n := reqs.Add(1)
			w.Header().Set("Content-Type", "image/png")
			switch n {
			case 1:
				_, _ = w.Write(png("transient-settings-cover.png"))
			case 2:
				_, _ = w.Write(png("real-settings-cover.png"))
			default:
				_, _ = w.Write(png("empty-settings-cover.png"))
			}
		}
		site.onCover.Store(&handler)

		// 1. Context cancellation during SourceSettings must return ctx.Err()
		// directly without fetching, logging a warning, or polluting coverHash.
		cancelCtx, cancel := context.WithCancel(ctx)
		sources.SetCoverSourceSettings(m, func(context.Context, model.SourceID) (map[string]string, error) {
			cancel()
			return nil, cancelCtx.Err()
		})
		t.Cleanup(func() { sources.SetCoverSourceSettings(m, nil) })
		if im, err := m.Cover(cancelCtx, mangaID); !errors.Is(err, context.Canceled) {
			if im != nil {
				im.Close()
			}
			t.Fatalf("Cover with cancelled SourceSettings = %v, want context.Canceled", err)
		}
		if reqs.Load() != 0 {
			t.Fatalf("cover requests after cancelled SourceSettings = %d, want 0", reqs.Load())
		}
		if sources.HasCoverHash(m, src) {
			t.Fatal("coverHash populated after cancelled SourceSettings")
		}
		logMu.Lock()
		if logBuf.Len() != 0 {
			t.Fatalf("unexpected Warn log on cancelled SourceSettings: %q", logBuf.String())
		}
		logMu.Unlock()

		// 2. Goroutine A fails SourceSettings and pauses at a barrier before
		// returning the error. Meanwhile goroutine B (chapter page request)
		// succeeds in reading SourceSettings and populates m.prefHash[src] with
		// the real non-"0" hash. When A resumes, it must NOT populate coverHash
		// or write to the persistent disk cache.
		aEnteredSettings := make(chan struct{})
		allowAError := make(chan struct{})
		var releaseOnce sync.Once
		releaseA := func() { releaseOnce.Do(func() { close(allowAError) }) }
		t.Cleanup(releaseA)

		var pausedA atomic.Bool
		sources.SetCoverSourceSettings(m, func(context.Context, model.SourceID) (map[string]string, error) {
			if pausedA.CompareAndSwap(false, true) {
				close(aEnteredSettings)
				<-allowAError
			}
			return nil, errors.New("sqlite I/O error")
		})

		type coverRes struct {
			body string
			err  error
		}
		aDone := make(chan coverRes, 1)
		go func() {
			im, err := m.Cover(ctx, mangaID)
			if err != nil {
				aDone <- coverRes{err: err}
				return
			}
			aDone <- coverRes{body: readPageBody(t, im)}
		}()
		t.Cleanup(func() {
			releaseA()
			select {
			case <-aDone:
			case <-time.After(10 * time.Second):
			}
		})

		waitCh(t, aEnteredSettings, "goroutine A to enter SourceSettings")

		// Goroutine B: chapter page path populates m.prefHash[src] with the
		// real non-"0" settings hash while m.coverHash[src] remains empty.
		if n, err := m.PageCount(ctx, chapterID); err != nil || n == 0 {
			t.Fatalf("goroutine B PageCount = %d, %v", n, err)
		}

		// Resume goroutine A with its transient DB error.
		releaseA()
		var resA coverRes
		select {
		case resA = <-aDone:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for goroutine A Cover to finish")
		}
		if resA.err != nil {
			t.Fatalf("goroutine A Cover during transient SourceSettings error = %v", resA.err)
		}
		if resA.body != string(png("transient-settings-cover.png")) {
			t.Fatalf("goroutine A Cover = %q, want %q", resA.body, string(png("transient-settings-cover.png")))
		}
		if reqs.Load() != 1 {
			t.Fatalf("cover requests after goroutine A = %d, want 1", reqs.Load())
		}
		if sources.HasCoverHash(m, src) {
			t.Fatal("goroutine A polluted m.coverHash after SourceSettings failure")
		}
		logMu.Lock()
		warnLogs := logBuf.String()
		logMu.Unlock()
		if !strings.Contains(warnLogs, "cover settings lookup failed") || !strings.Contains(warnLogs, "sqlite I/O error") {
			t.Fatalf("expected Warn log for transient SourceSettings error, got %q", warnLogs)
		}

		// 3. Subsequent Cover must fetch fresh under the real non-"0" settings
		// fingerprint (not polluted by A) and then hit the persistent disk cache.
		sources.SetCoverSourceSettings(m, nil)
		im, err := m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("Cover after recovery = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("real-settings-cover.png")) {
			t.Fatalf("Cover after recovery = %q, want %q", got, string(png("real-settings-cover.png")))
		}
		if reqs.Load() != 2 {
			t.Fatalf("cover requests after recovery = %d, want 2", reqs.Load())
		}
		if !sources.HasCoverHash(m, src) {
			t.Fatal("coverHash not populated after successful Cover")
		}
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("cached Cover after recovery = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("real-settings-cover.png")) {
			t.Fatalf("cached Cover after recovery = %q, want %q", got, string(png("real-settings-cover.png")))
		}
		if reqs.Load() != 2 {
			t.Fatalf("cover requests after cached hit = %d, want 2", reqs.Load())
		}

		// 4. Resetting settings back to normal empty settings ("0") must fetch
		// fresh and cache normally.
		if err := m.SetSettings(ctx, src, map[string]*string{"mirror": nil}); err != nil {
			t.Fatal(err)
		}
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("Cover with empty settings = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("empty-settings-cover.png")) {
			t.Fatalf("Cover with empty settings = %q, want %q", got, string(png("empty-settings-cover.png")))
		}
		if reqs.Load() != 3 {
			t.Fatalf("cover requests with empty settings = %d, want 3", reqs.Load())
		}
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("cached Cover with empty settings = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("empty-settings-cover.png")) {
			t.Fatalf("cached Cover with empty settings = %q, want %q", got, string(png("empty-settings-cover.png")))
		}
		if reqs.Load() != 3 {
			t.Fatalf("cover requests after cached empty-settings hit = %d, want 3", reqs.Load())
		}
	})
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
