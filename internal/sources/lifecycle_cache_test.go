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
	// onDetail, if set, runs once while v1 waits for a manga's details.
	onDetail atomic.Pointer[func()]
	// onImage, if set, runs once before a page image is answered.
	onImage atomic.Pointer[func()]
}

func (s *lifecycleSite) handler() http.Handler {
	mux := http.NewServeMux()
	for _, host := range []string{"api.fiction.test", "api-v2.fiction.test"} {
		mux.HandleFunc("GET "+host+"/list", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"items":[{"id":"1","title":"甲","cover":"https://img.fiction.test/cover.png"}]}`)
		})
		mux.HandleFunc("GET "+host+"/manga/1", func(w http.ResponseWriter, r *http.Request) {
			if host == "api.fiction.test" {
				if fn := s.onDetail.Swap(nil); fn != nil {
					(*fn)()
				}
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
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
	site := &lifecycleSite{}
	rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true, Transport: plugintest.Site(t, site.handler())})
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
