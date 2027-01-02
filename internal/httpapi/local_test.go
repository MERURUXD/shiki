package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/localcomic"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

func testLocalPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestLocalMediaErrorMappingAndNilSources(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dataDir := t.TempDir()
	base := t.TempDir()
	rootPath := filepath.Join(base, "LocalShelf")
	chapterDir := filepath.Join(rootPath, "FictionalBook", "Ch01")
	if err := os.MkdirAll(chapterDir, 0700); err != nil {
		t.Fatal(err)
	}
	imgBytes := testLocalPNG(t)
	if err := os.WriteFile(filepath.Join(chapterDir, "1.png"), imgBytes, 0600); err != nil {
		t.Fatal(err)
	}

	var lc *localcomic.Manager
	e := newEnv(t, func(cfg *Config) {
		var err error
		lc, err = localcomic.Open(cfg.DB, dataDir, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Explicitly leave cfg.Sources == nil to verify local media works without plugin support.
		cfg.Sources = nil
		cfg.LocalComics = lc
	})
	tok := e.setupAdmin().AccessToken

	root, err := lc.Add(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := lc.Rescan(ctx, root.ID, nil); err != nil || res.Books != 1 || res.Failed != 0 {
		t.Fatalf("rescan: %+v err=%v", res, err)
	}
	books, _, err := lc.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse: %+v %v", books, err)
	}
	mid := books[0].ID
	chapters, err := e.db.Chapters(ctx, mid)
	if err != nil || len(chapters) != 1 {
		t.Fatalf("chapters: %+v %v", chapters, err)
	}
	cid := chapters[0].ID

	// Non-local manga should still return 503 unavailable when Sources == nil.
	remoteMid, remoteChs := e.seedManga("RemoteBook", 1)
	var apiErr api.Error
	e.want(http.StatusServiceUnavailable, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages", remoteChs[0]), tok, nil, &apiErr)
	if apiErr.Code != api.CodeUnavailable {
		t.Fatalf("remote pages with nil Sources = %+v, want unavailable", apiErr)
	}
	apiErr = api.Error{}
	e.want(http.StatusServiceUnavailable, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages/0", remoteChs[0]), tok, nil, &apiErr)
	if apiErr.Code != api.CodeUnavailable {
		t.Fatalf("remote pageImage with nil Sources = %+v, want unavailable", apiErr)
	}
	apiErr = api.Error{}
	e.want(http.StatusServiceUnavailable, "GET", fmt.Sprintf("/api/v1/manga/%d/cover", remoteMid), tok, nil, &apiErr)
	if apiErr.Code != api.CodeUnavailable {
		t.Fatalf("remote cover with nil Sources = %+v, want unavailable", apiErr)
	}

	// Local media endpoints must succeed even when Sources == nil.
	var pages []api.Page
	e.want(http.StatusOK, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages", cid), tok, nil, &pages)
	if len(pages) != 1 {
		t.Fatalf("pages = %+v", pages)
	}
	e.want(http.StatusOK, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages/0", cid), tok, nil, nil)
	e.want(http.StatusOK, "GET", fmt.Sprintf("/api/v1/manga/%d/cover", mid), tok, nil, nil)

	// Negative page index -> 400 invalid.
	apiErr = api.Error{}
	e.want(http.StatusBadRequest, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages/-1", cid), tok, nil, &apiErr)
	if apiErr.Code != api.CodeInvalid {
		t.Fatalf("negative page = %+v, want invalid", apiErr)
	}

	// Out-of-bounds page index -> 404 not_found (must not collapse to 503 unavailable).
	apiErr = api.Error{}
	e.want(http.StatusNotFound, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages/99", cid), tok, nil, &apiErr)
	if apiErr.Code != api.CodeNotFound {
		t.Fatalf("out-of-bounds page = %+v, want not_found", apiErr)
	}

	// Pre-canceled request context must not produce a 503 unavailable response.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/chapters/%d/pages/0", cid), nil).WithContext(canceledCtx)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code == http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), api.CodeUnavailable) {
		t.Fatalf("canceled request returned 503 unavailable: status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Offline local root -> 503 unavailable without leaking filesystem path.
	offlinePath := filepath.Join(base, "LocalShelfOffline")
	if err := os.Rename(rootPath, offlinePath); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		fmt.Sprintf("/api/v1/chapters/%d/pages", cid),
		fmt.Sprintf("/api/v1/chapters/%d/pages/0", cid),
		fmt.Sprintf("/api/v1/manga/%d/cover", mid),
	} {
		apiErr = api.Error{}
		e.want(http.StatusServiceUnavailable, "GET", path, tok, nil, &apiErr)
		if apiErr.Code != api.CodeUnavailable {
			t.Fatalf("offline %s = %+v, want unavailable", path, apiErr)
		}
		if strings.Contains(apiErr.Message, base) || strings.Contains(apiErr.Message, "LocalShelf") {
			t.Fatalf("offline %s leaked filesystem path: %q", path, apiErr.Message)
		}
	}
	if err := os.Rename(offlinePath, rootPath); err != nil {
		t.Fatal(err)
	}

	// Deleted chapter and book after rescan -> 404 not_found.
	if err := os.RemoveAll(chapterDir); err != nil {
		t.Fatal(err)
	}
	if res, err := lc.Rescan(ctx, root.ID, nil); err != nil || res.Books != 0 || res.Failed != 0 {
		t.Fatalf("rescan after delete: %+v err=%v", res, err)
	}
	for _, path := range []string{
		fmt.Sprintf("/api/v1/chapters/%d/pages", cid),
		fmt.Sprintf("/api/v1/chapters/%d/pages/0", cid),
		fmt.Sprintf("/api/v1/manga/%d/cover", mid),
	} {
		apiErr = api.Error{}
		e.want(http.StatusNotFound, "GET", path, tok, nil, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("missing %s = %+v, want not_found", path, apiErr)
		}
	}
}

func TestLocalScanSSEBroadcast(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, bookCount int) (*env, *localcomic.Manager, string, string, string) {
		t.Helper()
		dataDir := t.TempDir()
		base := t.TempDir()
		rootPath := filepath.Join(base, "FictionalShelf")
		if err := os.MkdirAll(rootPath, 0700); err != nil {
			t.Fatal(err)
		}
		imgBytes := testLocalPNG(t)
		for i := range bookCount {
			dir := filepath.Join(rootPath, fmt.Sprintf("FictionalBook%02d", i), "Ch01")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "1.png"), imgBytes, 0600); err != nil {
				t.Fatal(err)
			}
		}

		var lc *localcomic.Manager
		e := newEnv(t, func(cfg *Config) {
			var err error
			lc, err = localcomic.Open(cfg.DB, dataDir, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(lc.Close)
			cfg.LocalComics = lc
		})
		admin1 := e.setupAdmin().AccessToken
		e.want(http.StatusCreated, "POST", "/api/v1/users", admin1, api.CreateUserRequest{
			Name: "admin2", Password: "admin2-pass", Role: "admin",
		}, nil)
		admin2 := e.login("admin2", "admin2-pass").AccessToken
		return e, lc, admin1, admin2, rootPath
	}

	collectUntilSentinel := func(t *testing.T, e *env, tok string, ch <-chan api.Event, label string) (libEvents, mangaEvents []api.Event) {
		t.Helper()
		e.want(http.StatusNoContent, "PUT", "/api/v1/meta", tok, api.MetaList{
			Entries: []api.MetaEntry{{MetaKey: api.MetaKey{Scope: "global", Key: "test.local.scan.sentinel"}, Value: label}},
		}, nil)
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev, ok := <-ch:
				if !ok {
					t.Fatalf("%s: SSE stream closed before sentinel", label)
				}
				switch ev.Type {
				case api.EventMeta:
					return libEvents, mangaEvents
				case api.EventLibrary:
					libEvents = append(libEvents, ev)
				case api.EventManga:
					mangaEvents = append(mangaEvents, ev)
				}
			case <-deadline:
				t.Fatalf("%s: timed out waiting for sentinel SSE event", label)
			}
		}
	}

	t.Run("cancel_after_committed_book", func(t *testing.T) {
		e, lc, admin1, admin2, rootPath := setup(t, 20)
		var root api.LocalRoot
		e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &root)

		evCh := e.sse(admin2)

		e.s.jobs.ProgressInterval = 0
		origOnChange := e.s.jobs.OnChange
		closed := make(chan struct{})
		var once sync.Once
		e.s.jobs.OnChange = func(j jobs.Job) {
			if origOnChange != nil {
				origOnChange(j)
			}
			if j.Kind == jobLocalScan && j.State == jobs.Running && j.Done >= 1 {
				once.Do(func() {
					go func() {
						e.s.jobs.Close()
						close(closed)
					}()
					time.Sleep(20 * time.Millisecond)
				})
			}
		}

		var job api.Job
		e.want(http.StatusAccepted, "POST", "/api/v1/local/roots/"+root.ID+"/scan", admin1, nil, &job)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for canceled local scan job to stop")
		}

		var finalJob api.Job
		e.want(http.StatusOK, "GET", "/api/v1/jobs/"+job.ID, admin1, nil, &finalJob)
		if finalJob.State != string(jobs.Failed) {
			t.Fatalf("job state = %q, want %q", finalJob.State, jobs.Failed)
		}

		books, _, err := lc.Browse(t.Context(), "", 1)
		if err != nil || len(books) < 1 {
			t.Fatalf("expected >= 1 committed book after cancel checkpoint, got len=%d err=%v", len(books), err)
		}

		libEvents, mangaEvents := collectUntilSentinel(t, e, admin2, evCh, "cancel_after_committed_book")
		if len(libEvents) != 1 || len(mangaEvents) != 1 {
			t.Fatalf("want 1 library and 1 manga SSE event after cancel checkpoint, got library=%d manga=%d", len(libEvents), len(mangaEvents))
		}
		if libEvents[0].Changed == nil || len(libEvents[0].Changed.MangaIDs) != 0 {
			t.Fatalf("library event MangaIDs = %+v, want empty", libEvents[0].Changed)
		}
		if mangaEvents[0].Changed == nil || len(mangaEvents[0].Changed.MangaIDs) != 0 {
			t.Fatalf("manga event MangaIDs = %+v, want empty", mangaEvents[0].Changed)
		}
	})

	t.Run("offline_root_no_broadcast", func(t *testing.T) {
		e, _, admin1, admin2, rootPath := setup(t, 2)
		var root api.LocalRoot
		e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &root)

		if err := os.Rename(rootPath, rootPath+".offline"); err != nil {
			t.Fatal(err)
		}

		evCh := e.sse(admin2)
		done := make(chan struct{})
		origOnChange := e.s.jobs.OnChange
		var once sync.Once
		e.s.jobs.OnChange = func(j jobs.Job) {
			if origOnChange != nil {
				origOnChange(j)
			}
			if j.Kind == jobLocalScan && j.State != jobs.Running {
				once.Do(func() { close(done) })
			}
		}

		var job api.Job
		e.want(http.StatusAccepted, "POST", "/api/v1/local/roots/"+root.ID+"/scan", admin1, nil, &job)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for offline scan job to finish")
		}

		var finalJob api.Job
		e.want(http.StatusOK, "GET", "/api/v1/jobs/"+job.ID, admin1, nil, &finalJob)
		if finalJob.State != string(jobs.Failed) {
			t.Fatalf("job state = %q, want %q", finalJob.State, jobs.Failed)
		}

		libEvents, mangaEvents := collectUntilSentinel(t, e, admin2, evCh, "offline_root_no_broadcast")
		if len(libEvents) != 0 || len(mangaEvents) != 0 {
			t.Fatalf("want 0 library and 0 manga SSE events for offline root, got library=%d manga=%d", len(libEvents), len(mangaEvents))
		}
	})

	t.Run("fast_path_cancel_no_broadcast", func(t *testing.T) {
		e, lc, admin1, admin2, rootPath := setup(t, 20)
		var root api.LocalRoot
		e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &root)

		// Complete initial scan before subscribing so the second scan hits fastPathReady.
		if _, err := lc.Rescan(t.Context(), root.ID, nil); err != nil {
			t.Fatalf("initial rescan: %v", err)
		}

		evCh := e.sse(admin2)
		e.s.jobs.ProgressInterval = 0
		origOnChange := e.s.jobs.OnChange
		closed := make(chan struct{})
		var once sync.Once
		e.s.jobs.OnChange = func(j jobs.Job) {
			if origOnChange != nil {
				origOnChange(j)
			}
			if j.Kind == jobLocalScan && j.State == jobs.Running && j.Done >= 1 {
				once.Do(func() {
					go func() {
						e.s.jobs.Close()
						close(closed)
					}()
					time.Sleep(20 * time.Millisecond)
				})
			}
		}

		var job api.Job
		e.want(http.StatusAccepted, "POST", "/api/v1/local/roots/"+root.ID+"/scan", admin1, nil, &job)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fast-path canceled scan job to stop")
		}

		var finalJob api.Job
		e.want(http.StatusOK, "GET", "/api/v1/jobs/"+job.ID, admin1, nil, &finalJob)
		if finalJob.State != string(jobs.Failed) {
			t.Fatalf("job state = %q, want %q", finalJob.State, jobs.Failed)
		}

		libEvents, mangaEvents := collectUntilSentinel(t, e, admin2, evCh, "fast_path_cancel_no_broadcast")
		if len(libEvents) != 0 || len(mangaEvents) != 0 {
			t.Fatalf("want 0 library and 0 manga SSE events for fast-path zero-write cancel, got library=%d manga=%d", len(libEvents), len(mangaEvents))
		}
	})
}

