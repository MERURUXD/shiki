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
	// onDetail, if set, runs once while v1 waits for a manga's details.
	onDetail atomic.Pointer[func()]
	// onImage, if set, runs once before a page image is answered.
	onImage atomic.Pointer[func()]
	// onCover, if set, handles cover.png requests instead of the default response.
	onCover atomic.Pointer[func(w http.ResponseWriter, r *http.Request)]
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
}
