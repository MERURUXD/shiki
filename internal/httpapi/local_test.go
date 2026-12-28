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