func TestLocalMigrateBrowseRefresh(t *testing.T) {
	t.Parallel()
	for _, withSources := range []bool{true, false} {
		name := "nil_sources"
		if withSources {
			name = "with_sources"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			dataDir := t.TempDir()
			base := t.TempDir()
			rootPath := filepath.Join(base, "FictionalShelf")
			imgBytes := testLocalPNG(t)
			for _, book := range []string{"FictionalLocalA", "FictionalLocalB"} {
				for _, ch := range []string{"Ch01", "Ch02"} {
					dir := filepath.Join(rootPath, book, ch)
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "1.png"), imgBytes, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}

			var lc *localcomic.Manager
			e := newEnv(t, func(cfg *Config) {
				var err error
				lc, err = localcomic.Open(cfg.DB, dataDir, true, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(lc.Close)
				cfg.LocalComics = lc
				if withSources {
					rt, err := plugin.NewRuntime(context.Background(), plugin.Config{CacheDir: filepath.Join(t.TempDir(), "wasm-cache")})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = rt.Close(context.Background()) })
					mgr, err := sources.New(sources.Config{
						DB:        cfg.DB,
						Runtime:   rt,
						Dir:       filepath.Join(t.TempDir(), "plugins"),
						Downloads: filepath.Join(t.TempDir(), "downloads"),
					})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(mgr.Close)
					cfg.Sources = mgr
				} else {
					cfg.Sources = nil
				}
			})

			adminTok, userTok := e.twoUsers()

			root, err := lc.Add(rootPath)
			if err != nil {
				t.Fatal(err)
			}
			if res, err := lc.Rescan(ctx, root.ID, nil); err != nil || res.Books != 2 || res.Failed != 0 {
				t.Fatalf("rescan: %+v err=%v", res, err)
			}
			localBooks, _, err := lc.Browse(ctx, "", 1)
			if err != nil || len(localBooks) != 2 {
				t.Fatalf("local browse: %+v err=%v", localBooks, err)
			}
			localSrcID := lc.SourceID()
			localA, localB := localBooks[0].ID, localBooks[1].ID

			// Seed a synthetic remote source and two remote manga with matching chapter numbers.
			remoteSrcID, err := e.db.UpsertSource(ctx, model.Source{Key: "fictional.remote", Kind: model.SourcePlugin, Name: "FictionalRemote"})
			if err != nil {
				t.Fatal(err)
			}
			remoteBooks, err := e.db.AddBrowsedManga(ctx, remoteSrcID, []model.MangaInfo{
				{URL: "/fictional/remote/a", Title: "Fictional Remote A"},
				{URL: "/fictional/remote/b", Title: "Fictional Remote B"},
			})
			if err != nil {
				t.Fatal(err)
			}
			remoteA, remoteB := remoteBooks[0].ID, remoteBooks[1].ID
			remoteChA, err := e.db.SyncChapters(ctx, remoteA, []model.ChapterInfo{
				{URL: "/fictional/remote/a/2", Name: "Ch 2", Number: 2, SourceOrder: 0},
				{URL: "/fictional/remote/a/1", Name: "Ch 1", Number: 1, SourceOrder: 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.db.SyncChapters(ctx, remoteB, []model.ChapterInfo{
				{URL: "/fictional/remote/b/1", Name: "Ch 1", Number: 1, SourceOrder: 0},
			}); err != nil {
				t.Fatal(err)
			}

			// 1. Local browse & refresh succeed for admin even when Sources == nil.
			var browsePage api.BrowsePage
			e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/sources/%d/browse", localSrcID), adminTok,
				api.BrowseRequest{Listing: api.ListingPopular, Page: 1}, &browsePage)
			if len(browsePage.Manga) != 2 {
				t.Fatalf("admin local browse = %d books, want 2", len(browsePage.Manga))
			}

			var detail api.MangaDetail
			e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/refresh", localA), adminTok, nil, &detail)
			if detail.Manga.ID != int64(localA) || len(detail.Chapters) != 2 {
				t.Fatalf("admin local refresh = %+v, want id=%d with 2 chapters", detail, localA)
			}

			// 2. Non-admin local browse & refresh return 404 not_found (even when Sources == nil).
			var apiErr api.Error
			e.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/sources/%d/browse", localSrcID), userTok,
				api.BrowseRequest{Listing: api.ListingPopular, Page: 1}, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("non-admin local browse = %+v, want not_found", apiErr)
			}
			apiErr = api.Error{}
			e.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/refresh", localA), userTok, nil, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("non-admin local refresh = %+v, want not_found", apiErr)
			}

			// 3. Remote browse & refresh still return 503 unavailable.
			apiErr = api.Error{}
			e.want(http.StatusServiceUnavailable, http.MethodPost, fmt.Sprintf("/api/v1/sources/%d/browse", remoteSrcID), adminTok,
				api.BrowseRequest{Listing: api.ListingPopular, Page: 1}, &apiErr)
			if apiErr.Code != api.CodeUnavailable {
				t.Fatalf("remote browse = %+v, want unavailable", apiErr)
			}
			apiErr = api.Error{}
			e.want(http.StatusServiceUnavailable, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/refresh", remoteA), adminTok, nil, &apiErr)
			if apiErr.Code != api.CodeUnavailable {
				t.Fatalf("remote refresh = %+v, want unavailable", apiErr)
			}

			// 4. Self-migration (from == to) returns 400 invalid before local/manager checks.
			apiErr = api.Error{}
			e.want(http.StatusBadRequest, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", localA), adminTok,
				api.MigrateRequest{TargetID: int64(localA)}, &apiErr)
			if apiErr.Code != api.CodeInvalid {
				t.Fatalf("self-migrate = %+v, want invalid", apiErr)
			}

			// 5. Non-admin migrating from=local or to=local returns 404 not_found (even when Sources == nil).
			apiErr = api.Error{}
			e.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", remoteA), userTok,
				api.MigrateRequest{TargetID: int64(localA)}, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("non-admin migrate remote->local = %+v, want not_found", apiErr)
			}
			apiErr = api.Error{}
			e.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", localA), userTok,
				api.MigrateRequest{TargetID: int64(remoteA)}, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("non-admin migrate local->remote = %+v, want not_found", apiErr)
			}

			// 6. Seed admin library, category, read progress, bookmark, and work marks on remoteA, then migrate remoteA -> localA.
			e.want(http.StatusNoContent, http.MethodPut, fmt.Sprintf("/api/v1/library/%d", remoteA), adminTok, nil, nil)
			var cat api.Category
			e.want(http.StatusCreated, http.MethodPost, "/api/v1/categories", adminTok, api.CategoryRequest{Name: "FictionalCat"}, &cat)
			e.want(http.StatusNoContent, http.MethodPut, fmt.Sprintf("/api/v1/library/%d/categories", remoteA), adminTok,
				api.SetCategories{CategoryIDs: []int64{cat.ID}}, nil)
			e.want(http.StatusOK, http.MethodPatch, "/api/v1/chapters/state", adminTok, api.PatchChapters{
				ChapterIDs: []int64{int64(remoteChA.IDs[1])}, // Ch 1
				Read:       new(true),
				Bookmarked: new(true),
			}, nil)

			var migRes api.MigrateResult
			e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", remoteA), adminTok,
				api.MigrateRequest{TargetID: int64(localA), RemoveOld: true}, &migRes)
			if migRes.MangaID != int64(remoteA) || migRes.TargetID != int64(localA) || migRes.Matched != 1 || migRes.Unmatched != 0 {
				t.Fatalf("migrate remote->local = %+v, want matched=1 unmatched=0", migRes)
			}

			var localADetail api.MangaDetail
			e.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/manga/%d", localA), adminTok, nil, &localADetail)
			if !localADetail.InLibrary {
				t.Fatalf("localA not in library after migrate")
			}
			if len(localADetail.Categories) != 1 || localADetail.Categories[0] != cat.ID {
				t.Fatalf("localA categories = %+v, want [%d]", localADetail.Categories, cat.ID)
			}
			var ch1Migrated bool
			for _, ch := range localADetail.Chapters {
				if ch.Number == 1 && ch.State.Read && ch.State.Bookmarked {
					ch1Migrated = true
				}
			}
			if !ch1Migrated {
				t.Fatalf("localA chapter 1 read/bookmark not migrated: %+v", localADetail.Chapters)
			}
			var remoteADetail api.MangaDetail
			e.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/manga/%d", remoteA), adminTok, nil, &remoteADetail)
			if remoteADetail.InLibrary {
				t.Fatalf("remoteA still in library despite removeOld=true")
			}

			// 7. Admin migrating localA -> localB succeeds with 200 OK.
			migRes = api.MigrateResult{}
			e.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", localA), adminTok,
				api.MigrateRequest{TargetID: int64(localB), RemoveOld: false}, &migRes)
			if migRes.Matched != 1 {
				t.Fatalf("migrate local->local = %+v, want matched=1", migRes)
			}

			// 8. Admin migrating local -> remote and remote -> remote still hit plugin manager (503 unavailable).
			apiErr = api.Error{}
			e.want(http.StatusServiceUnavailable, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", localA), adminTok,
				api.MigrateRequest{TargetID: int64(remoteB)}, &apiErr)
			if apiErr.Code != api.CodeUnavailable {
				t.Fatalf("admin migrate local->remote = %+v, want unavailable", apiErr)
			}
			apiErr = api.Error{}
			e.want(http.StatusServiceUnavailable, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", remoteA), adminTok,
				api.MigrateRequest{TargetID: int64(remoteB)}, &apiErr)
			if apiErr.Code != api.CodeUnavailable {
				t.Fatalf("admin migrate remote->remote = %+v, want unavailable", apiErr)
			}
		})
	}
}

