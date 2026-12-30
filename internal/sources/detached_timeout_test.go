package sources_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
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

type detachedSite struct {
	chapters atomic.Int32
	pages    atomic.Int32

	gateChapters   atomic.Bool
	chapterGate    chan struct{}
	inChapter      atomic.Int32
	droppedChapter atomic.Int32

	gateImages   atomic.Bool
	imageGate    chan struct{}
	inImage      atomic.Int32
	droppedImage atomic.Int32

	failAll atomic.Bool
}

func newDetachedSite(chapters, pages int) *detachedSite {
	s := &detachedSite{
		chapterGate: make(chan struct{}),
		imageGate:   make(chan struct{}),
	}
	s.chapters.Store(int32(chapters))
	s.pages.Store(int32(pages))
	return s
}

func (s *detachedSite) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET api.fiction.test/list", func(w http.ResponseWriter, r *http.Request) {
		if s.failAll.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"items":[{"id":"1","title":"Fictional Chronicle","cover":"https://img.fiction.test/cover.png"}]}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1", func(w http.ResponseWriter, r *http.Request) {
		if s.failAll.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"id":"1","title":"Fictional Chronicle","cover":"https://img.fiction.test/cover.png"}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
		if s.failAll.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		var chs []string
		for i := range s.chapters.Load() {
			chs = append(chs, fmt.Sprintf(`{"id":"c%d","name":"Chapter %d"}`, i+1, i+1))
		}
		fmt.Fprintf(w, `{"chapters":[%s]}`, strings.Join(chs, ","))
	})
	mux.HandleFunc("GET api.fiction.test/chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		if s.failAll.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		s.inChapter.Add(1)
		defer s.inChapter.Add(-1)
		if s.gateChapters.Load() {
			select {
			case <-s.chapterGate:
			case <-r.Context().Done():
				s.droppedChapter.Add(1)
				return
			}
		}
		var urls []string
		for i := range s.pages.Load() {
			urls = append(urls, fmt.Sprintf(`"https://img.fiction.test/p%d.png"`, i))
		}
		fmt.Fprintf(w, `{"images":[%s]}`, strings.Join(urls, ","))
	})
	mux.HandleFunc("GET img.fiction.test/{file}", func(w http.ResponseWriter, r *http.Request) {
		if s.failAll.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		s.inImage.Add(1)
		defer s.inImage.Add(-1)
		if s.gateImages.Load() {
			select {
			case <-s.imageGate:
			case <-r.Context().Done():
				s.droppedImage.Add(1)
				return
			}
		}
		w.Write(png(r.PathValue("file")))
	})
	return mux
}

type detachedEnv struct {
	ctx      context.Context
	db       *store.DB
	m        *sources.Manager
	site     *detachedSite
	dir      string
	sourceID model.SourceID
	mangaID  model.MangaID
	chapters []model.Chapter
}

