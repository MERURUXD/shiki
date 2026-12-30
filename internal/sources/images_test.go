package sources_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	stdpng "image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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

func png(name string) []byte { return []byte("\x89PNG\r\n\x1a\n" + name) }

// imageSite fakes a site whose page URLs carry a generation that expires
// when gen moves on, like signed CDN links.
type imageSite struct {
	gen         atomic.Int32
	lists       atomic.Int32
	mu          sync.Mutex
	hits        map[string]int
	headers     map[string]http.Header
	pages       atomic.Int32
	chapters    atomic.Int32 // listed as c1, c2, …
	detail      atomic.Pointer[string]
	emptyPages  atomic.Bool
	comments    atomic.Bool
	gateChapter atomic.Bool
	chapEntered chan struct{}
	chapRelease chan struct{}
	imageType   atomic.Pointer[string]
	// slowDetail makes details take a while and records the most
	// requests for them in flight at once.
	slowDetail         atomic.Bool
	inDetail, maxInDet atomic.Int32
	alwaysNo           atomic.Bool
	// gated holds image requests until gate closes or the request ends;
	// dropped counts those that ended first.
	gated   atomic.Bool
	gate    chan struct{}
	dropped atomic.Int32
	// pageSize pads pages to that many bytes, for benchmarks.
	pageSize int
	// latency, when set, delays each image response by what it returns
	// for the file, as a remote host would.
	latency func(file string) time.Duration
	// inImage counts image requests in flight; maxInImage is the most
	// seen at once.
	inImage, maxInImage atomic.Int32
}