func TestAddLocalRootErrorMapping(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	validDir := filepath.Join(t.TempDir(), "LocalShelf")
	if err := os.MkdirAll(validDir, 0700); err != nil {
		t.Fatal(err)
	}
	missingDir := filepath.Join(t.TempDir(), "DoesNotExist")

	lcDB := storetest.Open(t)
	lc, err := localcomic.Open(lcDB, dataDir, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, func(cfg *Config) {
		cfg.LocalComics = lc
	})
	adminTok := e.setupAdmin().AccessToken

	// Unavailable or unauthorized directory (localcomic.ErrRoot) -> 400 invalid, no ERROR log.
	var apiErr api.Error
	e.want(http.StatusBadRequest, http.MethodPost, "/api/v1/local/roots", adminTok, api.AddLocalRoot{Path: missingDir}, &apiErr)
	if apiErr.Code != api.CodeInvalid || apiErr.Message != "directory unavailable or not authorized" {
		t.Fatalf("missing root = %+v, want 400 invalid", apiErr)
	}
	if strings.Contains(e.log.String(), "level=ERROR") {
		t.Fatalf("unexpected ERROR log on ErrRoot: %q", e.log.String())
	}

	// Internal SQLite failure (closed DB) -> 500 internal and logged at ERROR level.
	if err := lcDB.Close(); err != nil {
		t.Fatal(err)
	}
	apiErr = api.Error{}
	e.want(http.StatusInternalServerError, http.MethodPost, "/api/v1/local/roots", adminTok, api.AddLocalRoot{Path: validDir}, &apiErr)
	if apiErr.Code != api.CodeInternal || apiErr.Message != "internal error" {
		t.Fatalf("closed db add root = %+v, want 500 internal", apiErr)
	}
	if !strings.Contains(e.log.String(), "level=ERROR") || !strings.Contains(e.log.String(), "request failed") {
		t.Fatalf("expected ERROR log for internal failure, got %q", e.log.String())
	}
}