func newDetachedEnv(t *testing.T, chapters, pages int) *detachedEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dir, "shiki.db"))
	site := newDetachedSite(chapters, pages)
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:    plugintest.CacheDir(t),
		SharedCache: true,
		Transport:   plugintest.Site(t, site.handler()),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })

	cache, err := images.Open(filepath.Join(dir, "images"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	cfg := sources.Config{
		DB:        db,
		Runtime:   rt,
		Dir:       filepath.Join(dir, "plugins"),
		Images:    cache,
		Downloads: filepath.Join(dir, "downloads"),
	}
	m, err := sources.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	if _, err := m.InstallFile(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs, err := db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var srcID model.SourceID
	for _, src := range srcs {
		if src.Key == "fiction" {
			srcID = src.ID
			break
		}
	}
	if srcID == 0 {
		t.Fatal("fiction source not found")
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
	if len(chs) != chapters {
		t.Fatalf("chapters = %d, want %d", len(chs), chapters)
	}
	return &detachedEnv{
		ctx:      ctx,
		db:       db,
		m:        m,
		site:     site,
		dir:      dir,
		sourceID: srcID,
		mangaID:  mangaID,
		chapters: chs,
	}
}

func TestManagerDefaultDetachedTimeouts(t *testing.T) {
	t.Parallel()
	e := newDetachedEnv(t, 1, 1)
	fetches, lists := sources.DetachedTimeouts(e.m)
	t.Logf("default DetachedTimeouts: fetches=%v lists=%v", fetches, lists)
	if fetches != 15*time.Second {
		t.Errorf("fetches.DetachedTimeout = %v, want %v", fetches, 15*time.Second)
	}
	if lists != 5*time.Second {
		t.Errorf("listFlight.DetachedTimeout = %v, want %v", lists, 5*time.Second)
	}
}

func TestDetachedPageFetchesCancelAfterTimeout(t *testing.T) {
	t.Parallel()
	const pages = 4
	e := newDetachedEnv(t, 1, pages)
	sources.CapDetachedTimeouts(e.m, 80*time.Millisecond, 80*time.Millisecond)

	// Warm page list so PageImage calls enter image fetches directly.
	if n, err := e.m.PageCount(e.ctx, e.chapters[0].ID); err != nil || n != pages {
		t.Fatalf("PageCount = %d, %v", n, err)
	}

	baseGoroutines := runtime.NumGoroutine()
	e.site.gateImages.Store(true)
	defer func() {
		e.site.gateImages.Store(false)
		close(e.site.imageGate)
	}()

	var wg sync.WaitGroup
	cancels := make([]context.CancelFunc, pages)
	for i := range pages {
		reqCtx, cancel := context.WithCancel(e.ctx)
		cancels[i] = cancel
		wg.Add(1)
		go func(page int) {
			defer wg.Done()
			if _, err := e.m.PageImage(reqCtx, e.chapters[0].ID, page); !errors.Is(err, context.Canceled) {
				t.Errorf("page %d: err = %v, want context.Canceled", page, err)
			}
		}(i)
	}

	waitFor(t, "all 4 image fetches in flight", func() bool {
		return e.site.inImage.Load() == pages
	})

	for _, cancel := range cancels {
		cancel()
	}
	wg.Wait()

	// Wait past the capped DetachedTimeout (80ms) for detached fetches to cancel.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if e.site.inImage.Load() == 0 && e.site.droppedImage.Load() == pages {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	active := e.site.inImage.Load()
	dropped := e.site.droppedImage.Load()
	afterGoroutines := runtime.NumGoroutine()
	t.Logf("after 4 canceled PageImage + detached grace: active=%d dropped=%d goroutines=%d->%d (%+d)",
		active, dropped, baseGoroutines, afterGoroutines, afterGoroutines-baseGoroutines)

	if active != 0 {
		t.Errorf("lingering upstream image fetches = %d, want 0", active)
	}
	if dropped != pages {
		t.Errorf("dropped upstream image fetches = %d, want %d", dropped, pages)
	}
}

func TestDetachedPageListsReleasePluginInstancesForBrowse(t *testing.T) {
	t.Parallel()
	// Default plugin MaxInstances is 2; cancelling 2 slow PageCount calls
	// saturates the plugin pool unless listFlight.DetachedTimeout cancels them.
	e := newDetachedEnv(t, 3, 2)
	sources.CapDetachedTimeouts(e.m, 150*time.Millisecond, 150*time.Millisecond)

	e.site.gateChapters.Store(true)
	gateClosed := false
	closeGate := func() {
		if !gateClosed {
			gateClosed = true
			e.site.gateChapters.Store(false)
			close(e.site.chapterGate)
		}
	}
	defer closeGate()

	var wg sync.WaitGroup
	cancels := make([]context.CancelFunc, 2)
	for i := range 2 {
		reqCtx, cancel := context.WithCancel(e.ctx)
		cancels[i] = cancel
		wg.Add(1)
		go func(ch model.ChapterID) {
			defer wg.Done()
			if _, err := e.m.PageCount(reqCtx, ch); !errors.Is(err, context.Canceled) {
				t.Errorf("PageCount(%d): err = %v, want context.Canceled", ch, err)
			}
		}(e.chapters[i].ID)
	}

	waitFor(t, "both PageCount calls occupying plugin instances", func() bool {
		return e.site.inChapter.Load() == 2
	})

	for _, cancel := range cancels {
		cancel()
	}
	wg.Wait()

	// Wait past the capped DetachedTimeout (150ms) for detached pageList calls to cancel.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if e.site.inChapter.Load() == 0 && e.site.droppedChapter.Load() == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	activeLists := e.site.inChapter.Load()
	droppedLists := e.site.droppedChapter.Load()

	browseCtx, browseCancel := context.WithTimeout(e.ctx, 2*time.Second)
	defer browseCancel()
	start := time.Now()
	items, _, browseErr := e.m.Browse(browseCtx, e.sourceID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	elapsed := time.Since(start)

	t.Logf("after 2 canceled PageCount + detached grace: activeLists=%d droppedLists=%d browseErr=%v browseItems=%d browseElapsed=%v",
		activeLists, droppedLists, browseErr, len(items), elapsed)

	if activeLists != 0 {
		t.Errorf("lingering pageList calls = %d, want 0", activeLists)
	}
	if droppedLists != 2 {
		t.Errorf("dropped pageList calls = %d, want 2", droppedLists)
	}
	if browseErr != nil {
		t.Fatalf("foreground Browse failed: %v (elapsed %v)", browseErr, elapsed)
	}
	if len(items) == 0 {
		t.Fatal("foreground Browse returned 0 items")
	}

	// Verify re-entry before DetachedTimeout stops the grace timer and keeps
	// the call alive for the new active caller.
	e.site.gateChapters.Store(true)
	e.site.chapterGate = make(chan struct{})
	gateClosed = false

	reqCtx, cancel := context.WithCancel(e.ctx)
	firstDone := make(chan error, 1)
	go func() {
		_, err := e.m.PageCount(reqCtx, e.chapters[2].ID)
		firstDone <- err
	}()
	waitFor(t, "third PageCount call in flight", func() bool {
		return e.site.inChapter.Load() == 1
	})
	cancel()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller err = %v, want context.Canceled", err)
	}

	// Immediately rejoin with an active caller before the 150ms timeout expires.
	rejoinCount := make(chan int, 1)
	rejoinErr := make(chan error, 1)
	go func() {
		n, err := e.m.PageCount(e.ctx, e.chapters[2].ID)
		rejoinCount <- n
		rejoinErr <- err
	}()

	// Hold past the 150ms detach timeout; the rejoined active call must survive.
	time.Sleep(250 * time.Millisecond)
	if got := e.site.inChapter.Load(); got != 1 {
		t.Fatalf("rejoined PageCount active = %d, want 1", got)
	}
	closeGate()
	if err := <-rejoinErr; err != nil {
		t.Fatalf("rejoined PageCount err = %v", err)
	}
	if got := <-rejoinCount; got != 2 {
		t.Fatalf("rejoined PageCount = %d, want 2", got)
	}
}

func TestDetachedTimeoutPreservesDownloadedChapterRead(t *testing.T) {
	t.Parallel()
	e := newDetachedEnv(t, 2, 2)
	sources.CapDetachedTimeouts(e.m, 80*time.Millisecond, 80*time.Millisecond)

	// Download chapter 0 completely.
	if n, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapters[0].ID}); err != nil || n != 1 {
		t.Fatalf("EnqueueDownloads = %d, %v", n, err)
	}
	var dl store.Download
	waitFor(t, "chapter 0 download finished", func() bool {
		var err error
		dl, err = e.db.Download(e.ctx, e.chapters[0].ID)
		return err == nil && dl.State == store.DownloadDone
	})
	cbzPath := filepath.Join(e.dir, "downloads", dl.File)
	beforeCBZ, err := os.ReadFile(cbzPath)
	if err != nil {
		t.Fatalf("read downloaded CBZ: %v", err)
	}

	// Trigger detached timeout cancellation on chapter 1.
	e.site.gateChapters.Store(true)
	defer func() {
		e.site.gateChapters.Store(false)
		close(e.site.chapterGate)
	}()
	reqCtx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		_, err := e.m.PageCount(reqCtx, e.chapters[1].ID)
		done <- err
	}()
	waitFor(t, "chapter 1 PageCount in flight", func() bool {
		return e.site.inChapter.Load() == 1
	})
	cancel()
	<-done
	waitFor(t, "chapter 1 detached PageCount cancelled", func() bool {
		return e.site.inChapter.Load() == 0
	})

	// Take upstream completely offline; chapter 0 must still read from CBZ intact.
	e.site.failAll.Store(true)
	n, err := e.m.PageCount(e.ctx, e.chapters[0].ID)
	if err != nil || n != 2 {
		t.Fatalf("offline downloaded PageCount = %d, %v; want 2, nil", n, err)
	}
	body, ct := readImage(t)(e.m.PageImage(e.ctx, e.chapters[0].ID, 0))
	if body != string(png("p0.png")) || ct != "image/png" {
		t.Fatalf("offline downloaded PageImage(0) = %q %s", body, ct)
	}
	afterCBZ, err := os.ReadFile(cbzPath)
	if err != nil {
		t.Fatalf("re-read downloaded CBZ: %v", err)
	}
	if !bytes.Equal(beforeCBZ, afterCBZ) {
		t.Fatal("downloaded CBZ bytes changed")
	}
}