func (s *imageSite) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET api.fiction.test/list", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":"1","title":"甲","cover":"https://img.fiction.test/cover.png"}]}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1", func(w http.ResponseWriter, r *http.Request) {
		if s.slowDetail.Load() {
			n := s.inDetail.Add(1)
			defer s.inDetail.Add(-1)
			for m := s.maxInDet.Load(); n > m && !s.maxInDet.CompareAndSwap(m, n); m = s.maxInDet.Load() {
			}
			time.Sleep(50 * time.Millisecond)
		}
		if detail := s.detail.Load(); detail != nil {
			fmt.Fprint(w, *detail)
			return
		}
		fmt.Fprint(w, `{"id":"1","title":"甲","cover":"https://img.fiction.test/cover.png"}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
		var chs []string
		for i := range s.chapters.Load() {
			chs = append(chs, fmt.Sprintf(`{"id":"c%d","name":"第%d话"}`, i+1, i+1))
		}
		fmt.Fprintf(w, `{"chapters":[%s]}`, strings.Join(chs, ","))
	})
	mux.HandleFunc("GET api.fiction.test/chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.lists.Add(1)
		if s.gateChapter.CompareAndSwap(true, false) {
			close(s.chapEntered)
			<-s.chapRelease
		}
		if s.emptyPages.Load() {
			fmt.Fprint(w, `{"images":[]}`)
			return
		}
		var urls []string
		for i := range s.pages.Load() {
			urls = append(urls, fmt.Sprintf(`"https://img.fiction.test/p%d.png?gen=%d"`, i, s.gen.Load()))
		}
		if s.comments.Load() {
			fmt.Fprintf(w, `{"images":[%s],"comments":["第一条吐槽","第二条吐槽"]}`, strings.Join(urls, ","))
			return
		}
		fmt.Fprintf(w, `{"images":[%s]}`, strings.Join(urls, ","))
	})
	mux.HandleFunc("GET img.fiction.test/{file}", func(w http.ResponseWriter, r *http.Request) {
		f := r.PathValue("file")
		s.mu.Lock()
		s.hits[f]++
		s.headers[f] = r.Header.Clone()
		s.mu.Unlock()
		n := s.inImage.Add(1)
		defer s.inImage.Add(-1)
		for m := s.maxInImage.Load(); n > m && !s.maxInImage.CompareAndSwap(m, n); m = s.maxInImage.Load() {
		}
		if s.latency != nil {
			time.Sleep(s.latency(f))
		}
		if s.gated.Load() {
			select {
			case <-s.gate:
			case <-r.Context().Done():
				s.dropped.Add(1)
				return
			}
		}
		switch {
		case f == "page.html":
			fmt.Fprint(w, "<html><body>blocked</body></html>")
		case s.alwaysNo.Load(), r.URL.Query().Has("gen") && r.URL.Query().Get("gen") != fmt.Sprint(s.gen.Load()):
			http.Error(w, "expired", http.StatusForbidden)
		case s.imageType.Load() != nil:
			w.Header().Set("Content-Type", *s.imageType.Load())
			w.Write([]byte{0xff, 0x00, 0x42})
		case s.pageSize > 0:
			b := png(f)
			b = append(b, make([]byte, max(0, s.pageSize-len(b)))...)
			w.Header().Set("Content-Length", fmt.Sprint(len(b)))
			w.Write(b)
		default:
			w.Write(png(f))
		}
	})
	return mux
}

func (s *imageSite) header(f string) http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headers[f]
}

func (s *imageSite) hit(f string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[f]
}

type imageEnv struct {
	*env
	cfg     sources.Config
	site    *imageSite
	cache   *images.Cache
	chapter model.ChapterID
	manga   model.MangaID
}

// newImageEnv installs the fiction plugin against imageSite and refreshes
// one manga with one chapter of the given pages. withCache false leaves
// the manager without a cache, which also turns prefetch off.
func newImageEnv(t testing.TB, pages int, withCache bool) *imageEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
	site := &imageSite{hits: map[string]int{}, headers: map[string]http.Header{}, gate: make(chan struct{})}
	site.pages.Store(int32(pages))
	site.gen.Store(1)
	site.chapters.Store(1)
	rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true, Transport: plugintest.Site(t, site.handler())})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })
	var cache *images.Cache
	if withCache {
		if cache, err = images.Open(filepath.Join(dir, "images"), 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	cfg := sources.Config{DB: db, Runtime: rt, Dir: filepath.Join(dir, "plugins"), Images: cache, Downloads: filepath.Join(dir, "downloads")}
	m, err := sources.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	e := &imageEnv{env: &env{ctx: ctx, db: db, rt: rt, m: m, dir: dir}, cfg: cfg, site: site, cache: cache}
	if _, err := m.InstallFile(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	list, _, err := m.Browse(ctx, e.sourceID(t, "fiction"), sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil {
		t.Fatal(err)
	}
	e.manga = list[0].ID
	if _, err := m.Refresh(ctx, e.manga); err != nil {
		t.Fatal(err)
	}
	chs, _ := db.Chapters(ctx, e.manga)
	e.chapter = chs[0].ID
	return e
}

func readImage(t *testing.T) func(*images.Image, error) (string, string) {
	return func(im *images.Image, err error) (string, string) {
		t.Helper()
		return readImageOK(t, im, err)
	}
}

func readImageOK(t *testing.T, im *images.Image, err error) (string, string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer im.Close()
	b, err := io.ReadAll(im.Body)
	if err != nil {
		t.Fatal(err)
	}
	if im.ETag != images.ETag(b) {
		t.Errorf("etag %s does not match the bytes", im.ETag)
	}
	return string(b), im.ContentType
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPageImagesAreCachedAndPrefetched(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 5, true)
	body, ct := readImage(t)(e.m.PageImage(e.ctx, e.chapter, 0))
	if body != string(png("p0.png")) || ct != "image/png" {
		t.Fatalf("page 0 = %q %s", body, ct)
	}
	h := e.site.header("p0.png")
	// Page headers win over the source's image headers, which fill in the
	// rest; nothing of Shiki's caller reaches the site.
	if h.Get("Referer") != "https://api.fiction.test/" || h.Get("X-Fiction") != "1" || h.Get("Authorization") != "" || h.Get("Cookie") != "" {
		t.Fatalf("image request headers %v", h)
	}
	if c, _ := e.db.Chapter(e.ctx, e.chapter); c.PageCount != 5 {
		t.Fatalf("page count %d", c.PageCount)
	}
	waitFor(t, "prefetch of pages 1-3", func() bool {
		return e.site.hit("p1.png") == 1 && e.site.hit("p2.png") == 1 && e.site.hit("p3.png") == 1
	})
	if e.site.hit("p4.png") != 0 {
		t.Fatal("prefetched past the window")
	}
	waitFor(t, "prefetched pages cached", func() bool { return e.cache.Size() > 0 })
	for i := range 4 {
		body, _ := readImage(t)(e.m.PageImage(e.ctx, e.chapter, i))
		if body != string(png(fmt.Sprintf("p%d.png", i))) {
			t.Fatalf("page %d = %q", i, body)
		}
	}
	if e.site.hit("p0.png") != 1 || e.site.hit("p1.png") != 1 {
		t.Fatal("cached pages were fetched again")
	}
	if e.site.lists.Load() != 1 {
		t.Fatalf("page list fetched %d times", e.site.lists.Load())
	}
	if _, err := e.m.PageImage(e.ctx, e.chapter, 9); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("page past the end: %v", err)
	}
}

// TestPageCachedMeanwhileIsNotFetchedAgain: a reader that misses the
// cache while another call for the page is finishing takes the page that
// call stored instead of fetching it a second time.
func TestPageCachedMeanwhileIsNotFetchedAgain(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 2, true)
	last := 1 // nothing to prefetch after it
	var other atomic.Bool
	sources.SetAfterCacheMiss(e.m, func() {
		if other.Swap(true) {
			return
		}
		// Another reader fetches, stores and finishes the page.
		if body, _ := readImage(t)(e.m.PageImage(e.ctx, e.chapter, last)); body != string(png("p1.png")) {
			t.Errorf("other reader got %q", body)
		}
	})
	body, _ := readImage(t)(e.m.PageImage(e.ctx, e.chapter, last))
	if body != string(png("p1.png")) {
		t.Fatalf("page = %q", body)
	}
	if n := e.site.hit("p1.png"); n != 1 {
		t.Fatalf("page fetched %d times, want 1", n)
	}
}

func TestEmptyPageListIsRetried(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 2, false)
	e.site.emptyPages.Store(true)
	if _, err := e.m.PageCount(e.ctx, e.chapter); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("empty list: %v", err)
	}
	e.site.emptyPages.Store(false)
	if got, err := e.m.PageCount(e.ctx, e.chapter); err != nil || got != 2 || e.site.lists.Load() != 2 {
		t.Fatalf("page list did not recover: count %d, calls %d, %v", got, e.site.lists.Load(), err)
	}
}

func TestExpiredPageURLsRefreshTheList(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 2, false)
	readImage(t)(e.m.PageImage(e.ctx, e.chapter, 0))
	e.site.gen.Store(2) // the URLs handed out so far expire
	body, _ := readImage(t)(e.m.PageImage(e.ctx, e.chapter, 1))
	if body != string(png("p1.png")) || e.site.lists.Load() != 2 || e.site.hit("p1.png") != 2 {
		t.Fatalf("page 1 = %q after %d lists, %d hits", body, e.site.lists.Load(), e.site.hit("p1.png"))
	}

	// A site that keeps refusing fails after one fresh list, and the
	// error tells what failed without the signed URL.
	e.site.alwaysNo.Store(true)
	e.site.gen.Store(3)
	_, err := e.m.PageImage(e.ctx, e.chapter, 0)
	var ie *sources.ImageError
	if !errors.As(err, &ie) || ie.Status != http.StatusForbidden || e.site.lists.Load() != 3 {
		t.Fatalf("refused page: %v after %d lists", err, e.site.lists.Load())
	}
	if msg := err.Error(); strings.Contains(msg, "gen=") || strings.Contains(msg, "fiction.test") {
		t.Fatalf("error leaks the image URL: %s", msg)
	}
}

func TestCovers(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, true)
	body, ct := readImage(t)(e.m.Cover(e.ctx, e.manga))
	if body != string(png("cover.png")) || ct != "image/png" || e.site.header("cover.png").Get("X-Fiction") != "1" {
		t.Fatalf("cover = %q %s, headers %v", body, ct, e.site.header("cover.png"))
	}
	readImage(t)(e.m.Cover(e.ctx, e.manga))
	if e.site.hit("cover.png") != 1 {
		t.Fatal("cover fetched twice")
	}

	// A cover that is not an image is refused and not cached.
	set := func(u string) model.MangaID {
		ms, err := e.db.AddBrowsedManga(e.ctx, e.sourceID(t, "fiction"), []model.MangaInfo{{URL: "/m/" + u, Title: "封面 " + u, ThumbnailURL: u}})
		if err != nil {
			t.Fatal(err)
		}
		return ms[0].ID
	}
	html := set("https://img.fiction.test/page.html")
	for range 2 {
		if _, err := e.m.Cover(e.ctx, html); err == nil || !strings.Contains(err.Error(), "not an image") {
			t.Fatalf("html cover: %v", err)
		}
	}
	if e.site.hit("page.html") != 2 {
		t.Fatal("a refused cover was cached")
	}
	for _, u := range []string{"file:///etc/passwd", "ftp://img.fiction.test/x.png", "/relative.png"} {
		if _, err := e.m.Cover(e.ctx, set(u)); err == nil {
			t.Errorf("cover %q was fetched", u)
		}
	}
	if _, err := e.m.Cover(e.ctx, set("")); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("manga without cover: %v", err)
	}
}

// TestImageDialGuard uses the production transport: image URLs come from
// plugins and imported backups, so they must not reach local addresses.
func TestImageDialGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
	var reached atomic.Bool
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		w.Write(png("secret"))
	}))
	defer local.Close()
	rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(t), SharedCache: true})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	m, err := sources.New(sources.Config{DB: db, Runtime: rt, Dir: filepath.Join(dir, "plugins")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.InstallFile(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	all, _ := db.Sources(ctx)
	ms, err := db.AddBrowsedManga(ctx, all[0].ID, []model.MangaInfo{{URL: "/m/x", Title: "x", ThumbnailURL: local.URL + "/c.png"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Cover(ctx, ms[0].ID); err == nil || reached.Load() {
		t.Fatalf("loopback cover fetched: %v, reached %v", err, reached.Load())
	}
}

func TestTextPageRenderedAndSettingsInvalidatePageList(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, true)
	e.site.comments.Store(true)

	// Page 0 is the normal image; page 1 is the rendered comment text page.
	im, err := e.m.PageImage(e.ctx, e.chapter, 1)
	if err != nil {
		t.Fatalf("PageImage(text page): %v", err)
	}
	defer im.Close()
	if im.ContentType != "image/png" {
		t.Fatalf("content type = %q, want image/png", im.ContentType)
	}
	raw, err := io.ReadAll(im.Body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stdpng.Decode(bytes.NewReader(raw)); err != nil {
		t.Fatalf("rendered text page is not valid PNG: %v", err)
	}

	// Changing a source preference invalidates the cached page list so the
	// next page count / fetch reflects the updated preference immediately.
	e.site.comments.Store(false)
	all, err := e.db.Sources(e.ctx)
	if err != nil || len(all) == 0 {
		t.Fatalf("sources = %v, %v", all, err)
	}
	v := "b"
	if err := e.m.SetSettings(e.ctx, all[0].ID, map[string]*string{"mirror": &v}); err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
	n, err := e.m.PageCount(e.ctx, e.chapter)
	if err != nil {
		t.Fatalf("PageCount: %v", err)
	}
	if n != 1 {
		t.Fatalf("page count after SetSettings = %d, want 1", n)
	}
	// The previously cached comment page must not be served after SetSettings.
	if _, err := e.m.PageImage(e.ctx, e.chapter, 1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("PageImage(removed comment page) = %v, want ErrNotFound", err)
	}
}

func TestInFlightPageListFencedBySetSettings(t *testing.T) {
	t.Parallel()
	e := newImageEnv(t, 1, true)
	e.site.comments.Store(true)
	e.site.chapEntered = make(chan struct{})
	e.site.chapRelease = make(chan struct{})
	e.site.gateChapter.Store(true)

	// Start a PageCount under the old settings and pause it mid-flight.
	oldDone := make(chan int, 1)
	go func() {
		n, _ := e.m.PageCount(e.ctx, e.chapter)
		oldDone <- n
	}()
	<-e.site.chapEntered

	// Change source settings while the old fetch is in flight.
	e.site.comments.Store(false)
	all, err := e.db.Sources(e.ctx)
	if err != nil || len(all) == 0 {
		t.Fatalf("sources = %v, %v", all, err)
	}
	v := "b"
	if err := e.m.SetSettings(e.ctx, all[0].ID, map[string]*string{"mirror": &v}); err != nil {
		t.Fatalf("SetSettings: %v", err)
	}

	// Release the stale in-flight request and wait for it to finish.
	close(e.site.chapRelease)
	<-oldDone

	// A new call must not see the stale list published by the obsolete flight.
	n, err := e.m.PageCount(e.ctx, e.chapter)
	if err != nil {
		t.Fatalf("PageCount after concurrent SetSettings: %v", err)
	}
	if n != 1 {
		t.Fatalf("page count = %d, want 1 (stale in-flight list leaked)", n)
	}
}

func TestFlightDetachedLimitsOnCancel(t *testing.T) {
	const (
		totalPages  = 30
		maxDetached = 4
	)
	for _, tc := range []struct {
		name        string
		withCache   bool
		wantMaxAct  int32
		wantMinDrop int32
	}{
		{"with_cache", true, maxDetached, totalPages - maxDetached},
		{"without_cache", false, 0, totalPages},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newImageEnv(t, totalPages, tc.withCache)
			e.site.pageSize = 256 << 10
			// Warm the page list so all 30 requests hit image fetches directly.
			if n, err := e.m.PageCount(e.ctx, e.chapter); err != nil || n != totalPages {
				t.Fatalf("PageCount = %d, %v", n, err)
			}

			runtime.GC()
			var beforeMem runtime.MemStats
			runtime.ReadMemStats(&beforeMem)
			baseGoroutines := runtime.NumGoroutine()

			e.site.gated.Store(true)
			defer func() {
				e.site.gated.Store(false)
				close(e.site.gate)
			}()

			var wg sync.WaitGroup
			cancels := make([]context.CancelFunc, totalPages)
			for i := range totalPages {
				reqCtx, cancel := context.WithCancel(e.ctx)
				cancels[i] = cancel
				wg.Add(1)
				go func(page int) {
					defer wg.Done()
					if _, err := e.m.PageImage(reqCtx, e.chapter, page); !errors.Is(err, context.Canceled) {
						t.Errorf("page %d: got %v, want context.Canceled", page, err)
					}
				}(i)
			}

			waitFor(t, "all 30 image requests in flight", func() bool {
				return e.site.inImage.Load() == totalPages
			})

			for _, cancel := range cancels {
				cancel()
			}
			wg.Wait()

			time.Sleep(300 * time.Millisecond)

			active := e.site.inImage.Load()
			dropped := e.site.dropped.Load()
			runtime.GC()
			var afterMem runtime.MemStats
			runtime.ReadMemStats(&afterMem)
			afterGoroutines := runtime.NumGoroutine()
			heapDelta := int64(afterMem.HeapAlloc) - int64(beforeMem.HeapAlloc)

			t.Logf("withCache=%v after 30 cancels + 300ms idle: active=%d dropped=%d goroutines=%d->%d (%+d) heapDelta=%+d B",
				tc.withCache, active, dropped, baseGoroutines, afterGoroutines, afterGoroutines-baseGoroutines, heapDelta)

			if active > tc.wantMaxAct {
				t.Errorf("active upstream requests = %d, want <= %d", active, tc.wantMaxAct)
			}
			if dropped < tc.wantMinDrop {
				t.Errorf("dropped upstream requests = %d, want >= %d", dropped, tc.wantMinDrop)
			}
		})
	}
}

func TestFlightDetachedCachePopulateAndUncachedCoverCancel(t *testing.T) {
	t.Parallel()
	t.Run("with_cache_detached_fetch_populates_cache", func(t *testing.T) {
		e := newImageEnv(t, 1, true)
		if n, err := e.m.PageCount(e.ctx, e.chapter); err != nil || n != 1 {
			t.Fatalf("PageCount = %d, %v", n, err)
		}

		e.site.gated.Store(true)
		gateClosed := false
		defer func() {
			e.site.gated.Store(false)
			if !gateClosed {
				close(e.site.gate)
			}
		}()

		reqCtx, cancel := context.WithCancel(e.ctx)
		done := make(chan error, 1)
		go func() {
			_, err := e.m.PageImage(reqCtx, e.chapter, 0)
			done <- err
		}()
		waitFor(t, "page request in flight", func() bool {
			return e.site.inImage.Load() == 1
		})

		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("PageImage err = %v, want context.Canceled", err)
		}

		e.site.gated.Store(false)
		close(e.site.gate)
		gateClosed = true

		waitFor(t, "detached fetch finishes and populates cache", func() bool {
			return e.site.inImage.Load() == 0
		})
		if got := e.site.dropped.Load(); got != 0 {
			t.Fatalf("dropped = %d, want 0", got)
		}

		im, err := e.m.PageImage(e.ctx, e.chapter, 0)
		if err != nil {
			t.Fatalf("returning reader PageImage: %v", err)
		}
		if im != nil {
			im.Close()
		}
		e.site.mu.Lock()
		hits := e.site.hits["p0.png"]
		e.site.mu.Unlock()
		if hits != 1 {
			t.Fatalf("p0.png upstream hits = %d, want 1 (should hit cache)", hits)
		}
	})

	t.Run("without_cache_cover_cancels_immediately", func(t *testing.T) {
		e := newImageEnv(t, 1, false)
		e.site.gated.Store(true)
		defer func() {
			e.site.gated.Store(false)
			close(e.site.gate)
		}()

		reqCtx, cancel := context.WithCancel(e.ctx)
		done := make(chan error, 1)
		go func() {
			_, err := e.m.Cover(reqCtx, e.manga)
			done <- err
		}()
		waitFor(t, "cover request in flight", func() bool {
			return e.site.inImage.Load() == 1
		})
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Cover err = %v, want context.Canceled", err)
		}
		waitFor(t, "uncached cover request dropped", func() bool {
			return e.site.inImage.Load() == 0 && e.site.dropped.Load() == 1
		})
	})
}

func buildHeaderMergePlugin(t *testing.T) []byte {
	t.Helper()
	sdkDir, err := filepath.Abs(filepath.Join("..", "..", "sdk"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	goMod := fmt.Sprintf(`module shiki.test/headermerge

go 1.27.3

require github.com/MERURUXD/shiki/sdk v0.0.0

replace github.com/MERURUXD/shiki/sdk => %s
`, filepath.ToSlash(sdkDir))
	mainGo := `package main

import (
	"fmt"

	"github.com/MERURUXD/shiki/sdk"
)

func init() {
	sdk.Register(sdk.Plugin{
		ID:      "headermerge",
		Version: "1.0.0",
		Sources: []sdk.Source{pageHeaderSource{}, dupCoverHeaderSource{}},
	})
}

func main() {}

type pageHeaderSource struct{}

func (pageHeaderSource) Info() sdk.SourceInfo {
	return sdk.SourceInfo{
		Key:  "headermerge",
		Name: "请求头合并测试",
		Lang: "zh",
		ImageHeaders: map[string]string{
			"Referer":   "https://source-default.example/",
			"X-Fiction": "1",
		},
	}
}

func (pageHeaderSource) Popular(*sdk.Env, int) (sdk.MangaPage, error) {
	return sdk.MangaPage{
		Manga: []sdk.Manga{{
			URL:          "/m/1",
			Title:        "测试漫画",
			ThumbnailURL: "https://img.headermerge.test/cover.png",
		}},
	}, nil
}

func (pageHeaderSource) Latest(*sdk.Env, int) (sdk.MangaPage, error) {
	return sdk.MangaPage{}, sdk.ErrUnsupported
}

func (pageHeaderSource) Search(*sdk.Env, sdk.SearchQuery) (sdk.MangaPage, error) {
	return sdk.MangaPage{}, nil
}

func (pageHeaderSource) Details(_ *sdk.Env, u string) (sdk.Manga, error) {
	return sdk.Manga{
		URL:          u,
		Title:        "测试漫画",
		ThumbnailURL: "https://img.headermerge.test/cover.png",
	}, nil
}

func (pageHeaderSource) Chapters(*sdk.Env, string) ([]sdk.Chapter, error) {
	return []sdk.Chapter{
		{URL: "/c/case-override", Name: "第1话"},
		{URL: "/c/accept-override", Name: "第2话"},
		{URL: "/c/empty-override", Name: "第3话"},
		{URL: "/c/nil-headers", Name: "第4话"},
	}, nil
}

func (pageHeaderSource) Pages(_ *sdk.Env, chapterURL string) ([]sdk.Page, error) {
	switch chapterURL {
	case "/c/case-override":
		pages := make([]sdk.Page, 12)
		for i := range pages {
			pages[i] = sdk.Page{
				URL:     fmt.Sprintf("https://img.headermerge.test/case-p%d.png", i),
				Headers: map[string]string{"referer": "https://page-override.example/ch/1"},
			}
		}
		return pages, nil
	case "/c/accept-override":
		return []sdk.Page{{
			URL:     "https://img.headermerge.test/accept.png",
			Headers: map[string]string{"accept": "image/webp"},
		}}, nil
	case "/c/empty-override":
		return []sdk.Page{{
			URL:     "https://img.headermerge.test/empty.png",
			Headers: map[string]string{"referer": ""},
		}}, nil
	case "/c/nil-headers":
		return []sdk.Page{{
			URL: "https://img.headermerge.test/nil.png",
		}}, nil
	default:
		return nil, fmt.Errorf("unknown chapter %s", chapterURL)
	}
}

type dupCoverHeaderSource struct{}

func (dupCoverHeaderSource) Info() sdk.SourceInfo {
	return sdk.SourceInfo{
		Key:  "headermerge-dup",
		Name: "重复请求头测试",
		Lang: "zh",
		ImageHeaders: map[string]string{
			"Referer": "https://upper.example/",
			"referer": "https://lower.example/",
		},
	}
}

func (dupCoverHeaderSource) Popular(*sdk.Env, int) (sdk.MangaPage, error) {
	return sdk.MangaPage{
		Manga: []sdk.Manga{{
			URL:          "/m/dup",
			Title:        "重复头漫画",
			ThumbnailURL: "https://img.headermerge.test/dup-cover.png",
		}},
	}, nil
}

func (dupCoverHeaderSource) Latest(*sdk.Env, int) (sdk.MangaPage, error) {
	return sdk.MangaPage{}, sdk.ErrUnsupported
}

func (dupCoverHeaderSource) Search(*sdk.Env, sdk.SearchQuery) (sdk.MangaPage, error) {
	return sdk.MangaPage{}, nil
}

func (dupCoverHeaderSource) Details(_ *sdk.Env, u string) (sdk.Manga, error) {
	return sdk.Manga{
		URL:          u,
		Title:        "重复头漫画",
		ThumbnailURL: "https://img.headermerge.test/dup-cover.png",
	}, nil
}

func (dupCoverHeaderSource) Chapters(*sdk.Env, string) ([]sdk.Chapter, error) {
	return nil, nil
}

func (dupCoverHeaderSource) Pages(*sdk.Env, string) ([]sdk.Page, error) {
	return nil, nil
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o600); err != nil {
		t.Fatal(err)
	}
	return plugintest.Build(t, dir, nil)
}

