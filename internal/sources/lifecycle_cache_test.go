package sources_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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
	// onV1Chapter, if set, runs once before v1 answers a chapter page list.
	onV1Chapter atomic.Pointer[func()]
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
		if fn := s.onV1Chapter.Swap(nil); fn != nil {
			(*fn)()
		}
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

// TestUpgradeDuringIdleRecompileRetriesNewVersion checks that when an
// idle-reaped plugin starts reloading its .wasm file and a concurrent upgrade
// closes it and deletes the old .wasm file, (*Manager).withSource observes
// plugin.ErrClosed and transparently retries on the new version.
func TestUpgradeDuringIdleRecompileRetriesNewVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
	site := &lifecycleSite{}
	const idleTimeout = 50 * time.Millisecond
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:    plugintest.CacheDir(t),
		SharedCache: true,
		IdleTimeout: idleTimeout,
		Transport:   plugintest.Site(t, site.handler()),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })

	pluginDir := filepath.Join(dir, "plugins")
	m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: pluginDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	v1 := plugintest.Fiction(t, nil)
	v2 := plugintest.Fiction(t, map[string]string{
		"version": "1.1.0",
		"api":     "https://api-v2.fiction.test",
		"hosts":   "api-v2.fiction.test",
	})
	inst1, err := m.InstallFile(ctx, v1)
	if err != nil {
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

	// Wait > 6x IdleTimeout so the reaper drops v1's idle instance and compiled module.
	time.Sleep(8 * idleTimeout)

	loaderEntered := make(chan struct{})
	releaseLoader := make(chan struct{})
	var enterOnce sync.Once
	if err := sources.WrapPluginLoader(ctx, m, "fiction", func() {
		enterOnce.Do(func() { close(loaderEntered) })
		<-releaseLoader
	}); err != nil {
		t.Fatal(err)
	}

	v1Before := site.v1Lists.Load()
	v2Before := site.v2Lists.Load()

	type pageCountRes struct {
		n   int
		err error
	}
	resCh := make(chan pageCountRes, 1)
	go func() {
		n, callErr := m.PageCount(ctx, ch)
		resCh <- pageCountRes{n: n, err: callErr}
	}()

	<-loaderEntered

	if _, err := m.InstallFile(ctx, v2); err != nil {
		close(releaseLoader)
		t.Fatalf("upgrade to v2: %v", err)
	}
	oldPath := filepath.Join(pluginDir, plugin.ModuleFilename(inst1.Record.ID, inst1.Record.SHA256))
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		close(releaseLoader)
		t.Fatalf("old v1 module file %s still exists after upgrade: %v", oldPath, err)
	}

	close(releaseLoader)

	res := <-resCh
	if res.err != nil || res.n != 4 {
		t.Fatalf("PageCount during concurrent upgrade = (%d, %v), want (4, nil)", res.n, res.err)
	}
	if got := site.v1Lists.Load(); got != v1Before {
		t.Fatalf("v1 chapter list hits = %d, want %d (v1 must not execute)", got, v1Before)
	}
	if got := site.v2Lists.Load(); got != v2Before+1 {
		t.Fatalf("v2 chapter list hits = %d, want %d", got, v2Before+1)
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

	t.Run("cached_cover_survives_upgrade_and_uninstall", func(t *testing.T) {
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
			reqs.Add(1)
			if r.Header.Get("X-Fiction") != "1" {
				http.Error(w, "hotlink forbidden", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png("v1-cover.png"))
		}
		site.onCover.Store(&handler)

		// Warm the cover cache under v1.
		im, err := m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("initial Cover = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v1-cover.png")) {
			t.Fatalf("initial Cover = %q, want %q", got, string(png("v1-cover.png")))
		}
		if reqs.Load() != 1 {
			t.Fatalf("initial cover requests = %d, want 1", reqs.Load())
		}

		// Upgrade to 1.1.0 (same cover URL): must still hit the cached cover.
		if _, err := m.InstallFile(ctx, v2); err != nil {
			t.Fatal(err)
		}
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("Cover after upgrade = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v1-cover.png")) {
			t.Fatalf("Cover after upgrade = %q, want %q", got, string(png("v1-cover.png")))
		}
		if reqs.Load() != 1 {
			t.Fatalf("cover requests after upgrade = %d, want 1 (cache invalidated on upgrade)", reqs.Load())
		}

		// Uninstall plugin: must still hit the cached cover instead of re-fetching
		// without source headers (which would fail with 403 on anti-hotlink sites).
		if err := m.Uninstall(ctx, "fiction"); err != nil {
			t.Fatal(err)
		}
		im, err = m.Cover(ctx, mangaID)
		if err != nil {
			t.Fatalf("Cover after uninstall = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v1-cover.png")) {
			t.Fatalf("Cover after uninstall = %q, want %q", got, string(png("v1-cover.png")))
		}
		if reqs.Load() != 1 {
			t.Fatalf("cover requests after uninstall = %d, want 1 (cache invalidated on uninstall)", reqs.Load())
		}
	})
}

