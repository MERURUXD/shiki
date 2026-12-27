package sources_test

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	// onImage, if set, runs once before a page image is answered.
	onImage atomic.Pointer[func()]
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
			if fn := s.onDetail.Swap(nil); fn != nil {
				(*fn)()
			}
			fmt.Fprint(w, `{"id":"1","title":"甲","cover":"https://img.fiction.test/cover.png"}`)
		})
		mux.HandleFunc("GET "+host+"/manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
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