func TestPageImageHeadersCaseInsensitiveMerge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))

	var (
		mu       sync.Mutex
		recorded = map[string][]http.Header{}
	)
	mux := http.NewServeMux()
	mux.HandleFunc("GET img.headermerge.test/{file}", func(w http.ResponseWriter, r *http.Request) {
		f := r.PathValue("file")
		mu.Lock()
		recorded[f] = append(recorded[f], r.Header.Clone())
		mu.Unlock()
		w.Write(png(f))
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

	// Leave Images nil to disable cache and prefetch so every call hits the image server.
	m, err := sources.New(sources.Config{
		DB:        db,
		Runtime:   rt,
		Dir:       filepath.Join(dir, "plugins"),
		Downloads: filepath.Join(dir, "downloads"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	if _, err := m.InstallFile(ctx, buildHeaderMergePlugin(t)); err != nil {
		t.Fatal(err)
	}
	allSources, err := db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var srcID, dupSrcID model.SourceID
	for _, s := range allSources {
		switch s.Key {
		case "headermerge":
			srcID = s.ID
		case "headermerge-dup":
			dupSrcID = s.ID
		}
	}
	if srcID == 0 || dupSrcID == 0 {
		t.Fatalf("missing test sources: %+v", allSources)
	}

	list, _, err := m.Browse(ctx, srcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil {
		t.Fatal(err)
	}
	mangaID := list[0].ID
	if _, err := m.Refresh(ctx, mangaID); err != nil {
		t.Fatal(err)
	}
	chs, err := db.Chapters(ctx, mangaID)
	if err != nil {
		t.Fatal(err)
	}
	chapterByURL := map[string]model.ChapterID{}
	for _, ch := range chs {
		chapterByURL[ch.URL] = ch.ID
	}

	t.Run("page_image_case_insensitive_override", func(t *testing.T) {
		const attempts = 40
		chID := chapterByURL["/c/case-override"]
		for i := range attempts {
			body, ct := readImage(t)(m.PageImage(ctx, chID, 0))
			if body != string(png("case-p0.png")) || ct != "image/png" {
				t.Fatalf("attempt %d: got %q %s", i, body, ct)
			}
		}
		mu.Lock()
		reqs := append([]http.Header(nil), recorded["case-p0.png"]...)
		mu.Unlock()
		if len(reqs) != attempts {
			t.Fatalf("recorded %d requests for case-p0.png, want %d", len(reqs), attempts)
		}
		for i, h := range reqs {
			if got := h.Get("Referer"); got != "https://page-override.example/ch/1" {
				t.Fatalf("request %d: Referer = %q, want %q", i, got, "https://page-override.example/ch/1")
			}
			if got := h.Get("X-Fiction"); got != "1" {
				t.Fatalf("request %d: X-Fiction = %q, want %q", i, got, "1")
			}
		}
	})

	t.Run("chapter_download_case_insensitive_override", func(t *testing.T) {
		mu.Lock()
		clear(recorded)
		mu.Unlock()
		chID := chapterByURL["/c/case-override"]
		if n, err := m.EnqueueDownloads(ctx, []model.ChapterID{chID}); err != nil || n != 1 {
			t.Fatalf("EnqueueDownloads = %d, %v", n, err)
		}
		waitFor(t, "chapter download done", func() bool {
			d, err := db.Download(ctx, chID)
			return err == nil && d.State == store.DownloadDone
		})
		for p := range 12 {
			file := fmt.Sprintf("case-p%d.png", p)
			mu.Lock()
			reqs := append([]http.Header(nil), recorded[file]...)
			mu.Unlock()
			if len(reqs) != 1 {
				t.Fatalf("recorded %d requests for downloaded %s, want 1", len(reqs), file)
			}
			if got := reqs[0].Get("Referer"); got != "https://page-override.example/ch/1" {
				t.Fatalf("%s: Referer = %q, want %q", file, got, "https://page-override.example/ch/1")
			}
			if got := reqs[0].Get("X-Fiction"); got != "1" {
				t.Fatalf("%s: X-Fiction = %q, want %q", file, got, "1")
			}
		}
	})

	t.Run("lowercase_accept_avoids_default_fallback", func(t *testing.T) {
		chID := chapterByURL["/c/accept-override"]
		readImage(t)(m.PageImage(ctx, chID, 0))
		mu.Lock()
		reqs := append([]http.Header(nil), recorded["accept.png"]...)
		mu.Unlock()
		if len(reqs) != 1 {
			t.Fatalf("recorded %d requests for accept.png, want 1", len(reqs))
		}
		if got := reqs[0].Get("Accept"); got != "image/webp" {
			t.Fatalf("Accept = %q, want %q", got, "image/webp")
		}
		if got := reqs[0].Get("Referer"); got != "https://source-default.example/" {
			t.Fatalf("Referer = %q, want %q", got, "https://source-default.example/")
		}
	})

	t.Run("empty_string_page_header_overrides_source_default", func(t *testing.T) {
		const attempts = 20
		chID := chapterByURL["/c/empty-override"]
		for range attempts {
			readImage(t)(m.PageImage(ctx, chID, 0))
		}
		mu.Lock()
		reqs := append([]http.Header(nil), recorded["empty.png"]...)
		mu.Unlock()
		if len(reqs) != attempts {
			t.Fatalf("recorded %d requests for empty.png, want %d", len(reqs), attempts)
		}
		for i, h := range reqs {
			if got := h.Get("Referer"); got != "" {
				t.Fatalf("request %d: Referer = %q, want empty string", i, got)
			}
			if got := h.Get("X-Fiction"); got != "1" {
				t.Fatalf("request %d: X-Fiction = %q, want %q", i, got, "1")
			}
		}
	})

	t.Run("nil_page_headers_keeps_source_defaults", func(t *testing.T) {
		chID := chapterByURL["/c/nil-headers"]
		readImage(t)(m.PageImage(ctx, chID, 0))
		mu.Lock()
		reqs := append([]http.Header(nil), recorded["nil.png"]...)
		mu.Unlock()
		if len(reqs) != 1 {
			t.Fatalf("recorded %d requests for nil.png, want 1", len(reqs))
		}
		if got := reqs[0].Get("Referer"); got != "https://source-default.example/" {
			t.Fatalf("Referer = %q, want %q", got, "https://source-default.example/")
		}
		if got := reqs[0].Get("X-Fiction"); got != "1" {
			t.Fatalf("X-Fiction = %q, want %q", got, "1")
		}
	})

	t.Run("cover_deterministic_order_with_duplicate_case_keys", func(t *testing.T) {
		dupList, _, err := m.Browse(ctx, dupSrcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		if err != nil {
			t.Fatal(err)
		}
		const attempts = 20
		for range attempts {
			readImage(t)(m.Cover(ctx, dupList[0].ID))
		}
		mu.Lock()
		reqs := append([]http.Header(nil), recorded["dup-cover.png"]...)
		mu.Unlock()
		if len(reqs) != attempts {
			t.Fatalf("recorded %d requests for dup-cover.png, want %d", len(reqs), attempts)
		}
		for i, h := range reqs {
			if got := h.Get("Referer"); got != "https://lower.example/" {
				t.Fatalf("request %d: Referer = %q, want %q", i, got, "https://lower.example/")
			}
		}
	})
}