func TestLocalRootSSERouting(t *testing.T) {
	t.Parallel()

	type eventWindow struct {
		sources []api.Event
		library []api.Event
		manga   []api.Event
		jobs    []api.Event
	}

	makeRootDir := func(t *testing.T, name string, bookCount int) string {
		t.Helper()
		rootPath := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(rootPath, 0o700); err != nil {
			t.Fatal(err)
		}
		imgBytes := testLocalPNG(t)
		for i := range bookCount {
			dir := filepath.Join(rootPath, fmt.Sprintf("FictionalBook%02d", i), "Ch01")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "1.png"), imgBytes, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return rootPath
	}

	setup := func(t *testing.T, bookCount int) (*env, *localcomic.Manager, string, string, string, string) {
		t.Helper()
		dataDir := t.TempDir()
		rootPath := makeRootDir(t, "FictionalShelf", bookCount)
		var lc *localcomic.Manager
		e := newEnv(t, func(cfg *Config) {
			var err error
			lc, err = localcomic.Open(cfg.DB, dataDir, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(lc.Close)
			cfg.LocalComics = lc
		})
		admin1, admin2, reader, _ := setupTwoAdminsAndReader(t, e)
		return e, lc, admin1, admin2, reader, rootPath
	}

	collectWindow := func(t *testing.T, e *env, tok string, ch <-chan api.Event, label string) eventWindow {
		t.Helper()
		e.want(http.StatusNoContent, "PUT", "/api/v1/meta", tok, api.MetaList{
			Entries: []api.MetaEntry{{MetaKey: api.MetaKey{Scope: "global", Key: "test.local.routing.sentinel"}, Value: label}},
		}, nil)
		var w eventWindow
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev, ok := <-ch:
				if !ok {
					t.Fatalf("%s: SSE stream closed before sentinel", label)
				}
				switch ev.Type {
				case api.EventMeta:
					return w
				case api.EventSources:
					w.sources = append(w.sources, ev)
				case api.EventLibrary:
					w.library = append(w.library, ev)
				case api.EventManga:
					w.manga = append(w.manga, ev)
				case api.EventJob:
					w.jobs = append(w.jobs, ev)
				}
			case <-deadline:
				t.Fatalf("%s: timed out waiting for sentinel SSE event", label)
			}
		}
	}

	hasLocalSource := func(t *testing.T, e *env, tok string) bool {
		t.Helper()
		var list []api.Source
		e.want(http.StatusOK, "GET", "/api/v1/sources", tok, nil, &list)
		for _, src := range list {
			if src.Kind == "local" {
				return true
			}
		}
		return false
	}

	t.Run("first_and_second_add_sources_event", func(t *testing.T) {
		e, _, admin1, admin2, reader, rootPath1 := setup(t, 1)
		rootPath2 := makeRootDir(t, "FictionalShelfTwo", 1)

		admin2Ch := e.sse(admin2)
		readerCh := e.sse(reader)

		var rawRoot map[string]any
		e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath1}, &rawRoot)
		if _, leaked := rawRoot["SourceCreated"]; leaked {
			t.Fatalf("POST /api/v1/local/roots leaked SourceCreated in JSON: %+v", rawRoot)
		}
		if _, leaked := rawRoot["sourceCreated"]; leaked {
			t.Fatalf("POST /api/v1/local/roots leaked sourceCreated in JSON: %+v", rawRoot)
		}

		adminWin := collectWindow(t, e, admin2, admin2Ch, "first_add_admin2")
		readerWin := collectWindow(t, e, reader, readerCh, "first_add_reader")

		if len(adminWin.sources) != 1 {
			t.Fatalf("admin2 EventSources on first add = %d, want 1", len(adminWin.sources))
		}
		if adminWin.sources[0].Changed == nil || len(adminWin.sources[0].Changed.MangaIDs) != 0 {
			t.Fatalf("admin2 EventSources payload = %+v, want empty Changed", adminWin.sources[0].Changed)
		}
		if len(adminWin.library) != 0 || len(adminWin.manga) != 0 || len(adminWin.jobs) != 0 {
			t.Fatalf("admin2 unexpected events on first add: lib=%d manga=%d jobs=%d", len(adminWin.library), len(adminWin.manga), len(adminWin.jobs))
		}
		if len(readerWin.sources) != 0 || len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader received local events on first add: sources=%d lib=%d manga=%d jobs=%d",
				len(readerWin.sources), len(readerWin.library), len(readerWin.manga), len(readerWin.jobs))
		}
		if !hasLocalSource(t, e, admin2) {
			t.Fatal("admin2 does not see local source after first add")
		}
		if hasLocalSource(t, e, reader) {
			t.Fatal("reader unexpectedly sees local source after first add")
		}

		var root2 api.LocalRoot
		e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath2}, &root2)

		adminWin = collectWindow(t, e, admin2, admin2Ch, "second_add_admin2")
		readerWin = collectWindow(t, e, reader, readerCh, "second_add_reader")
		if len(adminWin.sources) != 0 || len(adminWin.library) != 0 || len(adminWin.manga) != 0 {
			t.Fatalf("admin2 unexpected events on second add: sources=%d lib=%d manga=%d",
				len(adminWin.sources), len(adminWin.library), len(adminWin.manga))
		}
		if len(readerWin.sources) != 0 || len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader unexpected events on second add: sources=%d lib=%d manga=%d jobs=%d",
				len(readerWin.sources), len(readerWin.library), len(readerWin.manga), len(readerWin.jobs))
		}
	})

	t.Run("normal_scan_and_remove_admin_only", func(t *testing.T) {
		e, _, admin1, admin2, reader, rootPath := setup(t, 2)
		var root api.LocalRoot
		e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &root)

		admin2Ch := e.sse(admin2)
		readerCh := e.sse(reader)

		done := make(chan struct{})
		origOnChange := e.s.jobs.OnChange
		var once sync.Once
		e.s.jobs.OnChange = func(j jobs.Job) {
			if origOnChange != nil {
				origOnChange(j)
			}
			if j.Kind == jobLocalScan && j.State != jobs.Running {
				once.Do(func() { close(done) })
			}
		}

		var job api.Job
		e.want(http.StatusAccepted, "POST", "/api/v1/local/roots/"+root.ID+"/scan", admin1, nil, &job)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for normal local scan to finish")
		}

		adminWin := collectWindow(t, e, admin2, admin2Ch, "normal_scan_admin2")
		readerWin := collectWindow(t, e, reader, readerCh, "normal_scan_reader")

		if len(adminWin.library) != 1 || len(adminWin.manga) != 1 {
			t.Fatalf("admin2 normal scan events: lib=%d manga=%d, want 1 and 1", len(adminWin.library), len(adminWin.manga))
		}
		if adminWin.library[0].Changed == nil || len(adminWin.library[0].Changed.MangaIDs) != 0 {
			t.Fatalf("admin2 library event MangaIDs = %+v, want empty", adminWin.library[0].Changed)
		}
		if adminWin.manga[0].Changed == nil || len(adminWin.manga[0].Changed.MangaIDs) != 0 {
			t.Fatalf("admin2 manga event MangaIDs = %+v, want empty", adminWin.manga[0].Changed)
		}
		if len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.sources) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader received local scan events: lib=%d manga=%d sources=%d jobs=%d",
				len(readerWin.library), len(readerWin.manga), len(readerWin.sources), len(readerWin.jobs))
		}

		e.want(http.StatusNoContent, "DELETE", "/api/v1/local/roots/"+root.ID, admin1, nil, nil)

		adminWin = collectWindow(t, e, admin2, admin2Ch, "remove_root_admin2")
		readerWin = collectWindow(t, e, reader, readerCh, "remove_root_reader")
		if len(adminWin.library) != 1 || len(adminWin.manga) != 1 {
			t.Fatalf("admin2 remove root events: lib=%d manga=%d, want 1 and 1", len(adminWin.library), len(adminWin.manga))
		}
		if len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.sources) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader received remove root events: lib=%d manga=%d sources=%d jobs=%d",
				len(readerWin.library), len(readerWin.manga), len(readerWin.sources), len(readerWin.jobs))
		}
	})

	t.Run("cancel_after_committed_book_admin_only", func(t *testing.T) {
		e, lc, admin1, admin2, reader, rootPath := setup(t, 20)
		var root api.LocalRoot
		e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &root)

		admin2Ch := e.sse(admin2)
		readerCh := e.sse(reader)

		e.s.jobs.ProgressInterval = 0
		origOnChange := e.s.jobs.OnChange
		closed := make(chan struct{})
		var once sync.Once
		e.s.jobs.OnChange = func(j jobs.Job) {
			if origOnChange != nil {
				origOnChange(j)
			}
			if j.Kind == jobLocalScan && j.State == jobs.Running && j.Done >= 1 {
				once.Do(func() {
					go func() {
						e.s.jobs.Close()
						close(closed)
					}()
					time.Sleep(20 * time.Millisecond)
				})
			}
		}

		var job api.Job
		e.want(http.StatusAccepted, "POST", "/api/v1/local/roots/"+root.ID+"/scan", admin1, nil, &job)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for canceled scan job to stop")
		}

		books, _, err := lc.Browse(t.Context(), "", 1)
		if err != nil || len(books) < 1 {
			t.Fatalf("expected >= 1 committed book after cancel checkpoint, got len=%d err=%v", len(books), err)
		}

		adminWin := collectWindow(t, e, admin2, admin2Ch, "cancel_committed_admin2")
		readerWin := collectWindow(t, e, reader, readerCh, "cancel_committed_reader")
		if len(adminWin.library) != 1 || len(adminWin.manga) != 1 {
			t.Fatalf("admin2 cancel-after-commit events: lib=%d manga=%d, want 1 and 1", len(adminWin.library), len(adminWin.manga))
		}
		if len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.sources) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader received cancel-after-commit events: lib=%d manga=%d sources=%d jobs=%d",
				len(readerWin.library), len(readerWin.manga), len(readerWin.sources), len(readerWin.jobs))
		}
	})

	t.Run("offline_and_fast_path_cancel_no_events_for_any_role", func(t *testing.T) {
		// Offline root scan.
		e1, _, admin1, admin2, reader, rootPath := setup(t, 2)
		var root api.LocalRoot
		e1.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &root)
		if err := os.Rename(rootPath, rootPath+".offline"); err != nil {
			t.Fatal(err)
		}

		admin2Ch := e1.sse(admin2)
		readerCh := e1.sse(reader)
		done := make(chan struct{})
		origOnChange := e1.s.jobs.OnChange
		var once sync.Once
		e1.s.jobs.OnChange = func(j jobs.Job) {
			if origOnChange != nil {
				origOnChange(j)
			}
			if j.Kind == jobLocalScan && j.State != jobs.Running {
				once.Do(func() { close(done) })
			}
		}
		var job api.Job
		e1.want(http.StatusAccepted, "POST", "/api/v1/local/roots/"+root.ID+"/scan", admin1, nil, &job)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for offline scan to finish")
		}

		adminWin := collectWindow(t, e1, admin2, admin2Ch, "offline_admin2")
		readerWin := collectWindow(t, e1, reader, readerCh, "offline_reader")
		if len(adminWin.library) != 0 || len(adminWin.manga) != 0 {
			t.Fatalf("admin2 offline scan events: lib=%d manga=%d, want 0 and 0", len(adminWin.library), len(adminWin.manga))
		}
		if len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.sources) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader offline scan events: lib=%d manga=%d sources=%d jobs=%d",
				len(readerWin.library), len(readerWin.manga), len(readerWin.sources), len(readerWin.jobs))
		}

		// Fast-path zero-write cancel.
		e2, lc2, admin1, admin2, reader, rootPath2 := setup(t, 20)
		var root2 api.LocalRoot
		e2.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath2}, &root2)
		if _, err := lc2.Rescan(t.Context(), root2.ID, nil); err != nil {
			t.Fatalf("initial rescan: %v", err)
		}

		admin2Ch2 := e2.sse(admin2)
		readerCh2 := e2.sse(reader)
		e2.s.jobs.ProgressInterval = 0
		origOnChange2 := e2.s.jobs.OnChange
		closed := make(chan struct{})
		var once2 sync.Once
		e2.s.jobs.OnChange = func(j jobs.Job) {
			if origOnChange2 != nil {
				origOnChange2(j)
			}
			if j.Kind == jobLocalScan && j.State == jobs.Running && j.Done >= 1 {
				once2.Do(func() {
					go func() {
						e2.s.jobs.Close()
						close(closed)
					}()
					time.Sleep(20 * time.Millisecond)
				})
			}
		}
		var job2 api.Job
		e2.want(http.StatusAccepted, "POST", "/api/v1/local/roots/"+root2.ID+"/scan", admin1, nil, &job2)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fast-path canceled scan to stop")
		}

		adminWin2 := collectWindow(t, e2, admin2, admin2Ch2, "fast_cancel_admin2")
		readerWin2 := collectWindow(t, e2, reader, readerCh2, "fast_cancel_reader")
		if len(adminWin2.library) != 0 || len(adminWin2.manga) != 0 {
			t.Fatalf("admin2 fast-path cancel events: lib=%d manga=%d, want 0 and 0", len(adminWin2.library), len(adminWin2.manga))
		}
		if len(readerWin2.library) != 0 || len(readerWin2.manga) != 0 || len(readerWin2.sources) != 0 || len(readerWin2.jobs) != 0 {
			t.Fatalf("reader fast-path cancel events: lib=%d manga=%d sources=%d jobs=%d",
				len(readerWin2.library), len(readerWin2.manga), len(readerWin2.sources), len(readerWin2.jobs))
		}
	})

	t.Run("concurrent_first_add_single_sources_event", func(t *testing.T) {
		e, _, admin1, admin2, reader, firstDir := setup(t, 1)
		const workers = 6
		dirs := make([]string, workers)
		dirs[0] = firstDir
		for i := 1; i < workers; i++ {
			dirs[i] = makeRootDir(t, fmt.Sprintf("FictionalConcurrentShelf%d", i), 1)
		}

		admin2Ch := e.sse(admin2)
		readerCh := e.sse(reader)

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := range workers {
			wg.Add(1)
			tok := admin1
			if i%2 == 1 {
				tok = admin2
			}
			dir := dirs[i]
			go func() {
				defer wg.Done()
				<-start
				req, err := http.NewRequest(http.MethodPost, e.url+"/api/v1/local/roots", strings.NewReader(fmt.Sprintf(`{"path":%q}`, dir)))
				if err != nil {
					errs <- err
					return
				}
				req.Header.Set("Authorization", "Bearer "+tok)
				resp, err := e.hc.Do(req)
				if err != nil {
					errs <- err
					return
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusCreated {
					errs <- fmt.Errorf("dir %s: status=%d, want 201", dir, resp.StatusCode)
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}

		adminWin := collectWindow(t, e, admin2, admin2Ch, "concurrent_add_admin2")
		readerWin := collectWindow(t, e, reader, readerCh, "concurrent_add_reader")
		if len(adminWin.sources) != 1 {
			t.Fatalf("admin2 EventSources on concurrent first adds = %d, want 1", len(adminWin.sources))
		}
		if len(adminWin.library) != 0 || len(adminWin.manga) != 0 {
			t.Fatalf("admin2 unexpected library/manga events on concurrent adds: lib=%d manga=%d", len(adminWin.library), len(adminWin.manga))
		}
		if len(readerWin.sources) != 0 || len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader received events on concurrent first adds: sources=%d lib=%d manga=%d jobs=%d",
				len(readerWin.sources), len(readerWin.library), len(readerWin.manga), len(readerWin.jobs))
		}
	})

	t.Run("unread_index_add_failure_no_orphan_source_or_event", func(t *testing.T) {
		dataDir := t.TempDir()
		rootPath := makeRootDir(t, "FictionalUnreadShelf", 1)
		index := filepath.Join(dataDir, "localcomic.json")
		if err := os.Mkdir(index, 0o700); err != nil {
			t.Fatal(err)
		}

		var lc *localcomic.Manager
		e := newEnv(t, func(cfg *Config) {
			var err error
			lc, err = localcomic.Open(cfg.DB, dataDir, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg.LocalComics = lc
		})
		admin1, admin2, reader, _ := setupTwoAdminsAndReader(t, e)
		admin2Ch := e.sse(admin2)
		readerCh := e.sse(reader)

		var apiErr api.Error
		e.want(http.StatusInternalServerError, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &apiErr)

		adminWin := collectWindow(t, e, admin2, admin2Ch, "unread_fail_admin2")
		readerWin := collectWindow(t, e, reader, readerCh, "unread_fail_reader")
		if len(adminWin.sources) != 0 || len(adminWin.library) != 0 || len(adminWin.manga) != 0 {
			t.Fatalf("admin2 unexpected events on unread index failure: sources=%d lib=%d manga=%d",
				len(adminWin.sources), len(adminWin.library), len(adminWin.manga))
		}
		if len(readerWin.sources) != 0 || len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader unexpected events on unread index failure: sources=%d lib=%d manga=%d jobs=%d",
				len(readerWin.sources), len(readerWin.library), len(readerWin.manga), len(readerWin.jobs))
		}
		if lc.SourceID() != 0 || hasLocalSource(t, e, admin2) {
			t.Fatalf("unread index failure left orphan local source: sourceID=%d", lc.SourceID())
		}

		// Fix the unreadable index and reopen manager on the same DB; subsequent add emits EventSources.
		if err := os.Remove(index); err != nil {
			t.Fatal(err)
		}
		lc.Close()
		lc2, err := localcomic.Open(e.db, dataDir, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.s.LocalComics = lc2

		var root api.LocalRoot
		e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &root)

		adminWin = collectWindow(t, e, admin2, admin2Ch, "unread_recover_admin2")
		readerWin = collectWindow(t, e, reader, readerCh, "unread_recover_reader")
		if len(adminWin.sources) != 1 {
			t.Fatalf("admin2 EventSources after unread index recovery = %d, want 1", len(adminWin.sources))
		}
		if len(readerWin.sources) != 0 || len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader unexpected events after unread index recovery: sources=%d lib=%d manga=%d jobs=%d",
				len(readerWin.sources), len(readerWin.library), len(readerWin.manga), len(readerWin.jobs))
		}
		if !hasLocalSource(t, e, admin2) || hasLocalSource(t, e, reader) {
			t.Fatal("local source visibility mismatch after unread index recovery")
		}
	})

	t.Run("index_write_failure_emits_sources_event_once", func(t *testing.T) {
		dataDir := t.TempDir()
		rootPath := makeRootDir(t, "FictionalWriteFailShelf", 1)
		var lc *localcomic.Manager
		e := newEnv(t, func(cfg *Config) {
			var err error
			lc, err = localcomic.Open(cfg.DB, dataDir, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg.LocalComics = lc
		})
		admin1, admin2, reader, _ := setupTwoAdminsAndReader(t, e)
		admin2Ch := e.sse(admin2)
		readerCh := e.sse(reader)

		// Block fsutil.WriteFileAtomic after Open so UpsertSource succeeds and replace fails.
		index := filepath.Join(dataDir, "localcomic.json")
		if err := os.Mkdir(index, 0o700); err != nil {
			t.Fatal(err)
		}

		var apiErr api.Error
		e.want(http.StatusInternalServerError, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &apiErr)

		adminWin := collectWindow(t, e, admin2, admin2Ch, "write_fail_admin2")
		readerWin := collectWindow(t, e, reader, readerCh, "write_fail_reader")
		if len(adminWin.sources) != 1 {
			t.Fatalf("admin2 EventSources on post-upsert write failure = %d, want 1", len(adminWin.sources))
		}
		if adminWin.sources[0].Changed == nil || len(adminWin.sources[0].Changed.MangaIDs) != 0 {
			t.Fatalf("admin2 EventSources payload = %+v, want empty Changed", adminWin.sources[0].Changed)
		}
		if len(readerWin.sources) != 0 || len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader unexpected events on write failure: sources=%d lib=%d manga=%d jobs=%d",
				len(readerWin.sources), len(readerWin.library), len(readerWin.manga), len(readerWin.jobs))
		}
		if !hasLocalSource(t, e, admin2) {
			t.Fatal("admin2 does not see persisted local source after write failure")
		}
		if hasLocalSource(t, e, reader) {
			t.Fatal("reader unexpectedly sees local source after write failure")
		}

		// Unblock index write and retry; add succeeds without emitting a duplicate EventSources.
		if err := os.Remove(index); err != nil {
			t.Fatal(err)
		}
		var root api.LocalRoot
		e.want(http.StatusCreated, "POST", "/api/v1/local/roots", admin1, api.AddLocalRoot{Path: rootPath}, &root)

		adminWin = collectWindow(t, e, admin2, admin2Ch, "write_recover_admin2")
		readerWin = collectWindow(t, e, reader, readerCh, "write_recover_reader")
		if len(adminWin.sources) != 0 || len(adminWin.library) != 0 || len(adminWin.manga) != 0 {
			t.Fatalf("admin2 unexpected events on retry add: sources=%d lib=%d manga=%d",
				len(adminWin.sources), len(adminWin.library), len(adminWin.manga))
		}
		if len(readerWin.sources) != 0 || len(readerWin.library) != 0 || len(readerWin.manga) != 0 || len(readerWin.jobs) != 0 {
			t.Fatalf("reader unexpected events on retry add: sources=%d lib=%d manga=%d jobs=%d",
				len(readerWin.sources), len(readerWin.library), len(readerWin.manga), len(readerWin.jobs))
		}
	})
}

func TestLocalLibraryAndHistoryWriteIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fix := newLocalBatchFixture(t, false, 2, 2)
	e := fix.env
	uid := fix.regularUser.ID
	adminID := fix.adminUser.ID
	remoteA, remoteB := fix.remoteManga[0], fix.remoteManga[1]
	remoteChA, remoteChB := fix.remoteChaps[0], fix.remoteChaps[2]
	localM := fix.localManga
	localCh1, localCh2 := fix.localChapters[0], fix.localChapters[1]

	// Seed library entries for both regular user (e.g., pre-existing before demotion)
	// and admin user, including a mixed work containing remoteA + localM.
	for _, u := range []model.UserID{uid, adminID} {
		for _, mid := range []model.MangaID{remoteA, remoteB, localM} {
			if err := e.db.AddToLibrary(ctx, u, mid); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := e.db.SaveWork(ctx, u, 0, 0, remoteA, []model.MangaID{remoteA, localM}); err != nil {
			t.Fatal(err)
		}
	}

	catA, err := e.db.CreateCategory(ctx, uid, "ShelfA")
	if err != nil {
		t.Fatal(err)
	}
	catB, err := e.db.CreateCategory(ctx, uid, "ShelfB")
	if err != nil {
		t.Fatal(err)
	}
	adminCatA, err := e.db.CreateCategory(ctx, adminID, "AdminShelfA")
	if err != nil {
		t.Fatal(err)
	}
	adminCatB, err := e.db.CreateCategory(ctx, adminID, "AdminShelfB")
	if err != nil {
		t.Fatal(err)
	}

	// Put both remoteA and localM in catA initially for regular user.
	if err := e.db.SetMangaCategories(ctx, uid, remoteA, []model.CategoryID{catA.ID}); err != nil {
		t.Fatal(err)
	}

	mangaCats := func(u model.UserID, mid model.MangaID) []model.CategoryID {
		t.Helper()
		lib, err := e.db.Library(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range lib {
			if item.MangaID == mid {
				return item.Categories
			}
		}
		t.Fatalf("manga %d not in library for user %d", mid, u)
		return nil
	}
	inLibrary := func(u model.UserID, mid model.MangaID) bool {
		t.Helper()
		lib, err := e.db.Library(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range lib {
			if item.MangaID == mid {
				return true
			}
		}
		return false
	}

	// 1. Non-admin direct & mixed-batch library removals must reject hidden local IDs with 404.
	var apiErr api.Error
	e.want(http.StatusNotFound, "DELETE", fmt.Sprintf("/api/v1/library/%d", localM), fix.userToken, nil, &apiErr)
	if !inLibrary(uid, localM) {
		t.Fatal("non-admin DELETE /library/{local} removed hidden local manga")
	}

	e.want(http.StatusNotFound, "POST", "/api/v1/library/delete", fix.userToken, api.MangaIDs{IDs: []int64{int64(localM)}}, &apiErr)
	if !inLibrary(uid, localM) {
		t.Fatal("non-admin POST /library/delete removed hidden local manga")
	}

	e.want(http.StatusNotFound, "POST", "/api/v1/library/delete", fix.userToken, api.MangaIDs{IDs: []int64{int64(remoteB), int64(localM)}}, &apiErr)
	if !inLibrary(uid, remoteB) || !inLibrary(uid, localM) {
		t.Fatalf("mixed POST /library/delete caused partial write: remoteB=%t localM=%t", inLibrary(uid, remoteB), inLibrary(uid, localM))
	}

	// Unknown or already-removed remote IDs stay idempotent 204.
	e.want(http.StatusNoContent, "DELETE", "/api/v1/library/999999", fix.userToken, nil, nil)
	e.want(http.StatusNoContent, "POST", "/api/v1/library/delete", fix.userToken, api.MangaIDs{IDs: []int64{999999}}, nil)

	// 2. Non-admin category writes: direct local ID and mixed batch return 404;
	// mixed-work remote member updates only remote member without fanning out to hidden local member.
	e.want(http.StatusNotFound, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", localM), fix.userToken,
		api.SetCategories{CategoryIDs: []int64{int64(catB.ID)}}, &apiErr)
	if !slices.Equal(mangaCats(uid, localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("direct PUT categories modified local manga: %v", mangaCats(uid, localM))
	}

	e.want(http.StatusNotFound, "POST", "/api/v1/library/categories", fix.userToken,
		api.ChangeCategories{MangaIDs: []int64{int64(remoteB), int64(localM)}, Add: []int64{int64(catB.ID)}}, &apiErr)
	if len(mangaCats(uid, remoteB)) != 0 || !slices.Equal(mangaCats(uid, localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("mixed POST /library/categories caused partial write: remoteB=%v localM=%v", mangaCats(uid, remoteB), mangaCats(uid, localM))
	}

	// Mixed work: non-admin PUT on remoteA must update remoteA only, leaving localM in catA.
	e.want(http.StatusNoContent, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", remoteA), fix.userToken,
		api.SetCategories{CategoryIDs: []int64{int64(catB.ID)}}, nil)
	if !slices.Equal(mangaCats(uid, remoteA), []model.CategoryID{catB.ID}) {
		t.Fatalf("remoteA categories = %v, want [%d]", mangaCats(uid, remoteA), catB.ID)
	}
	if !slices.Equal(mangaCats(uid, localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("mixed-work PUT on remoteA fanned out to localM: %v, want [%d]", mangaCats(uid, localM), catA.ID)
	}

	// Mixed work: non-admin POST /library/categories on remoteA must not affect localM.
	e.want(http.StatusNoContent, "POST", "/api/v1/library/categories", fix.userToken,
		api.ChangeCategories{MangaIDs: []int64{int64(remoteA)}, Add: []int64{int64(catA.ID)}, Remove: []int64{int64(catB.ID)}}, nil)
	if !slices.Equal(mangaCats(uid, remoteA), []model.CategoryID{catA.ID}) {
		t.Fatalf("remoteA categories after POST = %v, want [%d]", mangaCats(uid, remoteA), catA.ID)
	}
	if !slices.Equal(mangaCats(uid, localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("mixed-work POST on remoteA modified localM: %v, want [%d]", mangaCats(uid, localM), catA.ID)
	}
	e.want(http.StatusNoContent, "POST", "/api/v1/library/categories", fix.userToken,
		api.ChangeCategories{MangaIDs: []int64{int64(remoteA)}, Remove: []int64{int64(catA.ID)}}, nil)
	if len(mangaCats(uid, remoteA)) != 0 {
		t.Fatalf("remoteA categories after remove = %v, want empty", mangaCats(uid, remoteA))
	}
	if !slices.Equal(mangaCats(uid, localM), []model.CategoryID{catA.ID}) {
		t.Fatalf("mixed-work POST remove on remoteA removed catA from localM: %v", mangaCats(uid, localM))
	}

	// 3. Non-admin history deletion: seed remote and local reading history + sessions.
	baseTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	seedHistory := func(u model.UserID) {
		t.Helper()
		for i, cid := range []model.ChapterID{remoteChA, remoteChB, localCh1, localCh2} {
			at := baseTime.Add(time.Duration(i) * time.Minute)
			if err := e.db.PatchChapterStates(ctx, u, []model.ChapterID{cid}, store.StatePatch{
				Read:   ptr(true),
				ReadAt: at,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.db.RecordReading(ctx, u, []store.ReadSession{{
				Chapter:   cid,
				StartedAt: at,
				Duration:  120 * time.Second,
			}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	seedHistory(uid)
	seedHistory(adminID)

	// Direct & mixed mangaIds/chapterIds targeting hidden local manga/chapters -> 404, no writes.
	e.want(http.StatusNotFound, "POST", "/api/v1/history/delete", fix.userToken,
		api.HistoryDelete{MangaIDs: []int64{int64(localM)}}, &apiErr)
	e.want(http.StatusNotFound, "POST", "/api/v1/history/delete", fix.userToken,
		api.HistoryDelete{MangaIDs: []int64{int64(remoteA), int64(localM)}}, &apiErr)
	e.want(http.StatusNotFound, "POST", "/api/v1/history/delete", fix.userToken,
		api.HistoryDelete{ChapterIDs: []int64{int64(localCh1)}}, &apiErr)
	e.want(http.StatusNotFound, "POST", "/api/v1/history/delete", fix.userToken,
		api.HistoryDelete{ChapterIDs: []int64{int64(remoteChA), int64(localCh1)}}, &apiErr)

	// Verify neither remote nor local history was cleared by the rejected calls.
	if states, err := e.db.ChapterStates(ctx, uid, remoteA); err != nil || states[remoteChA].LastReadAt.IsZero() {
		t.Fatalf("rejected mixed history delete cleared remoteChA: %+v %v", states, err)
	}
	if states, err := e.db.ChapterStates(ctx, uid, localM); err != nil || states[localCh1].LastReadAt.IsZero() {
		t.Fatalf("rejected history delete cleared localCh1: %+v %v", states, err)
	}

	// Non-admin all=true must clear ONLY remote history (cleared=2) and keep hidden local history + stats intact.
	var deleted api.HistoryDeleted
	e.want(http.StatusOK, "POST", "/api/v1/history/delete", fix.userToken, api.HistoryDelete{All: true}, &deleted)
	if deleted.Cleared != 2 {
		t.Fatalf("non-admin all=true cleared = %d, want 2 (remote only)", deleted.Cleared)
	}
	if states, err := e.db.ChapterStates(ctx, uid, remoteA); err != nil || !states[remoteChA].LastReadAt.IsZero() {
		t.Fatalf("remoteChA still has last_read_at after all=true: %+v %v", states, err)
	}
	if states, err := e.db.ChapterStates(ctx, uid, remoteB); err != nil || !states[remoteChB].LastReadAt.IsZero() {
		t.Fatalf("remoteChB still has last_read_at after all=true: %+v %v", states, err)
	}
	localStates, err := e.db.ChapterStates(ctx, uid, localM)
	if err != nil || localStates[localCh1].LastReadAt.IsZero() || localStates[localCh2].LastReadAt.IsZero() {
		t.Fatalf("non-admin all=true cleared hidden local history: %+v %v", localStates, err)
	}
	// Verify hidden local read_event sessions survived (2 chapters * 120s = 240s).
	stats, err := e.db.Stats(ctx, uid, store.StatsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Duration != 240*time.Second {
		t.Fatalf("hidden local reading duration after non-admin all=true = %v, want 240s", stats.Duration)
	}

	// Repeating all=true must be idempotent and report cleared=0 (not leaking hidden local count).
	deleted = api.HistoryDeleted{Cleared: -1}
	e.want(http.StatusOK, "POST", "/api/v1/history/delete", fix.userToken, api.HistoryDelete{All: true}, &deleted)
	if deleted.Cleared != 0 {
		t.Fatalf("repeat non-admin all=true cleared = %d, want 0", deleted.Cleared)
	}

	// 4. Admin retains full capability over local and mixed works.
	e.want(http.StatusNoContent, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", remoteA), fix.adminToken,
		api.SetCategories{CategoryIDs: []int64{int64(adminCatA.ID)}}, nil)
	if !slices.Equal(mangaCats(adminID, remoteA), []model.CategoryID{adminCatA.ID}) ||
		!slices.Equal(mangaCats(adminID, localM), []model.CategoryID{adminCatA.ID}) {
		t.Fatalf("admin mixed-work PUT did not update both members: remoteA=%v localM=%v",
			mangaCats(adminID, remoteA), mangaCats(adminID, localM))
	}
	e.want(http.StatusNoContent, "POST", "/api/v1/library/categories", fix.adminToken,
		api.ChangeCategories{MangaIDs: []int64{int64(localM)}, Add: []int64{int64(adminCatB.ID)}}, nil)
	if !slices.Equal(mangaCats(adminID, localM), []model.CategoryID{adminCatA.ID, adminCatB.ID}) {
		t.Fatalf("admin POST categories on localM = %v", mangaCats(adminID, localM))
	}

	deleted = api.HistoryDeleted{}
	e.want(http.StatusOK, "POST", "/api/v1/history/delete", fix.adminToken, api.HistoryDelete{ChapterIDs: []int64{int64(localCh1)}}, &deleted)
	if deleted.Cleared != 1 {
		t.Fatalf("admin chapterIds delete on localCh1 cleared = %d, want 1", deleted.Cleared)
	}
	deleted = api.HistoryDeleted{}
	e.want(http.StatusOK, "POST", "/api/v1/history/delete", fix.adminToken, api.HistoryDelete{All: true}, &deleted)
	if deleted.Cleared != 3 {
		t.Fatalf("admin all=true cleared = %d, want 3", deleted.Cleared)
	}

	e.want(http.StatusNoContent, "DELETE", fmt.Sprintf("/api/v1/library/%d", localM), fix.adminToken, nil, nil)
	if inLibrary(adminID, localM) {
		t.Fatal("admin DELETE /library/{local} did not remove local manga")
	}
	if err := e.db.AddToLibrary(ctx, adminID, localM); err != nil {
		t.Fatal(err)
	}
	e.want(http.StatusNoContent, "POST", "/api/v1/library/delete", fix.adminToken, api.MangaIDs{IDs: []int64{int64(localM)}}, nil)
	if inLibrary(adminID, localM) {
		t.Fatal("admin POST /library/delete did not remove local manga")
	}
}