// TestSourceKeyRenameUpgradeIsolatesFlightsBySourceID verifies that when a
// plugin upgrade renames sourceKey via MihonIDs (creating a new SourceID whose
// prefGen starts at 1, colliding with the old SourceID's in-flight prefGen=1),
// post-upgrade Cover, PageImage, and PageCount calls do not join the blocked
// v1 flights, independently fetch from v2, and are not poisoned when v1
// finishes late.
func TestSourceKeyRenameUpgradeIsolatesFlightsBySourceID(t *testing.T) {
	t.Parallel()

	v1 := plugintest.Fiction(t, map[string]string{
		"version":   "1.0.0",
		"sourceKey": "fiction",
		"mihonIDs":  "42",
	})
	v2Rename := plugintest.Fiction(t, map[string]string{
		"version":      "1.1.0",
		"sourceKey":    "renamed",
		"mihonIDs":     "42",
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

	t.Run("cover", func(t *testing.T) {
		t.Parallel()
		ctx, db, m, site := newLifecycleEnv(t, true)
		if _, err := m.InstallFile(ctx, v1); err != nil {
			t.Fatal(err)
		}
		oldSrcID := findSourceID(t, ctx, db, "fiction")
		manga, _, err := m.Browse(ctx, oldSrcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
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
			w.Header().Set("Content-Type", "image/png")
			if r.Header.Get("Referer") == "https://api-v2.fiction.test/" {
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

		// Rename-upgrade while v1 cover is still blocked: new SourceID gets
		// prefGen=1, matching v1's in-flight prefGen=1.
		if _, err := m.InstallFile(ctx, v2Rename); err != nil {
			t.Fatal(err)
		}
		newSrcID := findSourceID(t, ctx, db, "renamed")
		if newSrcID == oldSrcID {
			t.Fatalf("expected remapSource to allocate a new SourceID, got %d == %d", newSrcID, oldSrcID)
		}

		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		im, err := m.Cover(readCtx, mangaID)
		if err != nil {
			t.Fatalf("Cover after sourceKey rename upgrade = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-cover.png")) {
			t.Fatalf("Cover after sourceKey rename upgrade = %q, want %q", got, string(png("v2-cover.png")))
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

	t.Run("page_image", func(t *testing.T) {
		t.Parallel()
		ctx, db, m, site := newLifecycleEnv(t, true)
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

		v1Started := make(chan struct{})
		v1Release := make(chan struct{})
		var releaseOnce sync.Once
		releaseV1 := func() { releaseOnce.Do(func() { close(v1Release) }) }
		t.Cleanup(releaseV1)

		hold := func() {
			close(v1Started)
			<-v1Release
		}
		site.onImage.Store(&hold)

		oldDone := make(chan struct{})
		go func() {
			defer close(oldDone)
			if im, err := m.PageImage(ctx, ch, 0); err == nil {
				im.Close()
			}
		}()
		t.Cleanup(func() {
			releaseV1()
			waitCh(t, oldDone, "v1 page image goroutine to exit")
		})

		waitCh(t, v1Started, "v1 page image request to start")

		if _, err := m.InstallFile(ctx, v2Rename); err != nil {
			t.Fatal(err)
		}
		newSrcID := findSourceID(t, ctx, db, "renamed")
		if newSrcID == oldSrcID {
			t.Fatalf("expected remapSource to allocate a new SourceID, got %d == %d", newSrcID, oldSrcID)
		}

		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		im, err := m.PageImage(readCtx, ch, 0)
		if err != nil {
			t.Fatalf("PageImage after sourceKey rename upgrade = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-p0.png")) {
			t.Fatalf("PageImage after sourceKey rename upgrade = %q, want %q", got, string(png("v2-p0.png")))
		}
		if got := site.v2Lists.Load(); got != 1 {
			t.Fatalf("v2 page list calls = %d, want 1", got)
		}
		if got := site.header("v2-p0.png", "Referer"); got != "https://api-v2.fiction.test/" {
			t.Fatalf("v2 page Referer = %q, want %q", got, "https://api-v2.fiction.test/")
		}

		// Release stale v1 page image so it finishes late after v2 has cached.
		releaseV1()
		waitCh(t, oldDone, "late v1 page image to finish")

		// Subsequent PageImage must hit the disk cache and still return v2's page.
		im, err = m.PageImage(ctx, ch, 0)
		if err != nil {
			t.Fatalf("cached PageImage after late v1 = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-p0.png")) {
			t.Fatalf("cached PageImage after late v1 = %q, want %q (cache poisoned by v1)", got, string(png("v2-p0.png")))
		}
		if got := site.v2Lists.Load(); got != 1 {
			t.Fatalf("cached PageImage triggered extra v2 page list call: got %d, want 1", got)
		}
	})

	t.Run("page_count", func(t *testing.T) {
		t.Parallel()
		ctx, db, m, site := newLifecycleEnv(t, true)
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

		v1Started := make(chan struct{})
		v1Release := make(chan struct{})
		var releaseOnce sync.Once
		releaseV1 := func() { releaseOnce.Do(func() { close(v1Release) }) }
		t.Cleanup(releaseV1)

		hold := func() {
			close(v1Started)
			<-v1Release
		}
		site.onV1Chapter.Store(&hold)

		oldDone := make(chan struct{})
		go func() {
			defer close(oldDone)
			_, _ = m.PageCount(ctx, ch)
		}()
		t.Cleanup(func() {
			releaseV1()
			waitCh(t, oldDone, "v1 page count goroutine to exit")
		})

		waitCh(t, v1Started, "v1 chapter page list request to start")

		if _, err := m.InstallFile(ctx, v2Rename); err != nil {
			t.Fatal(err)
		}
		newSrcID := findSourceID(t, ctx, db, "renamed")
		if newSrcID == oldSrcID {
			t.Fatalf("expected remapSource to allocate a new SourceID, got %d == %d", newSrcID, oldSrcID)
		}

		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		n, err := m.PageCount(readCtx, ch)
		if err != nil {
			t.Fatalf("PageCount after sourceKey rename upgrade = %v", err)
		}
		if n != 4 {
			t.Fatalf("PageCount after sourceKey rename upgrade = %d, want 4", n)
		}
		if got := site.v2Lists.Load(); got != 1 {
			t.Fatalf("v2 page list calls = %d, want 1", got)
		}

		// Release stale v1 page list so it finishes late after v2 has cached.
		releaseV1()
		waitCh(t, oldDone, "late v1 page count to finish")

		// Subsequent PageCount and PageImage must keep v2's list and pages.
		if n, err := m.PageCount(ctx, ch); err != nil || n != 4 {
			t.Fatalf("cached PageCount after late v1 = %d, %v; want 4", n, err)
		}
		if got := site.v2Lists.Load(); got != 1 {
			t.Fatalf("cached PageCount triggered extra v2 page list call: got %d, want 1", got)
		}
		im, err := m.PageImage(ctx, ch, 0)
		if err != nil {
			t.Fatalf("PageImage after late v1 page list = %v", err)
		}
		if got := readPageBody(t, im); got != string(png("v2-p0.png")) {
			t.Fatalf("PageImage after late v1 page list = %q, want %q", got, string(png("v2-p0.png")))
		}
	})
}
