package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/localcomic"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/tracking"
	"github.com/MERURUXD/shiki/internal/tracking/trackingtest"
)

type localBatchFixture struct {
	env           *env
	lc            *localcomic.Manager
	adminToken    string
	userToken     string
	adminUser     model.User
	regularUser   model.User
	remoteManga   []model.MangaID
	remoteChaps   []model.ChapterID
	localManga    model.MangaID
	localChapters []model.ChapterID
}

func newLocalBatchFixture(tb testing.TB, withSources bool, remoteMangaCount, chapsPerManga int, mutate ...func(*Config)) *localBatchFixture {
	tb.Helper()
	ctx := tb.Context()

	dataDir := tb.TempDir()
	base := tb.TempDir()
	rootPath := filepath.Join(base, "LocalShelf")
	for i := range 2 {
		chapterDir := filepath.Join(rootPath, "SyntheticLocalBook", fmt.Sprintf("Ch%02d", i+1))
		if err := os.MkdirAll(chapterDir, 0o700); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(chapterDir, "1.png"), testLocalPNGTB(tb), 0o600); err != nil {
			tb.Fatal(err)
		}
	}

	var lc *localcomic.Manager
	var e *env
	if t, ok := tb.(*testing.T); ok {
		e = newEnv(t, func(cfg *Config) {
			var err error
			lc, err = localcomic.Open(cfg.DB, dataDir, true, nil)
			if err != nil {
				t.Fatal(err)
			}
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
			}
			for _, fn := range mutate {
				if fn != nil {
					fn(cfg)
				}
			}
		})
	} else {
		db, err := store.Open(ctx, filepath.Join(tb.TempDir(), "shiki.db"))
		if err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(func() { _ = db.Close() })
		lc, err = localcomic.Open(db, dataDir, true, nil)
		if err != nil {
			tb.Fatal(err)
		}
		set, err := settings.Open(ctx, db, nil)
		if err != nil {
			tb.Fatal(err)
		}
		h := New(Config{DB: db, Settings: set, LocalComics: lc, Version: "bench", SetupToken: testSetupToken})
		tb.Cleanup(h.Close)
		e = &env{db: db, s: h.s, h: h}
	}

	root, err := lc.Add(rootPath)
	if err != nil {
		tb.Fatal(err)
	}
	if res, err := lc.Rescan(ctx, root.ID, nil); err != nil || res.Books != 1 || res.Failed != 0 {
		tb.Fatalf("rescan: %+v err=%v", res, err)
	}
	books, _, err := lc.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		tb.Fatalf("browse local books: %+v %v", books, err)
	}
	localManga := books[0].ID
	localChs, err := e.db.Chapters(ctx, localManga)
	if err != nil || len(localChs) < 2 {
		tb.Fatalf("local chapters: %+v %v", localChs, err)
	}
	localChapIDs := make([]model.ChapterID, len(localChs))
	for i, c := range localChs {
		localChapIDs[i] = c.ID
	}

	// Seed synthetic remote source, manga, and chapters.
	srcID, err := e.db.UpsertSource(ctx, model.Source{Key: "synthetic.remote", Kind: model.SourcePlugin, Name: "SyntheticRemote"})
	if err != nil {
		tb.Fatal(err)
	}
	mangaInfos := make([]model.MangaInfo, remoteMangaCount)
	for m := range remoteMangaCount {
		mangaInfos[m] = model.MangaInfo{
			URL:    fmt.Sprintf("/remote/manga/%d", m+1),
			Title:  fmt.Sprintf("Synthetic Remote Manga %d", m+1),
			Genres: []string{"Action", "Adventure", "Fantasy"},
		}
	}
	browsed, err := e.db.AddBrowsedManga(ctx, srcID, mangaInfos)
	if err != nil {
		tb.Fatal(err)
	}
	remoteManga := make([]model.MangaID, 0, len(browsed))
	remoteChaps := make([]model.ChapterID, 0, len(browsed)*chapsPerManga)
	for m, mg := range browsed {
		remoteManga = append(remoteManga, mg.ID)
		if chapsPerManga > 0 {
			chs := make([]model.ChapterInfo, chapsPerManga)
			for c := range chapsPerManga {
				// SourceOrder 0 is newest; assign descending numbers so c=0 is newest
				// and c=chapsPerManga-1 is chapter 1.
				chs[c] = model.ChapterInfo{
					URL:         fmt.Sprintf("/remote/manga/%d/ch/%d", m+1, chapsPerManga-c),
					Name:        fmt.Sprintf("Ch %d", chapsPerManga-c),
					Number:      float64(chapsPerManga - c),
					SourceOrder: c,
				}
			}
			synced, err := e.db.SyncChapters(ctx, mg.ID, chs)
			if err != nil {
				tb.Fatal(err)
			}
			remoteChaps = append(remoteChaps, synced.IDs...)
		}
	}

	fix := &localBatchFixture{
		env:           e,
		lc:            lc,
		remoteManga:   remoteManga,
		remoteChaps:   remoteChaps,
		localManga:    localManga,
		localChapters: localChapIDs,
	}

	if _, ok := tb.(*testing.T); ok {
		fix.adminToken, fix.userToken = e.twoUsers()
		users, err := e.db.Users(ctx)
		if err != nil {
			tb.Fatal(err)
		}
		for _, u := range users {
			if u.Role == model.RoleAdmin {
				fix.adminUser = u
			} else {
				fix.regularUser = u
			}
		}
	} else {
		fix.adminUser = model.User{ID: 1, Name: "admin", Role: model.RoleAdmin}
		fix.regularUser = model.User{ID: 2, Name: "reader", Role: model.RoleUser}
	}

	return fix
}

func testLocalPNGTB(tb testing.TB) []byte {
	tb.Helper()
	if t, ok := tb.(*testing.T); ok {
		return testLocalPNG(t)
	}
	return []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
}

func reqWithUser(ctx context.Context, u model.User) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil).WithContext(ctx)
	return r.WithContext(withUser(r.Context(), u))
}

func TestLocalBatchCheckEquivalence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fix := newLocalBatchFixture(t, false, 3, 2)

	rc1, rc2, rc3 := fix.remoteChaps[0], fix.remoteChaps[1], fix.remoteChaps[2]
	lc1, lc2 := fix.localChapters[0], fix.localChapters[1]
	rm1, rm2 := fix.remoteManga[0], fix.remoteManga[1]
	lm := fix.localManga

	perItemChapters := func(s *server, r *http.Request, ids []model.ChapterID) error {
		for _, id := range ids {
			if err := s.checkLocalState(r, 0, id); err != nil {
				return err
			}
		}
		return nil
	}
	perItemManga := func(s *server, r *http.Request, ids []model.MangaID) error {
		for _, id := range ids {
			if err := s.checkLocalState(r, id, 0); err != nil {
				return err
			}
		}
		return nil
	}

	nilLocalCfg := fix.env.s.Config
	nilLocalCfg.LocalComics = nil
	nilLocalServer := &server{Config: nilLocalCfg}

	chapterCases := []struct {
		name    string
		srv     *server
		user    model.User
		ids     []model.ChapterID
		wantErr error
	}{
		{"nil_chapters_user", fix.env.s, fix.regularUser, nil, nil},
		{"empty_chapters_user", fix.env.s, fix.regularUser, []model.ChapterID{}, nil},
		{"single_remote_chapter", fix.env.s, fix.regularUser, []model.ChapterID{rc1}, nil},
		{"multi_remote_chapters", fix.env.s, fix.regularUser, []model.ChapterID{rc1, rc2, rc3}, nil},
		{"single_local_chapter", fix.env.s, fix.regularUser, []model.ChapterID{lc1}, model.ErrNotFound},
		{"mixed_local_first", fix.env.s, fix.regularUser, []model.ChapterID{lc1, rc1, rc2}, model.ErrNotFound},
		{"mixed_local_last", fix.env.s, fix.regularUser, []model.ChapterID{rc1, rc2, lc2}, model.ErrNotFound},
		{"unknown_chapter_ids", fix.env.s, fix.regularUser, []model.ChapterID{0, 999999}, nil},
		{"mixed_unknown_and_local", fix.env.s, fix.regularUser, []model.ChapterID{0, 999999, lc1}, model.ErrNotFound},
		{"duplicate_remote_chapters", fix.env.s, fix.regularUser, []model.ChapterID{rc1, rc1, rc2}, nil},
		{"duplicate_local_chapters", fix.env.s, fix.regularUser, []model.ChapterID{lc1, lc1}, model.ErrNotFound},
		{"admin_bypass_local_chapters", fix.env.s, fix.adminUser, []model.ChapterID{lc1, lc2}, nil},
		{"nil_localcomics_bypass_chapters", nilLocalServer, fix.regularUser, []model.ChapterID{lc1}, nil},
	}

	for _, tc := range chapterCases {
		t.Run("chapters/"+tc.name, func(t *testing.T) {
			r := reqWithUser(ctx, tc.user)
			want := perItemChapters(tc.srv, r, tc.ids)
			got := tc.srv.checkLocalChapters(r, tc.ids)
			if !errors.Is(want, tc.wantErr) {
				t.Fatalf("per-item checkLocalState = %v, want %v", want, tc.wantErr)
			}
			if !errors.Is(got, want) {
				t.Fatalf("checkLocalChapters = %v, per-item = %v", got, want)
			}
		})
	}

	mangaCases := []struct {
		name    string
		srv     *server
		user    model.User
		ids     []model.MangaID
		wantErr error
	}{
		{"nil_manga_user", fix.env.s, fix.regularUser, nil, nil},
		{"empty_manga_user", fix.env.s, fix.regularUser, []model.MangaID{}, nil},
		{"remote_only_manga", fix.env.s, fix.regularUser, []model.MangaID{rm1, rm2}, nil},
		{"local_only_manga", fix.env.s, fix.regularUser, []model.MangaID{lm}, model.ErrNotFound},
		{"mixed_remote_unknown_local_manga", fix.env.s, fix.regularUser, []model.MangaID{rm1, 0, 999999, lm}, model.ErrNotFound},
		{"duplicate_remote_and_local_manga", fix.env.s, fix.regularUser, []model.MangaID{rm1, rm1, lm, lm}, model.ErrNotFound},
		{"admin_bypass_local_manga", fix.env.s, fix.adminUser, []model.MangaID{lm}, nil},
		{"nil_localcomics_bypass_manga", nilLocalServer, fix.regularUser, []model.MangaID{lm}, nil},
	}

	for _, tc := range mangaCases {
		t.Run("manga/"+tc.name, func(t *testing.T) {
			r := reqWithUser(ctx, tc.user)
			want := perItemManga(tc.srv, r, tc.ids)
			got := tc.srv.checkLocalManga(r, tc.ids)
			if !errors.Is(want, tc.wantErr) {
				t.Fatalf("per-item checkLocalState = %v, want %v", want, tc.wantErr)
			}
			if !errors.Is(got, want) {
				t.Fatalf("checkLocalManga = %v, per-item = %v", got, want)
			}
		})
	}
}

func TestLocalBatchHTTPEndpoints(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fix := newLocalBatchFixture(t, true, 1, 4)

	// In newLocalBatchFixture, SourceOrder 0 is newest (Ch 4) and SourceOrder 3 is Ch 1.
	// So oldest->newest is remoteChaps[3], remoteChaps[2], remoteChaps[1], remoteChaps[0].
	rcOldest := int64(fix.remoteChaps[3])
	rcNext1 := int64(fix.remoteChaps[2])
	rcNext2 := int64(fix.remoteChaps[1])
	lc1 := int64(fix.localChapters[0])
	lc2 := int64(fix.localChapters[1])
	rm1 := int64(fix.remoteManga[0])
	lm := int64(fix.localManga)

	readTrue := true
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)

	t.Run("patchChapters", func(t *testing.T) {
		// Regular user with mixed remote + local -> 404, no state written.
		fix.env.want(http.StatusNotFound, http.MethodPatch, "/api/v1/chapters/state", fix.userToken,
			api.PatchChapters{ChapterIDs: []int64{rcOldest, lc1}, Read: &readTrue}, nil)
		states, err := fix.env.db.ChapterStates(ctx, fix.regularUser.ID, fix.remoteManga[0])
		if err != nil {
			t.Fatal(err)
		}
		if states[fix.remoteChaps[3]].Read {
			t.Fatalf("remote chapter was marked read despite local chapter in batch")
		}
		// Regular user with remote chapter -> 200.
		fix.env.want(http.StatusOK, http.MethodPatch, "/api/v1/chapters/state", fix.userToken,
			api.PatchChapters{ChapterIDs: []int64{rcOldest}, Read: &readTrue}, nil)
		// Regular user with unknown chapter ID -> preserves store's 404 behavior.
		fix.env.want(http.StatusNotFound, http.MethodPatch, "/api/v1/chapters/state", fix.userToken,
			api.PatchChapters{ChapterIDs: []int64{999999}, Read: &readTrue}, nil)
		// Admin with local -> 200.
		fix.env.want(http.StatusOK, http.MethodPatch, "/api/v1/chapters/state", fix.adminToken,
			api.PatchChapters{ChapterIDs: []int64{lc1, lc2}, Read: &readTrue}, nil)
	})

	t.Run("setMeta", func(t *testing.T) {
		// Regular user with local chapter -> 404.
		fix.env.want(http.StatusNotFound, http.MethodPut, "/api/v1/meta", fix.userToken, api.MetaList{
			Entries: []api.MetaEntry{
				{MetaKey: api.MetaKey{Scope: string(model.MetaChapter), Target: rcOldest, Key: "a"}, Value: "1"},
				{MetaKey: api.MetaKey{Scope: string(model.MetaChapter), Target: lc1, Key: "b"}, Value: "2"},
			},
		}, nil)
		// Regular user with local manga -> 404.
		fix.env.want(http.StatusNotFound, http.MethodPut, "/api/v1/meta", fix.userToken, api.MetaList{
			Entries: []api.MetaEntry{
				{MetaKey: api.MetaKey{Scope: string(model.MetaManga), Target: rm1, Key: "a"}, Value: "1"},
				{MetaKey: api.MetaKey{Scope: string(model.MetaManga), Target: lm, Key: "b"}, Value: "2"},
			},
		}, nil)
		// Regular user with remote + global + unknown -> 204.
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/meta", fix.userToken, api.MetaList{
			Entries: []api.MetaEntry{
				{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Target: 0, Key: "g"}, Value: "ok"},
				{MetaKey: api.MetaKey{Scope: string(model.MetaManga), Target: rm1, Key: "m"}, Value: "ok"},
				{MetaKey: api.MetaKey{Scope: string(model.MetaChapter), Target: rcOldest, Key: "c"}, Value: "ok"},
				{MetaKey: api.MetaKey{Scope: string(model.MetaChapter), Target: 999999, Key: "u"}, Value: "ok"},
			},
		}, nil)
		// Admin with local chapter and manga -> 204.
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/meta", fix.adminToken, api.MetaList{
			Entries: []api.MetaEntry{
				{MetaKey: api.MetaKey{Scope: string(model.MetaChapter), Target: lc1, Key: "c"}, Value: "admin"},
				{MetaKey: api.MetaKey{Scope: string(model.MetaManga), Target: lm, Key: "m"}, Value: "admin"},
			},
		}, nil)
	})

	t.Run("recordReading", func(t *testing.T) {
		// Malformed session in same batch as local chapter -> 400 (validated before DB check).
		fix.env.want(http.StatusBadRequest, http.MethodPost, "/api/v1/reading/sessions", fix.userToken, api.ReadingSessions{
			Sessions: []api.ReadingSession{
				{ChapterID: lc1, StartedAt: now, DurationMs: 1000},
				{ChapterID: rcOldest, StartedAt: time.Time{}, DurationMs: 1000},
			},
		}, nil)
		// Valid batch containing local chapter -> 404.
		fix.env.want(http.StatusNotFound, http.MethodPost, "/api/v1/reading/sessions", fix.userToken, api.ReadingSessions{
			Sessions: []api.ReadingSession{
				{ChapterID: rcOldest, StartedAt: now, DurationMs: 1000},
				{ChapterID: lc1, StartedAt: now.Add(-time.Second), DurationMs: 1000},
			},
		}, nil)
		// Valid batch with remote + unknown -> 200 with Skipped == 1.
		var rec api.ReadingRecorded
		fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/reading/sessions", fix.userToken, api.ReadingSessions{
			Sessions: []api.ReadingSession{
				{ChapterID: rcOldest, StartedAt: now, DurationMs: 1000},
				{ChapterID: 999999, StartedAt: now.Add(-time.Second), DurationMs: 1000},
			},
		}, &rec)
		if rec.Skipped != 1 {
			t.Fatalf("recordReading skipped = %d, want 1", rec.Skipped)
		}
		// Admin with local chapter -> 200.
		fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/reading/sessions", fix.adminToken, api.ReadingSessions{
			Sessions: []api.ReadingSession{
				{ChapterID: lc1, StartedAt: now, DurationMs: 1000},
			},
		}, nil)
	})

	t.Run("downloadIDs", func(t *testing.T) {
		for _, tc := range []struct {
			path       string
			userOKCode int
		}{
			{"/api/v1/downloads", http.StatusOK},
			{"/api/v1/downloads/cancel", http.StatusNoContent},
			{"/api/v1/downloads/keep", http.StatusOK},
		} {
			fix.env.want(http.StatusNotFound, http.MethodPost, tc.path, fix.userToken,
				api.DownloadRequest{ChapterIDs: []int64{rcOldest, lc1}}, nil)
			fix.env.want(tc.userOKCode, http.MethodPost, tc.path, fix.userToken,
				api.DownloadRequest{ChapterIDs: []int64{rcOldest}}, nil)
		}
		// Admin delete downloads accepts local chapters.
		fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/downloads/delete", fix.adminToken,
			api.DownloadRequest{ChapterIDs: []int64{lc1}}, nil)
	})

	t.Run("downloadAhead", func(t *testing.T) {
		// Regular user with local anchor -> 404.
		fix.env.want(http.StatusNotFound, http.MethodPut, "/api/v1/downloads/ahead", fix.userToken,
			api.DownloadAhead{Anchor: lc1, ChapterIDs: []int64{rcNext1}}, nil)
		// Regular user with local anchor and empty chapterIds -> 404.
		fix.env.want(http.StatusNotFound, http.MethodPut, "/api/v1/downloads/ahead", fix.userToken,
			api.DownloadAhead{Anchor: lc1}, nil)
		// Negative anchor (empty or non-empty chapterIds) -> 400.
		fix.env.want(http.StatusBadRequest, http.MethodPut, "/api/v1/downloads/ahead", fix.userToken,
			api.DownloadAhead{Anchor: -1}, nil)
		fix.env.want(http.StatusBadRequest, http.MethodPut, "/api/v1/downloads/ahead", fix.userToken,
			api.DownloadAhead{Anchor: -1, ChapterIDs: []int64{rcNext1}}, nil)
		// Regular user with remote anchor and empty chapterIds -> 200.
		fix.env.want(http.StatusOK, http.MethodPut, "/api/v1/downloads/ahead", fix.userToken,
			api.DownloadAhead{Anchor: rcOldest}, nil)
		// Regular user with local successor -> 404.
		fix.env.want(http.StatusNotFound, http.MethodPut, "/api/v1/downloads/ahead", fix.userToken,
			api.DownloadAhead{Anchor: rcOldest, ChapterIDs: []int64{rcNext1, lc1}}, nil)
		// Regular user with remote anchor + remote successors -> 200.
		fix.env.want(http.StatusOK, http.MethodPut, "/api/v1/downloads/ahead", fix.userToken,
			api.DownloadAhead{Anchor: rcOldest, ChapterIDs: []int64{rcNext1, rcNext2}}, nil)
		// Admin bypasses checkLocalChapters and reaches PlanAhead (400 invalid successor instead of 404).
		fix.env.want(http.StatusBadRequest, http.MethodPut, "/api/v1/downloads/ahead", fix.adminToken,
			api.DownloadAhead{Anchor: rcOldest, ChapterIDs: []int64{rcNext1, lc1}}, nil)
	})
}

func TestLocalWriteEndpointsIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	al := trackingtest.NewAniList(t)
	fix := newLocalBatchFixture(t, true, 4, 2, func(cfg *Config) {
		cfg.Tracking = tracking.New(cfg.DB, nil, tracking.NewAniList(al.Config()))
	})

	rm1 := int64(fix.remoteManga[0])
	rm3 := int64(fix.remoteManga[2])
	rm4 := int64(fix.remoteManga[3])
	lm := int64(fix.localManga)
	const unknownID int64 = 999999

	// Baseline: regular user cannot read the hidden local manga.
	var apiErr api.Error
	fix.env.want(http.StatusNotFound, http.MethodGet, fmt.Sprintf("/api/v1/manga/%d", lm), fix.userToken, nil, &apiErr)
	if apiErr.Code != api.CodeNotFound {
		t.Fatalf("baseline GET local manga code = %q, want %q", apiErr.Code, api.CodeNotFound)
	}

	assertUserMetaEmpty := func(t *testing.T, label string) {
		t.Helper()
		var meta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta", fix.userToken, nil, &meta)
		if len(meta.Entries) != 0 {
			t.Fatalf("%s: expected zero user_meta entries, got %+v", label, meta.Entries)
		}
	}

	t.Run("setWorkMarks", func(t *testing.T) {
		// Regular user targeting local manga alone -> 404 not_found, zero writes.
		apiErr := api.Error{}
		fix.env.want(http.StatusNotFound, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{
			{MangaID: lm, Feature: "nsfw", Value: "1"},
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("local work-mark code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}
		assertUserMetaEmpty(t, "after local work-mark")

		// Regular user targeting mixed remote + local batch -> 404 not_found, zero writes (neither remote nor local written).
		apiErr = api.Error{}
		fix.env.want(http.StatusNotFound, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{
			{MangaID: rm1, Feature: "nsfw", Value: "1"},
			{MangaID: lm, Feature: "nsfw", Value: "1"},
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("mixed work-mark code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}
		assertUserMetaEmpty(t, "after mixed work-mark")

		// Empty slice -> 204.
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{}, nil)

		// Unknown manga ID -> preserves store's 404 not_found.
		apiErr = api.Error{}
		fix.env.want(http.StatusNotFound, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{
			{MangaID: unknownID, Feature: "nsfw", Value: "1"},
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("unknown manga work-mark code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}

		// Pure workId mark (MangaID == 0) bypasses checkLocalManga and preserves store's 400 invalid error.
		work, _, err := fix.env.db.SaveWork(ctx, fix.regularUser.ID, 0, 0, fix.remoteManga[0], []model.MangaID{fix.remoteManga[0], fix.remoteManga[1]})
		if err != nil {
			t.Fatal(err)
		}
		apiErr = api.Error{}
		fix.env.want(http.StatusBadRequest, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{
			{WorkID: int64(work.ID), Feature: "favorite", Value: "1001"},
		}, &apiErr)
		if apiErr.Code != api.CodeInvalid {
			t.Fatalf("pure workId mark code = %q, want %q", apiErr.Code, api.CodeInvalid)
		}

		// Remote manga mark with matching workId -> 204.
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{
			{MangaID: rm1, WorkID: int64(work.ID), Feature: "favorite", Value: "1001"},
		}, nil)

		// Standalone remote manga mark -> 204.
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{
			{MangaID: rm3, Feature: "later", Value: "1002"},
		}, nil)

		// Admin targeting local manga -> 204.
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/work-marks", fix.adminToken, []api.WorkMarkEdit{
			{MangaID: lm, Feature: "nsfw", Value: "1"},
		}, nil)
	})

	t.Run("setShelfOverrides", func(t *testing.T) {
		// Create a custom smart shelf for regular user.
		var customShelf api.Shelf
		fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/shelves", fix.userToken, api.SaveShelf{
			Name:  "Synthetic Isolation Shelf",
			Match: "all",
			Rules: []api.ShelfRule{{Field: "unread", Op: "gte", Number: 100000}},
		}, &customShelf)

		// Locate built-in nsfw shelf for regular user and admin.
		findNSFW := func(tok string) int64 {
			t.Helper()
			var shelves []api.ShelfResult
			fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/shelves", tok, nil, &shelves)
			for _, sh := range shelves {
				if sh.System == "nsfw" {
					return sh.ID
				}
			}
			t.Fatalf("built-in nsfw shelf not found in %+v", shelves)
			return 0
		}
		userNSFWShelfID := findNSFW(fix.userToken)
		adminNSFWShelfID := findNSFW(fix.adminToken)

		// Capture baseline user meta count before shelf override attempts.
		var beforeMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta", fix.userToken, nil, &beforeMeta)

		// Regular user on custom shelf with mixed [local, unknown] and [remote, local] -> 404 not_found, zero overrides.
		for _, batch := range [][]int64{{lm}, {lm, unknownID}, {rm1, lm}} {
			apiErr := api.Error{}
			fix.env.want(http.StatusNotFound, http.MethodPut, fmt.Sprintf("/api/v1/shelves/%d/overrides", customShelf.ID), fix.userToken, api.ShelfOverrides{
				MangaIDs: batch,
				Mode:     "exclude",
			}, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("custom shelf overrides %v code = %q, want %q", batch, apiErr.Code, api.CodeNotFound)
			}
		}

		// Verify custom shelf has zero included/excluded overrides written.
		var shelves []api.ShelfResult
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/shelves", fix.userToken, nil, &shelves)
		for _, sh := range shelves {
			if sh.ID == customShelf.ID && (len(sh.Included) != 0 || len(sh.Excluded) != 0) {
				t.Fatalf("custom shelf overrides were written despite local manga rejection: %+v", sh)
			}
		}

		// Regular user on built-in nsfw shelf with [local, unknown] -> 404 not_found, zero user_meta writes.
		apiErr := api.Error{}
		fix.env.want(http.StatusNotFound, http.MethodPut, fmt.Sprintf("/api/v1/shelves/%d/overrides", userNSFWShelfID), fix.userToken, api.ShelfOverrides{
			MangaIDs: []int64{lm, unknownID},
			Mode:     "exclude",
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("nsfw shelf overrides code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}
		var afterMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta", fix.userToken, nil, &afterMeta)
		if len(afterMeta.Entries) != len(beforeMeta.Entries) {
			t.Fatalf("nsfw shelf override wrote user_meta: before=%d after=%d entries=%+v", len(beforeMeta.Entries), len(afterMeta.Entries), afterMeta.Entries)
		}

		// Empty mangaIds -> 204.
		fix.env.want(http.StatusNoContent, http.MethodPut, fmt.Sprintf("/api/v1/shelves/%d/overrides", customShelf.ID), fix.userToken, api.ShelfOverrides{
			MangaIDs: []int64{},
			Mode:     "exclude",
		}, nil)

		// Remote manga and unknown ID -> 204 (preserves existing behavior).
		fix.env.want(http.StatusNoContent, http.MethodPut, fmt.Sprintf("/api/v1/shelves/%d/overrides", customShelf.ID), fix.userToken, api.ShelfOverrides{
			MangaIDs: []int64{rm1, unknownID},
			Mode:     "include",
		}, nil)

		// Admin on built-in nsfw shelf with local manga -> 204.
		fix.env.want(http.StatusNoContent, http.MethodPut, fmt.Sprintf("/api/v1/shelves/%d/overrides", adminNSFWShelfID), fix.adminToken, api.ShelfOverrides{
			MangaIDs: []int64{lm},
			Mode:     "exclude",
		}, nil)
	})

	t.Run("bindTrack", func(t *testing.T) {
		// Log in both regular user and admin to the fake AniList tracker.
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerAniList), fix.userToken, api.TrackerLogin{Token: "al-token"}, nil)
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerAniList), fix.adminToken, api.TrackerLogin{Token: "al-token"}, nil)

		// Regular user binding local manga -> 404 not_found, zero track records written.
		apiErr := api.Error{}
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/tracks", lm), fix.userToken, api.TrackBind{
			TrackerID: int64(model.TrackerAniList),
			RemoteID:  1001,
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("bindTrack local code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}
		var tracks api.Tracks
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/tracks", fix.userToken, nil, &tracks)
		if len(tracks.Tracks) != 0 {
			t.Fatalf("bindTrack created track record for local manga: %+v", tracks.Tracks)
		}

		// Regular user binding unknown manga -> preserves 404 not_found.
		apiErr = api.Error{}
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/tracks", unknownID), fix.userToken, api.TrackBind{
			TrackerID: int64(model.TrackerAniList),
			RemoteID:  1001,
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("bindTrack unknown code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}

		// Regular user binding remote manga -> 200.
		var bound api.Track
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/tracks", rm1), fix.userToken, api.TrackBind{
			TrackerID: int64(model.TrackerAniList),
			RemoteID:  1001,
		}, &bound)
		if bound.MangaID != rm1 {
			t.Fatalf("bindTrack remote = %+v, want mangaID %d", bound, rm1)
		}

		// Admin binding local manga -> 200.
		bound = api.Track{}
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/tracks", lm), fix.adminToken, api.TrackBind{
			TrackerID: int64(model.TrackerAniList),
			RemoteID:  1001,
		}, &bound)
		if bound.MangaID != lm {
			t.Fatalf("bindTrack admin local = %+v, want mangaID %d", bound, lm)
		}
	})

	t.Run("migrate", func(t *testing.T) {
		// Regular user migrating from local -> remote: must return 404 not_found (never 503 unavailable from m.Refresh).
		apiErr := api.Error{}
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", lm), fix.userToken, api.MigrateRequest{
			TargetID: rm1,
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("migrate from=local code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}

		// Regular user migrating from remote -> local: must return 404 not_found.
		apiErr = api.Error{}
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", rm1), fix.userToken, api.MigrateRequest{
			TargetID: lm,
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("migrate to=local code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}

		// Regular user migrating from unknown -> remote: preserves 404 not_found.
		apiErr = api.Error{}
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", unknownID), fix.userToken, api.MigrateRequest{
			TargetID: rm1,
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("migrate unknown from code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}

		// Regular user migrating remote -> remote bypasses checkLocalManga and reaches m.Refresh (503 unavailable for synthetic plugin).
		apiErr = api.Error{}
		fix.env.want(http.StatusServiceUnavailable, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", rm3), fix.userToken, api.MigrateRequest{
			TargetID: rm4,
		}, &apiErr)
		if apiErr.Code != api.CodeUnavailable {
			t.Fatalf("migrate remote->remote code = %q, want %q", apiErr.Code, api.CodeUnavailable)
		}

		// Admin migrating local -> remote bypasses checkLocalManga and reaches m.Refresh (503 unavailable for synthetic plugin).
		apiErr = api.Error{}
		fix.env.want(http.StatusServiceUnavailable, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/migrate", lm), fix.adminToken, api.MigrateRequest{
			TargetID: rm1,
		}, &apiErr)
		if apiErr.Code != api.CodeUnavailable {
			t.Fatalf("migrate admin local->remote code = %q, want %q", apiErr.Code, api.CodeUnavailable)
		}
	})
}

func TestLocalBatchPermissionCheckNoNPlusOne(t *testing.T) {
	// 4 manga * 51 chapters = 204 remote chapters; first 51 belong to the same manga (for downloadAhead).
	fix := newLocalBatchFixture(t, true, 4, 51)
	if len(fix.remoteChaps) < 200 {
		t.Fatalf("got %d remote chapters, want >= 200", len(fix.remoteChaps))
	}
	// Pause background download workers so testing.AllocsPerRun only measures
	// the synchronous HTTP request path without background goroutine noise.
	if err := fix.env.s.Sources.PauseDownloads(); err != nil {
		t.Fatal(err)
	}

	chIDs := make([]int64, 200)
	for i := range 200 {
		chIDs[i] = int64(fix.remoteChaps[i])
	}
	readTrue := true

	const maxExtraAllocs = 500
	measureExtraAllocs := func(t *testing.T, name, method, path string, body any, wantStatus int) float64 {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		runOnce := func(token string) {
			req := httptest.NewRequest(method, path, bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			fix.env.h.ServeHTTP(rec, req)
			if rec.Code != wantStatus {
				t.Fatalf("%s (%s): status=%d want=%d body=%s", name, path, rec.Code, wantStatus, rec.Body.String())
			}
		}
		// Warm up.
		runOnce(fix.adminToken)
		runOnce(fix.userToken)
		// AllocsPerRun counts the whole process, so a garbage collection or background work can add a thousand or more
		// allocations to a run. They only ever add, while a query per item raises every run: compare the lowest counts.
		lowest := func(token string, runs int, enough func(float64) bool) float64 {
			low := math.Inf(1)
			for range runs {
				low = min(low, testing.AllocsPerRun(1, func() { runOnce(token) }))
				if enough(low) {
					break
				}
			}
			return low
		}
		adminAllocs := lowest(fix.adminToken, 5, func(float64) bool { return false })
		userAllocs := lowest(fix.userToken, 20, func(n float64) bool { return n-adminAllocs <= maxExtraAllocs })
		extra := userAllocs - adminAllocs
		t.Logf("%s: admin=%.0f allocs/op, user=%.0f allocs/op, extra=%.0f allocs/op", name, adminAllocs, userAllocs, extra)
		return extra
	}

	t.Run("patchChapters", func(t *testing.T) {
		extra := measureExtraAllocs(t, "patchChapters(200)", http.MethodPatch, "/api/v1/chapters/state",
			api.PatchChapters{ChapterIDs: chIDs, Read: &readTrue}, http.StatusOK)
		if extra > maxExtraAllocs {
			t.Fatalf("patchChapters(200) local permission check triggered N+1 overhead: extra=%.0f allocs/op (want <= %d)", extra, maxExtraAllocs)
		}
	})

	t.Run("setMeta", func(t *testing.T) {
		entries := make([]api.MetaEntry, 0, len(chIDs)+len(fix.remoteManga))
		for _, cid := range chIDs {
			entries = append(entries, api.MetaEntry{
				MetaKey: api.MetaKey{Scope: string(model.MetaChapter), Target: cid, Key: "k"},
				Value:   "v",
			})
		}
		for _, mid := range fix.remoteManga {
			entries = append(entries, api.MetaEntry{
				MetaKey: api.MetaKey{Scope: string(model.MetaManga), Target: int64(mid), Key: "k"},
				Value:   "v",
			})
		}
		extra := measureExtraAllocs(t, "setMeta(204)", http.MethodPut, "/api/v1/meta",
			api.MetaList{Entries: entries}, http.StatusNoContent)
		if extra > maxExtraAllocs {
			t.Fatalf("setMeta(204) local permission check triggered N+1 overhead: extra=%.0f allocs/op (want <= %d)", extra, maxExtraAllocs)
		}
	})

	t.Run("recordReading", func(t *testing.T) {
		now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
		sessions := make([]api.ReadingSession, len(chIDs))
		for i, cid := range chIDs {
			sessions[i] = api.ReadingSession{
				ChapterID:  cid,
				StartedAt:  now.Add(-time.Duration(i) * time.Second),
				DurationMs: 1000,
			}
		}
		extra := measureExtraAllocs(t, "recordReading(200)", http.MethodPost, "/api/v1/reading/sessions",
			api.ReadingSessions{Sessions: sessions}, http.StatusOK)
		if extra > maxExtraAllocs {
			t.Fatalf("recordReading(200) local permission check triggered N+1 overhead: extra=%.0f allocs/op (want <= %d)", extra, maxExtraAllocs)
		}
	})

	t.Run("cancelDownloads", func(t *testing.T) {
		extra := measureExtraAllocs(t, "cancelDownloads(200)", http.MethodPost, "/api/v1/downloads/cancel",
			api.DownloadRequest{ChapterIDs: chIDs}, http.StatusNoContent)
		if extra > maxExtraAllocs {
			t.Fatalf("cancelDownloads(200) local permission check triggered N+1 overhead: extra=%.0f allocs/op (want <= %d)", extra, maxExtraAllocs)
		}
	})

	t.Run("downloadAhead", func(t *testing.T) {
		// Oldest chapter of manga 0 is index 50; successors in reading order are 49..0.
		anchor := int64(fix.remoteChaps[50])
		successors := make([]int64, 50)
		for i := range 50 {
			successors[i] = int64(fix.remoteChaps[49-i])
		}
		extra := measureExtraAllocs(t, "downloadAhead(50)", http.MethodPut, "/api/v1/downloads/ahead",
			api.DownloadAhead{Anchor: anchor, ChapterIDs: successors}, http.StatusOK)
		if extra > maxExtraAllocs {
			t.Fatalf("downloadAhead(50) local permission check triggered N+1 overhead: extra=%.0f allocs/op (want <= %d)", extra, maxExtraAllocs)
		}
	})

	t.Run("chaptersOf", func(t *testing.T) {
		const maxChaptersOfExtraAllocs = 200
		chapFix := newLocalBatchFixture(t, false, 200, 1)
		mangaIDs := make([]int64, len(chapFix.remoteManga))
		for i, id := range chapFix.remoteManga {
			mangaIDs[i] = int64(id)
		}
		payload, err := json.Marshal(api.MangaIDs{IDs: mangaIDs})
		if err != nil {
			t.Fatal(err)
		}
		runOnce := func(token string) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/chapters/of", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			chapFix.env.h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("chaptersOf(200): status=%d want=%d body=%s", rec.Code, http.StatusOK, rec.Body.String())
			}
		}
		runOnce(chapFix.adminToken)
		runOnce(chapFix.userToken)
		lowest := func(token string, runs int, enough func(float64) bool) float64 {
			low := math.Inf(1)
			for range runs {
				low = min(low, testing.AllocsPerRun(1, func() { runOnce(token) }))
				if enough(low) {
					break
				}
			}
			return low
		}
		adminAllocs := lowest(chapFix.adminToken, 5, func(float64) bool { return false })
		userAllocs := lowest(chapFix.userToken, 20, func(n float64) bool { return n-adminAllocs <= maxChaptersOfExtraAllocs })
		extra := userAllocs - adminAllocs
		t.Logf("chaptersOf(200): admin=%.0f allocs/op, user=%.0f allocs/op, extra=%.0f allocs/op", adminAllocs, userAllocs, extra)
		if extra > maxChaptersOfExtraAllocs {
			t.Fatalf("chaptersOf(200) local permission check triggered N+1 overhead: extra=%.0f allocs/op (want <= %d)", extra, maxChaptersOfExtraAllocs)
		}
	})

	t.Run("saveWork", func(t *testing.T) {
		workFix := newLocalBatchFixture(t, false, store.MaxWorkMembers, 1)
		mangaIDs := make([]int64, len(workFix.remoteManga))
		for i, id := range workFix.remoteManga {
			mangaIDs[i] = int64(id)
		}
		payload, err := json.Marshal(api.SaveWork{
			PrimaryMangaID: mangaIDs[0],
			MangaIDs:       mangaIDs,
		})
		if err != nil {
			t.Fatal(err)
		}
		runOnce := func(token string) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/works", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			workFix.env.h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("saveWork(%d): status=%d want=%d body=%s", len(mangaIDs), rec.Code, http.StatusOK, rec.Body.String())
			}
		}
		runOnce(workFix.adminToken)
		runOnce(workFix.userToken)
		lowest := func(token string, runs int, enough func(float64) bool) float64 {
			low := math.Inf(1)
			for range runs {
				low = min(low, testing.AllocsPerRun(1, func() { runOnce(token) }))
				if enough(low) {
					break
				}
			}
			return low
		}
		adminAllocs := lowest(workFix.adminToken, 5, func(float64) bool { return false })
		userAllocs := lowest(workFix.userToken, 20, func(n float64) bool { return n-adminAllocs <= maxExtraAllocs })
		extra := userAllocs - adminAllocs
		t.Logf("saveWork(%d): admin=%.0f allocs/op, user=%.0f allocs/op, extra=%.0f allocs/op", len(mangaIDs), adminAllocs, userAllocs, extra)
		if extra > maxExtraAllocs {
			t.Fatalf("saveWork(%d) local permission check triggered N+1 overhead: extra=%.0f allocs/op (want <= %d)", len(mangaIDs), extra, maxExtraAllocs)
		}
	})

	t.Run("editWorkLibrary", func(t *testing.T) {
		libFix := newLocalBatchFixture(t, false, 200, 1)
		targets := make([]api.WorkLibraryTarget, len(libFix.remoteManga))
		for i, id := range libFix.remoteManga {
			targets[i] = api.WorkLibraryTarget{MangaID: int64(id)}
		}
		payload, err := json.Marshal(api.WorkLibraryEdit{
			Action:  "remove",
			Targets: targets,
		})
		if err != nil {
			t.Fatal(err)
		}
		runOnce := func(token string) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/library/works", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			libFix.env.h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("editWorkLibrary(%d): status=%d want=%d body=%s", len(targets), rec.Code, http.StatusNoContent, rec.Body.String())
			}
		}
		runOnce(libFix.adminToken)
		runOnce(libFix.userToken)
		lowest := func(token string, runs int, enough func(float64) bool) float64 {
			low := math.Inf(1)
			for range runs {
				low = min(low, testing.AllocsPerRun(1, func() { runOnce(token) }))
				if enough(low) {
					break
				}
			}
			return low
		}
		adminAllocs := lowest(libFix.adminToken, 5, func(float64) bool { return false })
		userAllocs := lowest(libFix.userToken, 20, func(n float64) bool { return n-adminAllocs <= maxExtraAllocs })
		extra := userAllocs - adminAllocs
		t.Logf("editWorkLibrary(%d): admin=%.0f allocs/op, user=%.0f allocs/op, extra=%.0f allocs/op", len(targets), adminAllocs, userAllocs, extra)
		if extra > maxExtraAllocs {
			t.Fatalf("editWorkLibrary(%d) local permission check triggered N+1 overhead: extra=%.0f allocs/op (want <= %d)", len(targets), extra, maxExtraAllocs)
		}
	})
}

func TestLocalBatchWorksAndLibraryContract(t *testing.T) {
	fix := newLocalBatchFixture(t, false, 3, 1)
	r1 := int64(fix.remoteManga[0])
	r2 := int64(fix.remoteManga[1])
	r3 := int64(fix.remoteManga[2])
	loc := int64(fix.localManga)
	const unknownID int64 = 999999

	want := func(t *testing.T, status int, method, path, token string, body, out any) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		fix.env.h.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, rec.Code, status, rec.Body.String())
		}
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatalf("decode %s %s: %v (body=%s)", method, path, err, rec.Body.String())
			}
		}
	}

	t.Run("editWorkLibrary_contract_parity", func(t *testing.T) {
		for _, role := range []struct {
			name  string
			token string
		}{
			{"admin", fix.adminToken},
			{"user", fix.userToken},
		} {
			t.Run(role.name, func(t *testing.T) {
				// Idempotent remove on unknown manga ID returns 204 for both admin and non-admin.
				want(t, http.StatusNoContent, http.MethodPost, "/api/v1/library/works", role.token, api.WorkLibraryEdit{
					Action:  "remove",
					Targets: []api.WorkLibraryTarget{{MangaID: unknownID}},
				}, nil)

				// Invalid action with unknown manga ID returns 400 invalid for both admin and non-admin.
				var apiErr api.Error
				want(t, http.StatusBadRequest, http.MethodPost, "/api/v1/library/works", role.token, api.WorkLibraryEdit{
					Action:  "invalid-action",
					Targets: []api.WorkLibraryTarget{{MangaID: unknownID}},
				}, &apiErr)
				if apiErr.Code != api.CodeInvalid {
					t.Fatalf("invalid action code = %q, want %q", apiErr.Code, api.CodeInvalid)
				}

				// Non-positive manga ID returns 400 invalid for both admin and non-admin.
				apiErr = api.Error{}
				want(t, http.StatusBadRequest, http.MethodPost, "/api/v1/library/works", role.token, api.WorkLibraryEdit{
					Action:  "remove",
					Targets: []api.WorkLibraryTarget{{MangaID: 0}},
				}, &apiErr)
				if apiErr.Code != api.CodeInvalid {
					t.Fatalf("non-positive target code = %q, want %q", apiErr.Code, api.CodeInvalid)
				}
			})
		}

		// Mixed batch containing a hidden local manga must be rejected with 404 for non-admin,
		// while admin succeeds.
		mixed := api.WorkLibraryEdit{
			Action: "remove",
			Targets: []api.WorkLibraryTarget{
				{MangaID: r1},
				{MangaID: unknownID},
				{MangaID: loc},
			},
		}
		var apiErr api.Error
		want(t, http.StatusNotFound, http.MethodPost, "/api/v1/library/works", fix.userToken, mixed, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("user mixed local remove code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}
		want(t, http.StatusNoContent, http.MethodPost, "/api/v1/library/works", fix.adminToken, mixed, nil)
	})

	t.Run("saveWork_contract_parity", func(t *testing.T) {
		for _, role := range []struct {
			name  string
			token string
		}{
			{"admin", fix.adminToken},
			{"user", fix.userToken},
		} {
			t.Run(role.name, func(t *testing.T) {
				// Non-positive member in create returns 400 invalid.
				var apiErr api.Error
				want(t, http.StatusBadRequest, http.MethodPost, "/api/v1/works", role.token, api.SaveWork{
					PrimaryMangaID: r1,
					MangaIDs:       []int64{0, r1},
				}, &apiErr)
				if apiErr.Code != api.CodeInvalid {
					t.Fatalf("create non-positive member code = %q, want %q", apiErr.Code, api.CodeInvalid)
				}

				// Single unknown member in create returns 400 invalid.
				apiErr = api.Error{}
				want(t, http.StatusBadRequest, http.MethodPost, "/api/v1/works", role.token, api.SaveWork{
					PrimaryMangaID: unknownID,
					MangaIDs:       []int64{unknownID},
				}, &apiErr)
				if apiErr.Code != api.CodeInvalid {
					t.Fatalf("create unknown single member code = %q, want %q", apiErr.Code, api.CodeInvalid)
				}

				// Create a valid work, then test PUT /api/v1/works/{id} with non-positive member -> 400 invalid.
				var created api.Work
				want(t, http.StatusOK, http.MethodPost, "/api/v1/works", role.token, api.SaveWork{
					PrimaryMangaID: r1,
					MangaIDs:       []int64{r1, r2},
				}, &created)

				apiErr = api.Error{}
				want(t, http.StatusBadRequest, http.MethodPut, fmt.Sprintf("/api/v1/works/%d", created.ID), role.token, api.SaveWork{
					Revision:       created.Revision,
					PrimaryMangaID: r1,
					MangaIDs:       []int64{0, r1},
				}, &apiErr)
				if apiErr.Code != api.CodeInvalid {
					t.Fatalf("replace non-positive member code = %q, want %q", apiErr.Code, api.CodeInvalid)
				}
			})
		}

		// Non-admin including hidden local manga in mangaIds (mixed with remote and unknown) gets 404.
		var apiErr api.Error
		want(t, http.StatusNotFound, http.MethodPost, "/api/v1/works", fix.userToken, api.SaveWork{
			PrimaryMangaID: r3,
			MangaIDs:       []int64{r3, unknownID, loc},
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("user create with local member code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}

		// Non-admin including hidden local manga only in primaryMangaId also gets 404.
		apiErr = api.Error{}
		want(t, http.StatusNotFound, http.MethodPost, "/api/v1/works", fix.userToken, api.SaveWork{
			PrimaryMangaID: loc,
			MangaIDs:       []int64{r1, r2},
		}, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("user create with local primary code = %q, want %q", apiErr.Code, api.CodeNotFound)
		}

		// Admin can still create a work containing local manga.
		var adminWork api.Work
		want(t, http.StatusOK, http.MethodPost, "/api/v1/works", fix.adminToken, api.SaveWork{
			PrimaryMangaID: loc,
			MangaIDs:       []int64{loc, r3},
		}, &adminWork)
		if adminWork.PrimaryMangaID != loc || len(adminWork.MangaIDs) != 2 {
			t.Fatalf("admin local work = %+v, want primary=%d with 2 members", adminWork, loc)
		}
	})
}

func TestLocalBatchChaptersOfVisibility(t *testing.T) {
	fix := newLocalBatchFixture(t, false, 2, 2)
	r1, r2 := int64(fix.remoteManga[0]), int64(fix.remoteManga[1])
	loc := int64(fix.localManga)
	const unknown int64 = 999999

	// Non-admin with mixed remote/local/unknown/duplicate IDs in reverse order:
	// local and unknown are silently skipped; duplicates are emitted once in first-seen order.
	var userChs []api.Chapter
	fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/chapters/of", fix.userToken,
		api.MangaIDs{IDs: []int64{r2, loc, unknown, r1, r2, loc}}, &userChs)
	if len(userChs) != 4 {
		t.Fatalf("user chapters len = %d, want 4", len(userChs))
	}
	if userChs[0].MangaID != r2 || userChs[1].MangaID != r2 || userChs[2].MangaID != r1 || userChs[3].MangaID != r1 {
		t.Fatalf("user chapters order = [%d %d %d %d], want [%d %d %d %d]",
			userChs[0].MangaID, userChs[1].MangaID, userChs[2].MangaID, userChs[3].MangaID, r2, r2, r1, r1)
	}

	// Admin sees both remote and local manga chapters in requested order.
	var adminChs []api.Chapter
	fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/chapters/of", fix.adminToken,
		api.MangaIDs{IDs: []int64{r2, loc, unknown, r1, r2}}, &adminChs)
	if len(adminChs) != 6 {
		t.Fatalf("admin chapters len = %d, want 6", len(adminChs))
	}
	if adminChs[0].MangaID != r2 || adminChs[2].MangaID != loc || adminChs[4].MangaID != r1 {
		t.Fatalf("admin chapters manga order mismatch: %+v", adminChs)
	}

	// Non-admin with only local and unknown IDs gets 200 OK with JSON [] (not null, not 404).
	for name, ids := range map[string][]int64{
		"only_local_single": {loc},
		"only_local_multi":  {loc, unknown},
		"empty":             {},
	} {
		t.Run(name, func(t *testing.T) {
			payload, err := json.Marshal(api.MangaIDs{IDs: ids})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/chapters/of", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+fix.userToken)
			rec := httptest.NewRecorder()
			fix.env.h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status=%d want=200 body=%s", name, rec.Code, rec.Body.String())
			}
			if got := string(bytes.TrimSpace(rec.Body.Bytes())); got != "[]" {
				t.Fatalf("%s: body=%s want=[]", name, got)
			}
		})
	}
}

func TestNonAdminLocalMetaIsolation(t *testing.T) {
	ctx := t.Context()
	fix := newLocalBatchFixture(t, false, 2, 1)

	rm := int64(fix.remoteManga[0])
	rc := int64(fix.remoteChaps[0])
	lm := int64(fix.localManga)
	lc := int64(fix.localChapters[0])
	const unknownID int64 = 999999

	lmHex := fmt.Sprintf("0x%X", lm)
	lmOct := fmt.Sprintf("0o%o", lm)
	lmBin := fmt.Sprintf("0b%b", lm)

	assertGlobalSukimiMetaEmpty := func(t *testing.T, label string) {
		t.Helper()
		var meta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta?scope=global&prefix=sukimi.", fix.userToken, nil, &meta)
		if len(meta.Entries) != 0 {
			t.Fatalf("%s: expected zero global sukimi.* meta entries, got %+v", label, meta.Entries)
		}
	}

	t.Run("setMeta_blocks_legacy_global_local_keys", func(t *testing.T) {
		cases := []struct {
			name    string
			entries []api.MetaEntry
		}{
			{
				name: "decimal_favorite",
				entries: []api.MetaEntry{
					{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.favorite.%d", lm)}, Value: "1001"},
				},
			},
			{
				name: "hex_favorite",
				entries: []api.MetaEntry{
					{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: "sukimi.favorite." + lmHex}, Value: "1002"},
				},
			},
			{
				name: "octal_later",
				entries: []api.MetaEntry{
					{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: "sukimi.later." + lmOct}, Value: "1003"},
				},
			},
			{
				name: "binary_tags",
				entries: []api.MetaEntry{
					{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: "sukimi.tags." + lmBin}, Value: `{"add":["synthetic"]}`},
				},
			},
			{
				name: "decimal_nsfw_manga",
				entries: []api.MetaEntry{
					{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.nsfw.m.%d", lm)}, Value: "1"},
				},
			},
			{
				name: "mixed_remote_and_local_hex",
				entries: []api.MetaEntry{
					{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.favorite.%d", rm)}, Value: "1004"},
					{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: "sukimi.favorite." + lmHex}, Value: "1005"},
				},
			},
		}

		for _, tc := range cases {
			var apiErr api.Error
			fix.env.want(http.StatusNotFound, http.MethodPut, "/api/v1/meta", fix.userToken, api.MetaList{Entries: tc.entries}, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("%s: code = %q, want %q", tc.name, apiErr.Code, api.CodeNotFound)
			}
			assertGlobalSukimiMetaEmpty(t, tc.name)
		}
	})

	t.Run("deleteMeta_blocks_local_targets", func(t *testing.T) {
		// Seed remote entries via HTTP and legacy/local entries directly in DB to verify zero deletions.
		remoteGlobalKey := api.MetaKey{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.tags.%d", rm)}
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/meta", fix.userToken, api.MetaList{
			Entries: []api.MetaEntry{{MetaKey: remoteGlobalKey, Value: `{"add":["remote-keep"]}`}},
		}, nil)

		localMangaKey := model.MetaKey{Scope: model.MetaManga, TargetID: lm, Key: "synthetic.note"}
		localChapterKey := model.MetaKey{Scope: model.MetaChapter, TargetID: lc, Key: "synthetic.note"}
		localGlobalFavKey := model.MetaKey{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.favorite.%d", lm)}
		localGlobalTagsKey := model.MetaKey{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.tags.%d", lm)}
		if err := fix.env.db.SetMeta(ctx, fix.regularUser.ID, map[model.MetaKey]string{
			localMangaKey:      "keep-manga",
			localChapterKey:    "keep-chapter",
			localGlobalFavKey:  "2001",
			localGlobalTagsKey: `{"add":["keep-local"]}`,
		}); err != nil {
			t.Fatalf("seed local meta: %v", err)
		}

		cases := []struct {
			name string
			keys []api.MetaKey
		}{
			{
				name: "local_manga",
				keys: []api.MetaKey{{Scope: string(model.MetaManga), Target: lm, Key: "synthetic.note"}},
			},
			{
				name: "local_chapter",
				keys: []api.MetaKey{{Scope: string(model.MetaChapter), Target: lc, Key: "synthetic.note"}},
			},
			{
				name: "local_global_decimal",
				keys: []api.MetaKey{{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.favorite.%d", lm)}},
			},
			{
				name: "local_global_hex",
				keys: []api.MetaKey{{Scope: string(model.MetaGlobal), Key: "sukimi.tags." + lmHex}},
			},
			{
				name: "mixed_remote_and_local",
				keys: []api.MetaKey{
					remoteGlobalKey,
					{Scope: string(model.MetaManga), Target: lm, Key: "synthetic.note"},
				},
			},
		}

		for _, tc := range cases {
			var apiErr api.Error
			fix.env.want(http.StatusNotFound, http.MethodPost, "/api/v1/meta/delete", fix.userToken, api.MetaDelete{Keys: tc.keys}, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("%s: code = %q, want %q", tc.name, apiErr.Code, api.CodeNotFound)
			}
		}

		// Verify none of the seeded remote or local entries were deleted.
		mangaMeta, err := fix.env.db.ListMeta(ctx, fix.regularUser.ID, store.MetaFilter{Scope: model.MetaManga, Target: &lm})
		if err != nil || mangaMeta[localMangaKey] != "keep-manga" {
			t.Fatalf("local manga meta after rejected deletes = %+v, err=%v", mangaMeta, err)
		}
		chapMeta, err := fix.env.db.ListMeta(ctx, fix.regularUser.ID, store.MetaFilter{Scope: model.MetaChapter, Target: &lc})
		if err != nil || chapMeta[localChapterKey] != "keep-chapter" {
			t.Fatalf("local chapter meta after rejected deletes = %+v, err=%v", chapMeta, err)
		}
		globalMeta, err := fix.env.db.ListMeta(ctx, fix.regularUser.ID, store.MetaFilter{Scope: model.MetaGlobal, Prefix: "sukimi."})
		if err != nil {
			t.Fatalf("list global meta: %v", err)
		}
		if globalMeta[localGlobalFavKey] != "2001" {
			t.Fatalf("local favorite meta after rejected deletes = %q, want 2001", globalMeta[localGlobalFavKey])
		}
		if globalMeta[localGlobalTagsKey] != `{"add":["keep-local"]}` {
			t.Fatalf("local tags meta after rejected deletes = %q", globalMeta[localGlobalTagsKey])
		}
		if globalMeta[fromAPIMetaKey(remoteGlobalKey)] != `{"add":["remote-keep"]}` {
			t.Fatalf("remote tags meta after mixed rejected delete = %q", globalMeta[fromAPIMetaKey(remoteGlobalKey)])
		}
	})

	t.Run("preserves_allowed_contracts", func(t *testing.T) {
		// Non-admin: remote manga/chapter/global, unknown IDs, category scope, and non-manga nsfw global keys all succeed with 204.
		allowedEntries := []api.MetaEntry{
			{MetaKey: api.MetaKey{Scope: string(model.MetaManga), Target: rm, Key: "synthetic.k"}, Value: "v1"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaChapter), Target: rc, Key: "synthetic.k"}, Value: "v2"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.favorite.%d", rm)}, Value: "3001"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.favorite.%d", unknownID)}, Value: "3002"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaManga), Target: unknownID, Key: "synthetic.u"}, Value: "v3"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaChapter), Target: unknownID, Key: "synthetic.u"}, Value: "v4"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaCategory), Target: 1, Key: "synthetic.cat"}, Value: "v5"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.nsfw.c.%d", lm)}, Value: "1"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.nsfw.s.%d", lm)}, Value: "1"},
		}
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/meta", fix.userToken, api.MetaList{Entries: allowedEntries}, nil)

		allowedKeys := make([]api.MetaKey, len(allowedEntries))
		for i, e := range allowedEntries {
			allowedKeys[i] = e.MetaKey
		}
		fix.env.want(http.StatusNoContent, http.MethodPost, "/api/v1/meta/delete", fix.userToken, api.MetaDelete{Keys: allowedKeys}, nil)

		// Admin: local manga, local chapter, and local legacy global keys all succeed with 204.
		adminEntries := []api.MetaEntry{
			{MetaKey: api.MetaKey{Scope: string(model.MetaManga), Target: lm, Key: "synthetic.admin"}, Value: "a1"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaChapter), Target: lc, Key: "synthetic.admin"}, Value: "a2"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: fmt.Sprintf("sukimi.favorite.%d", lm)}, Value: "4001"},
			{MetaKey: api.MetaKey{Scope: string(model.MetaGlobal), Key: "sukimi.tags." + lmHex}, Value: `{"add":["admin-tag"]}`},
		}
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/meta", fix.adminToken, api.MetaList{Entries: adminEntries}, nil)

		adminKeys := make([]api.MetaKey, len(adminEntries))
		for i, e := range adminEntries {
			adminKeys[i] = e.MetaKey
		}
		fix.env.want(http.StatusNoContent, http.MethodPost, "/api/v1/meta/delete", fix.adminToken, api.MetaDelete{Keys: adminKeys}, nil)
	})
}

func TestLocalReadEndpointsIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fix := newLocalBatchFixture(t, false, 2, 2)

	// Add two more local manga under the same local source so we can test both
	// a mixed-source work (local primary + remote secondary) and a local-only work.
	localExtra, err := fix.env.db.AddBrowsedManga(ctx, fix.lc.SourceID(), []model.MangaInfo{
		{URL: "/local/synthetic-local-only-1", Title: "Synthetic Local Only Book 1"},
		{URL: "/local/synthetic-local-only-2", Title: "Synthetic Local Only Book 2"},
	})
	if err != nil || len(localExtra) != 2 {
		t.Fatalf("seed extra local manga: %+v %v", localExtra, err)
	}
	localManga1 := fix.localManga
	localManga2 := localExtra[0].ID
	localManga3 := localExtra[1].ID
	localCh1 := fix.localChapters[0]
	localCh2 := fix.localChapters[1]
	remoteManga1 := fix.remoteManga[0]
	remoteCh1 := fix.remoteChaps[0]
	remoteCh2 := fix.remoteChaps[1]

	baseTime := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	seedUserData := func(uid model.UserID) (mixedWorkID, localOnlyWorkID model.WorkID) {
		t.Helper()
		for _, mid := range []model.MangaID{localManga1, remoteManga1} {
			if err := fix.env.db.AddToLibrary(ctx, uid, mid); err != nil {
				t.Fatalf("AddToLibrary(%d): %v", mid, err)
			}
		}
		readTrue := true
		// Mark both local chapters read (finished=1) and 1 of 2 remote chapters read (finished=0).
		if _, err := fix.env.db.PatchChapterStatesAndCount(ctx, uid, []model.ChapterID{localCh1, localCh2}, store.StatePatch{
			Read: &readTrue, ReadAt: baseTime.Add(2 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := fix.env.db.PatchChapterStatesAndCount(ctx, uid, []model.ChapterID{remoteCh1}, store.StatePatch{
			Read: &readTrue, ReadAt: baseTime.Add(3 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}

		// Record interleaved remote and local reading sessions (t+1m remote, t+2m local, t+3m remote, t+4m local).
		sessions := []store.ReadSession{
			{
				Chapter:     remoteCh1,
				StartedAt:   baseTime.Add(1 * time.Minute),
				Duration:    2 * time.Minute,
				SessionID:   fmt.Sprintf("u%d-r1", uid),
				EndedAt:     baseTime.Add(3 * time.Minute),
				CompletedAt: baseTime.Add(3 * time.Minute),
				PageCount:   20,
				Pages:       []store.PageRange{{Start: 0, End: 10}},
			},
			{
				Chapter:     localCh1,
				StartedAt:   baseTime.Add(2 * time.Minute),
				Duration:    7 * time.Minute,
				SessionID:   fmt.Sprintf("u%d-l1", uid),
				EndedAt:     baseTime.Add(9 * time.Minute),
				CompletedAt: baseTime.Add(9 * time.Minute),
				PageCount:   30,
				Pages:       []store.PageRange{{Start: 0, End: 25}},
			},
			{
				Chapter:   remoteCh2,
				StartedAt: baseTime.Add(3 * time.Minute),
				Duration:  3 * time.Minute,
				SessionID: fmt.Sprintf("u%d-r2", uid),
				EndedAt:   baseTime.Add(6 * time.Minute),
				PageCount: 20,
				Pages:     []store.PageRange{{Start: 0, End: 5}},
			},
			{
				Chapter:   localCh2,
				StartedAt: baseTime.Add(4 * time.Minute),
				Duration:  11 * time.Minute,
				SessionID: fmt.Sprintf("u%d-l2", uid),
				EndedAt:   baseTime.Add(15 * time.Minute),
				PageCount: 30,
				Pages:     []store.PageRange{{Start: 0, End: 15}},
			},
		}
		if skipped, err := fix.env.db.RecordReading(ctx, uid, sessions); err != nil || skipped != 0 {
			t.Fatalf("RecordReading: skipped=%d err=%v", skipped, err)
		}

		// Mixed-source work with localManga1 as primary (is_primary=1) and remoteManga1 as secondary.
		mixedWork, _, err := fix.env.db.SaveWork(ctx, uid, 0, 0, localManga1, []model.MangaID{localManga1, remoteManga1})
		if err != nil {
			t.Fatalf("SaveWork mixed: %v", err)
		}
		// Local-only work containing only local manga members.
		localOnlyWork, _, err := fix.env.db.SaveWork(ctx, uid, 0, 0, localManga2, []model.MangaID{localManga2, localManga3})
		if err != nil {
			t.Fatalf("SaveWork local-only: %v", err)
		}

		// Seed work mark records for both works.
		if _, err := fix.env.db.SetWorkMarks(ctx, uid, []store.WorkMarkEdit{
			{MangaID: remoteManga1, WorkID: mixedWork.ID, Feature: "nsfw", Value: "1"},
			{MangaID: localManga2, WorkID: localOnlyWork.ID, Feature: "nsfw", Value: "1"},
		}); err != nil {
			t.Fatalf("SetWorkMarks: %v", err)
		}

		// Seed manga, chapter, and global meta (including legacy favorite, nsfw, tags).
		if err := fix.env.db.SetMeta(ctx, uid, map[model.MetaKey]string{
			{Scope: model.MetaManga, TargetID: int64(localManga1), Key: "note"}:                         "local-secret",
			{Scope: model.MetaManga, TargetID: int64(remoteManga1), Key: "note"}:                        "remote-ok",
			{Scope: model.MetaChapter, TargetID: int64(localCh1), Key: "ch-note"}:                       "local-ch-secret",
			{Scope: model.MetaChapter, TargetID: int64(remoteCh1), Key: "ch-note"}:                      "remote-ch-ok",
			{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.favorite.%d", localManga1)}: "1001",
			{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.nsfw.m.%d", localManga1)}:   "1",
			{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.tags.%d", localManga1)}:     `{"add":["LocalTag"]}`,
			{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.nsfw.m.%d", remoteManga1)}:  "1",
			{Scope: model.MetaGlobal, TargetID: 0, Key: "user.pref"}:                                    "dark",
		}); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		return mixedWork.ID, localOnlyWork.ID
	}

	userMixedWork, userLocalOnlyWork := seedUserData(fix.regularUser.ID)
	adminMixedWork, _ := seedUserData(fix.adminUser.ID)

	t.Run("readingSessions", func(t *testing.T) {
		// Explicit local manga, local chapter, and combined probes -> 404 not_found for non-admin.
		for _, path := range []string{
			fmt.Sprintf("/api/v1/reading/sessions?mangaId=%d", localManga1),
			fmt.Sprintf("/api/v1/reading/sessions?chapterId=%d", localCh1),
			fmt.Sprintf("/api/v1/reading/sessions?mangaId=%d&chapterId=%d", localManga1, remoteCh1),
			fmt.Sprintf("/api/v1/reading/sessions?mangaId=%d&chapterId=%d", remoteManga1, localCh1),
		} {
			var apiErr api.Error
			fix.env.want(http.StatusNotFound, http.MethodGet, path, fix.userToken, nil, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("GET %s code = %q, want %q", path, apiErr.Code, api.CodeNotFound)
			}
		}

		// Paginated broad query (limit=1) returns only the 2 remote sessions without breaking cursor.
		var gotSessionIDs []string
		cursor := ""
		for range 5 {
			path := "/api/v1/reading/sessions?limit=1"
			if cursor != "" {
				path += "&cursor=" + cursor
			}
			var page api.ReadingPage
			fix.env.want(http.StatusOK, http.MethodGet, path, fix.userToken, nil, &page)
			for _, e := range page.Entries {
				if e.MangaID == int64(localManga1) || e.SourceID == int64(fix.lc.SourceID()) {
					t.Fatalf("non-admin reading sessions leaked local entry: %+v", e)
				}
				gotSessionIDs = append(gotSessionIDs, e.SessionID)
			}
			if page.Next == "" {
				break
			}
			cursor = page.Next
		}
		if len(gotSessionIDs) != 2 {
			t.Fatalf("non-admin paginated sessions = %v, want 2 remote sessions", gotSessionIDs)
		}

		// Admin retains full access to explicit local query and all 4 sessions.
		var adminLocalPage api.ReadingPage
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/reading/sessions?mangaId=%d", localManga1), fix.adminToken, nil, &adminLocalPage)
		if len(adminLocalPage.Entries) != 2 {
			t.Fatalf("admin local sessions = %d, want 2", len(adminLocalPage.Entries))
		}
	})

	t.Run("readingSamples", func(t *testing.T) {
		// Non-admin requesting local manga alone -> 200 OK with empty slice.
		var localOnly []api.ReadingSample
		fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/reading/samples", fix.userToken, api.MangaIDs{
			IDs: []int64{int64(localManga1)},
		}, &localOnly)
		if len(localOnly) != 0 {
			t.Fatalf("non-admin local readingSamples = %+v, want empty", localOnly)
		}

		// Non-admin requesting mixed [local, remote] -> only remote samples.
		var mixed []api.ReadingSample
		fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/reading/samples", fix.userToken, api.MangaIDs{
			IDs: []int64{int64(localManga1), int64(remoteManga1)},
		}, &mixed)
		if len(mixed) != 2 {
			t.Fatalf("non-admin mixed readingSamples len = %d, want 2 remote samples", len(mixed))
		}
		for _, s := range mixed {
			if s.MangaID == int64(localManga1) || s.SourceID == int64(fix.lc.SourceID()) {
				t.Fatalf("non-admin mixed readingSamples leaked local sample: %+v", s)
			}
		}

		// Admin requesting local manga -> receives local samples.
		var adminSamples []api.ReadingSample
		fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/reading/samples", fix.adminToken, api.MangaIDs{
			IDs: []int64{int64(localManga1)},
		}, &adminSamples)
		if len(adminSamples) != 2 {
			t.Fatalf("admin local readingSamples = %d, want 2", len(adminSamples))
		}
	})

	t.Run("stats", func(t *testing.T) {
		// Explicit local manga, local chapter, and combined probes -> 404 not_found for non-admin.
		for _, path := range []string{
			fmt.Sprintf("/api/v1/stats?mangaId=%d", localManga1),
			fmt.Sprintf("/api/v1/stats?chapterId=%d", localCh1),
			fmt.Sprintf("/api/v1/stats?mangaId=%d&chapterId=%d", localManga1, remoteCh1),
			fmt.Sprintf("/api/v1/stats?mangaId=%d&chapterId=%d", remoteManga1, localCh1),
		} {
			var apiErr api.Error
			fix.env.want(http.StatusNotFound, http.MethodGet, path, fix.userToken, nil, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("GET %s code = %q, want %q", path, apiErr.Code, api.CodeNotFound)
			}
		}

		// Broad all-time stats exclude local manga from library, totals, and topManga.
		var st api.Stats
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/stats?top=10", fix.userToken, nil, &st)
		if st.Library.Manga != 1 || st.Library.Finished != 0 || st.Library.Chapters != 2 || st.Library.Read != 1 {
			t.Fatalf("non-admin library stats = %+v, want {Manga:1 Finished:0 Chapters:2 Read:1}", st.Library)
		}
		if st.DurationMs != (5*time.Minute).Milliseconds() || st.Sessions != 2 || st.ChaptersRead != 1 || st.Reading.Completions != 1 || st.Reading.PagesRead != 15 {
			t.Fatalf("non-admin reading stats leaked local data: duration=%d sessions=%d chaptersRead=%d reading=%+v",
				st.DurationMs, st.Sessions, st.ChaptersRead, st.Reading)
		}
		if len(st.TopManga) != 1 || st.TopManga[0].Manga.ID != int64(remoteManga1) {
			t.Fatalf("non-admin topManga = %+v, want only remoteManga1 (%d)", st.TopManga, remoteManga1)
		}

		// Mixed-source work with local primary falls back to visible remote member in both all-time and windowed groupBy=work.
		since := baseTime.Add(-time.Hour).Format(time.RFC3339)
		for _, path := range []string{
			"/api/v1/stats?groupBy=work&top=10",
			"/api/v1/stats?groupBy=work&top=10&since=" + since,
		} {
			var wst api.Stats
			fix.env.want(http.StatusOK, http.MethodGet, path, fix.userToken, nil, &wst)
			if len(wst.TopWorks) != 1 {
				t.Fatalf("%s: topWorks = %+v, want 1", path, wst.TopWorks)
			}
			w := wst.TopWorks[0]
			if w.WorkID != int64(userMixedWork) || w.Manga.ID != int64(remoteManga1) || w.DurationMs != (5*time.Minute).Milliseconds() {
				t.Fatalf("%s: topWorks[0] = %+v, want work=%d manga=%d duration=%d",
					path, w, userMixedWork, remoteManga1, (5 * time.Minute).Milliseconds())
			}
		}

		// Admin retains full stats including local library, reading time, and local primary work.
		var adminSt api.Stats
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/stats?groupBy=work&top=10", fix.adminToken, nil, &adminSt)
		if adminSt.Library.Manga != 2 || adminSt.Library.Finished != 1 || adminSt.Library.Read != 3 {
			t.Fatalf("admin library stats = %+v, want {Manga:2 Finished:1 Read:3}", adminSt.Library)
		}
		if adminSt.DurationMs != (23*time.Minute).Milliseconds() || len(adminSt.TopWorks) != 1 ||
			adminSt.TopWorks[0].WorkID != int64(adminMixedWork) || adminSt.TopWorks[0].Manga.ID != int64(localManga1) {
			t.Fatalf("admin stats = duration=%d topWorks=%+v, want duration=23m work=%d primary=%d",
				adminSt.DurationMs, adminSt.TopWorks, adminMixedWork, localManga1)
		}
	})

	t.Run("listMeta", func(t *testing.T) {
		// Explicit local manga, local chapter, and combined probes -> 404 not_found for non-admin.
		for _, path := range []string{
			fmt.Sprintf("/api/v1/meta?scope=manga&target=%d", localManga1),
			fmt.Sprintf("/api/v1/meta?scope=chapter&target=%d", localCh1),
			fmt.Sprintf("/api/v1/meta?scope=chapter&manga=%d", localManga1),
			fmt.Sprintf("/api/v1/meta?scope=chapter&target=%d&manga=%d", remoteCh1, localManga1),
			fmt.Sprintf("/api/v1/meta?scope=chapter&target=%d&manga=%d", localCh1, remoteManga1),
		} {
			var apiErr api.Error
			fix.env.want(http.StatusNotFound, http.MethodGet, path, fix.userToken, nil, &apiErr)
			if apiErr.Code != api.CodeNotFound {
				t.Fatalf("GET %s code = %q, want %q", path, apiErr.Code, api.CodeNotFound)
			}
		}

		// Broad scope=manga and scope=chapter exclude local objects.
		var mangaMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta?scope=manga", fix.userToken, nil, &mangaMeta)
		if len(mangaMeta.Entries) != 1 || mangaMeta.Entries[0].Target != int64(remoteManga1) {
			t.Fatalf("non-admin scope=manga meta = %+v, want only remoteManga1", mangaMeta.Entries)
		}

		var chapterMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta?scope=chapter", fix.userToken, nil, &chapterMeta)
		if len(chapterMeta.Entries) != 1 || chapterMeta.Entries[0].Target != int64(remoteCh1) {
			t.Fatalf("non-admin scope=chapter meta = %+v, want only remoteCh1", chapterMeta.Entries)
		}

		// Broad scope=global excludes legacy local manga keys and local-only work, keeps mixed work and remote keys.
		var globalMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta?scope=global", fix.userToken, nil, &globalMeta)
		gotKeys := map[string]bool{}
		for _, e := range globalMeta.Entries {
			gotKeys[e.Key] = true
		}
		for _, forbidden := range []string{
			fmt.Sprintf("sukimi.favorite.%d", localManga1),
			fmt.Sprintf("sukimi.nsfw.m.%d", localManga1),
			fmt.Sprintf("sukimi.tags.%d", localManga1),
			fmt.Sprintf("sukimi.work.%d", userLocalOnlyWork),
		} {
			if gotKeys[forbidden] {
				t.Fatalf("non-admin scope=global meta leaked forbidden key %q: %+v", forbidden, globalMeta.Entries)
			}
		}
		for _, required := range []string{
			"user.pref",
			fmt.Sprintf("sukimi.nsfw.m.%d", remoteManga1),
			fmt.Sprintf("sukimi.work.%d", userMixedWork),
		} {
			if !gotKeys[required] {
				t.Fatalf("non-admin scope=global meta missing expected key %q: %+v", required, globalMeta.Entries)
			}
		}

		// Non-preset global prefix (mayMatchPresetMarks() == false) also filters local legacy keys.
		var nsfwMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta?scope=global&prefix=sukimi.nsfw.", fix.userToken, nil, &nsfwMeta)
		if len(nsfwMeta.Entries) != 1 || nsfwMeta.Entries[0].Key != fmt.Sprintf("sukimi.nsfw.m.%d", remoteManga1) {
			t.Fatalf("non-admin nsfw prefix meta = %+v, want only remoteManga1", nsfwMeta.Entries)
		}

		// Targeted keys query filters local legacy keys and local-only work, keeps mixed work.
		var targetedMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf(
			"/api/v1/meta?scope=global&key=sukimi.favorite.%d&key=sukimi.work.%d&key=sukimi.work.%d",
			localManga1, userLocalOnlyWork, userMixedWork), fix.userToken, nil, &targetedMeta)
		if len(targetedMeta.Entries) != 1 || targetedMeta.Entries[0].Key != fmt.Sprintf("sukimi.work.%d", userMixedWork) {
			t.Fatalf("non-admin targeted global meta = %+v, want only mixed work", targetedMeta.Entries)
		}

		// Admin retains full read access to local manga, chapter, and global meta.
		var adminMangaMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/meta?scope=manga&target=%d", localManga1), fix.adminToken, nil, &adminMangaMeta)
		if len(adminMangaMeta.Entries) != 1 || adminMangaMeta.Entries[0].Value != "local-secret" {
			t.Fatalf("admin local manga meta = %+v, want local-secret", adminMangaMeta.Entries)
		}
	})
}

func TestLocalTrackingAndWorkTrackingIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	al := trackingtest.NewAniList(t)
	fix := newLocalBatchFixture(t, false, 4, 2, func(cfg *Config) {
		cfg.Tracking = tracking.New(cfg.DB, nil, tracking.NewAniList(al.Config()))
	})

	rmStandalone := fix.remoteManga[0]
	rmMixed := fix.remoteManga[1]
	rmWork1 := fix.remoteManga[2]
	rmWork2 := fix.remoteManga[3]
	lm := fix.localManga

	// Log both users into AniList test double.
	fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerAniList), fix.userToken, api.TrackerLogin{Token: "al-token"}, nil)
	fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerAniList), fix.adminToken, api.TrackerLogin{Token: "al-token"}, nil)

	// Seed a standalone remote track and a pre-existing local track for the regular user.
	var userRemoteTrack api.Track
	fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/tracks", rmStandalone), fix.userToken, api.TrackBind{
		TrackerID: int64(model.TrackerAniList), RemoteID: 1001,
	}, &userRemoteTrack)
	userLocalTrack, err := fix.env.db.SaveTrack(ctx, model.Track{
		UserID:          fix.regularUser.ID,
		MangaID:         lm,
		Tracker:         model.TrackerAniList,
		RemoteID:        1002,
		Title:           "SyntheticLocalBook",
		Status:          1,
		LastChapterRead: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed a mixed work (remote + local) and a pure remote work for the regular user.
	mixedWork, _, err := fix.env.db.SaveWork(ctx, fix.regularUser.ID, 0, 0, rmMixed, []model.MangaID{rmMixed, lm})
	if err != nil {
		t.Fatal(err)
	}
	remoteWork, _, err := fix.env.db.SaveWork(ctx, fix.regularUser.ID, 0, 0, rmWork1, []model.MangaID{rmWork1, rmWork2})
	if err != nil {
		t.Fatal(err)
	}

	// Seed a pre-existing track on rmMixed so single-manga patch/refresh/unbind on a mixed work member can be tested.
	userMixedRemoteTrack, err := fix.env.db.SaveTrack(ctx, model.Track{
		UserID:          fix.regularUser.ID,
		MangaID:         rmMixed,
		Tracker:         model.TrackerAniList,
		RemoteID:        1002,
		Title:           "SyntheticMixedTrack",
		Status:          1,
		LastChapterRead: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed admin mixed work and local track to verify admin retains full access.
	adminMixedWork, _, err := fix.env.db.SaveWork(ctx, fix.adminUser.ID, 0, 0, rmMixed, []model.MangaID{rmMixed, lm})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("single_manga_tracks_non_admin_isolation", func(t *testing.T) {
		const unknownID int64 = 999999
		before := al.OpsSeen()

		// GET /api/v1/tracks (no params) must exclude both local manga tracks and remote members of mixed works.
		var list api.Tracks
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/tracks", fix.userToken, nil, &list)
		if len(list.Tracks) != 1 || list.Tracks[0].MangaID != int64(rmStandalone) {
			t.Fatalf("GET /api/v1/tracks = %+v, want only standalone remote manga %d", list.Tracks, rmStandalone)
		}

		// GET /api/v1/tracks?manga=<local|mixedRemote|unknown> must uniformly return 200 empty list
		// so local IDs cannot be distinguished from nonexistent IDs, and mixed-work read/write visibility matches.
		for _, path := range []string{
			fmt.Sprintf("/api/v1/tracks?manga=%d", lm),
			fmt.Sprintf("/api/v1/tracks?manga=%d", rmMixed),
			fmt.Sprintf("/api/v1/tracks?manga=%d", unknownID),
		} {
			var filtered api.Tracks
			fix.env.want(http.StatusOK, http.MethodGet, path, fix.userToken, nil, &filtered)
			if len(filtered.Tracks) != 0 {
				t.Fatalf("GET %s = %+v, want empty list", path, filtered.Tracks)
			}
		}

		// Mixed batch query silently omits hidden local and mixed-work entries while returning standalone remote tracks.
		var mixedBatch api.Tracks
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/tracks?manga=%d&manga=%d&manga=%d", rmStandalone, lm, rmMixed), fix.userToken, nil, &mixedBatch)
		if len(mixedBatch.Tracks) != 1 || mixedBatch.Tracks[0].MangaID != int64(rmStandalone) {
			t.Fatalf("GET mixed batch tracks = %+v, want only standalone remote manga %d", mixedBatch.Tracks, rmStandalone)
		}

		// PATCH / refresh / DELETE on local manga's track must return 404.
		fix.env.want(http.StatusNotFound, http.MethodPatch, fmt.Sprintf("/api/v1/tracks/%d", userLocalTrack.ID), fix.userToken, api.TrackPatch{
			LastChapterRead: ptr(5.0),
		}, nil)
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/tracks/%d/refresh", userLocalTrack.ID), fix.userToken, nil, nil)
		fix.env.want(http.StatusNotFound, http.MethodDelete, fmt.Sprintf("/api/v1/tracks/%d", userLocalTrack.ID), fix.userToken, nil, nil)

		// Verify the local track was not modified or deleted.
		afterLocal, err := fix.env.db.Track(ctx, fix.regularUser.ID, userLocalTrack.ID)
		if err != nil {
			t.Fatalf("local track should remain untouched, got err: %v", err)
		}
		if afterLocal.LastChapterRead != 1 {
			t.Fatalf("local track LastChapterRead = %v, want 1", afterLocal.LastChapterRead)
		}

		// Single-manga bind/patch/refresh/unbind on remote member of a mixed work must return 404
		// to prevent SaveMangaTrack/DeleteMangaTrack from writing local member or leaking local ID via SSE.
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/manga/%d/tracks", rmMixed), fix.userToken, api.TrackBind{
			TrackerID: int64(model.TrackerAniList), RemoteID: 1002,
		}, nil)
		fix.env.want(http.StatusNotFound, http.MethodPatch, fmt.Sprintf("/api/v1/tracks/%d", userMixedRemoteTrack.ID), fix.userToken, api.TrackPatch{
			LastChapterRead: ptr(6.0),
		}, nil)
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/tracks/%d/refresh", userMixedRemoteTrack.ID), fix.userToken, nil, nil)
		fix.env.want(http.StatusNotFound, http.MethodDelete, fmt.Sprintf("/api/v1/tracks/%d", userMixedRemoteTrack.ID), fix.userToken, nil, nil)
		if got := al.OpsSeen(); !slices.Equal(got, before) {
			t.Fatalf("hidden manga contacted tracker: before %v, after %v", before, got)
		}

		// Standalone remote manga track operations continue to work for non-admin.
		var patched api.Track
		fix.env.want(http.StatusOK, http.MethodPatch, fmt.Sprintf("/api/v1/tracks/%d", userRemoteTrack.ID), fix.userToken, api.TrackPatch{
			LastChapterRead: ptr(4.0),
		}, &patched)
		if patched.LastChapterRead != 4 {
			t.Fatalf("standalone remote patch LastChapterRead = %v, want 4", patched.LastChapterRead)
		}
	})

	t.Run("work_tracks_non_admin_isolation", func(t *testing.T) {
		before := al.OpsSeen()
		// All 6 work tracking endpoints on a mixed work must return 404 for non-admin.
		fix.env.want(http.StatusNotFound, http.MethodGet, fmt.Sprintf("/api/v1/works/%d/tracks", mixedWork.ID), fix.userToken, nil, nil)
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/tracks", mixedWork.ID), fix.userToken, api.WorkTrackBind{
			TrackerID: int64(model.TrackerAniList), RemoteID: 1002,
		}, nil)
		fix.env.want(http.StatusNotFound, http.MethodPatch, fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d", mixedWork.ID, model.TrackerAniList, 1002), fix.userToken, api.TrackPatch{
			LastChapterRead: ptr(7.0),
		}, nil)
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d/refresh", mixedWork.ID, model.TrackerAniList, 1002), fix.userToken, nil, nil)
		fix.env.want(http.StatusNotFound, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d/progress", mixedWork.ID, model.TrackerAniList, 1002), fix.userToken, api.TrackProgress{
			LastChapterRead: 8,
		}, nil)
		fix.env.want(http.StatusNotFound, http.MethodDelete, fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d", mixedWork.ID, model.TrackerAniList, 1002), fix.userToken, nil, nil)
		if got := al.OpsSeen(); !slices.Equal(got, before) {
			t.Fatalf("hidden work contacted tracker: before %v, after %v", before, got)
		}

		// Pure remote work tracking continues to work for all 6 endpoints for non-admin.
		var bound api.WorkTrack
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/tracks", remoteWork.ID), fix.userToken, api.WorkTrackBind{
			TrackerID: int64(model.TrackerAniList), RemoteID: 1002,
		}, &bound)
		if !slices.Contains(bound.MangaIDs, int64(rmWork1)) || !slices.Contains(bound.MangaIDs, int64(rmWork2)) {
			t.Fatalf("pure remote work bind MangaIDs = %v", bound.MangaIDs)
		}
		var wt api.WorkTracks
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/works/%d/tracks", remoteWork.ID), fix.userToken, nil, &wt)
		if len(wt.Tracks) != 1 {
			t.Fatalf("pure remote work tracks len = %d, want 1", len(wt.Tracks))
		}
		fix.env.want(http.StatusOK, http.MethodPatch, fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d", remoteWork.ID, model.TrackerAniList, 1002), fix.userToken, api.TrackPatch{
			LastChapterRead: ptr(3.0),
		}, nil)
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d/refresh", remoteWork.ID, model.TrackerAniList, 1002), fix.userToken, nil, nil)
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d/progress", remoteWork.ID, model.TrackerAniList, 1002), fix.userToken, api.TrackProgress{
			LastChapterRead: 5,
		}, nil)
		fix.env.want(http.StatusNoContent, http.MethodDelete, fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d", remoteWork.ID, model.TrackerAniList, 1002), fix.userToken, nil, nil)
	})

	t.Run("admin_full_access", func(t *testing.T) {
		// Admin can bind, read, patch, refresh, advance, and unbind a mixed work containing local manga.
		var bound api.WorkTrack
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/tracks", adminMixedWork.ID), fix.adminToken, api.WorkTrackBind{
			TrackerID: int64(model.TrackerAniList), RemoteID: 1002,
		}, &bound)
		if !slices.Contains(bound.MangaIDs, int64(lm)) {
			t.Fatalf("admin mixed work bind MangaIDs = %v, want local manga %d", bound.MangaIDs, lm)
		}

		// Admin GET /api/v1/tracks?manga={localID} returns the local track.
		var list api.Tracks
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/tracks?manga=%d", lm), fix.adminToken, nil, &list)
		if len(list.Tracks) != 1 || list.Tracks[0].MangaID != int64(lm) {
			t.Fatalf("admin local tracks = %+v, want 1 local track", list.Tracks)
		}
		localTrackID := list.Tracks[0].ID

		fix.env.want(http.StatusOK, http.MethodPatch, fmt.Sprintf("/api/v1/tracks/%d", localTrackID), fix.adminToken, api.TrackPatch{
			LastChapterRead: ptr(2.0),
		}, nil)
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/tracks/%d/refresh", localTrackID), fix.adminToken, nil, nil)
		fix.env.want(http.StatusNoContent, http.MethodDelete, fmt.Sprintf("/api/v1/works/%d/tracks/%d/%d", adminMixedWork.ID, model.TrackerAniList, 1002), fix.adminToken, nil, nil)
	})
}

func TestLocalBackupExportIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fix := newLocalBatchFixture(t, false, 3, 2)

	// Add a Mihon-mapped remote manga so remote data exports cleanly without skipping,
	// while the local source has no Mihon source alias.
	mappedSrc, err := fix.env.db.ResolveMihonSource(ctx, 777001, "MappedRemote")
	if err != nil {
		t.Fatal(err)
	}
	mappedRes, err := fix.env.db.AddBrowsedManga(ctx, mappedSrc, []model.MangaInfo{{URL: "/mapped/1", Title: "Synthetic Mapped Manga"}})
	if err != nil {
		t.Fatal(err)
	}
	rmMapped := mappedRes[0].ID
	rm2 := fix.remoteManga[1]
	rm3 := fix.remoteManga[2]
	lm := fix.localManga

	localOutRes, err := fix.env.db.AddBrowsedManga(ctx, fix.lc.SourceID(), []model.MangaInfo{
		{URL: "/local/outside", Title: "SyntheticLocalOutside"},
		{URL: "/local/only-a", Title: "SyntheticLocalOnlyA"},
		{URL: "/local/only-b", Title: "SyntheticLocalOnlyB"},
		{URL: "/local/standalone", Title: "SyntheticLocalStandalone"},
	})
	if err != nil {
		t.Fatal(err)
	}
	lmOutside := localOutRes[0].ID
	lmOnlyA := localOutRes[1].ID
	lmOnlyB := localOutRes[2].ID
	localKey := fmt.Sprintf("sukimi.nsfw.m.%d", localOutRes[3].ID)
	remoteKey := fmt.Sprintf("sukimi.nsfw.m.%d", fix.remoteManga[0])

	seedUserData := func(t *testing.T, uid model.UserID) (mixedWorkID, localOnlyWorkID model.WorkID) {
		t.Helper()
		// Put rmMapped and lm in library, leave lmOutside outside library.
		if err := fix.env.db.AddToLibrary(ctx, uid, rmMapped); err != nil {
			t.Fatal(err)
		}
		if err := fix.env.db.AddToLibrary(ctx, uid, lm); err != nil {
			t.Fatal(err)
		}
		// Seed a mixed work (remote + local), a pure remote work, and a local-only work,
		// all with work marks.
		mixedWork, _, err := fix.env.db.SaveWork(ctx, uid, 0, 0, rmMapped, []model.MangaID{rmMapped, lm, lmOutside})
		if err != nil {
			t.Fatal(err)
		}
		remoteWork, _, err := fix.env.db.SaveWork(ctx, uid, 0, 0, rm2, []model.MangaID{rm2, rm3})
		if err != nil {
			t.Fatal(err)
		}
		localOnlyWork, _, err := fix.env.db.SaveWork(ctx, uid, 0, 0, lmOnlyA, []model.MangaID{lmOnlyA, lmOnlyB})
		if err != nil {
			t.Fatal(err)
		}
		// Create a category allowing outside-library members; setting it on rmMapped expands across
		// mixedWork, placing rmMapped & lm in category_manga and lmOutside in category_external_manga.
		cat, err := fix.env.db.CreateCategory(ctx, uid, "Shelf")
		if err != nil {
			t.Fatal(err)
		}
		allowOutside := true
		rev := cat.Revision
		if _, err := fix.env.db.UpdateCategory(ctx, uid, cat.ID, store.CategoryPatch{AllowOutsideLibrary: &allowOutside, Revision: &rev}); err != nil {
			t.Fatal(err)
		}
		if err := fix.env.db.SetMangaCategories(ctx, uid, rmMapped, []model.CategoryID{cat.ID}); err != nil {
			t.Fatal(err)
		}
		// Seed historical track rows for both remote and local manga.
		if _, err := fix.env.db.SaveTrack(ctx, model.Track{
			UserID: uid, MangaID: rmMapped, Tracker: model.TrackerAniList, RemoteID: 2001, Title: "RemoteTrack", Status: 1,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := fix.env.db.SaveTrack(ctx, model.Track{
			UserID: uid, MangaID: lm, Tracker: model.TrackerAniList, RemoteID: 2002, Title: "LocalTrack", Status: 1,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := fix.env.db.SetWorkMarks(ctx, uid, []store.WorkMarkEdit{
			{MangaID: rmMapped, WorkID: mixedWork.ID, Feature: "nsfw", Value: "1"},
			{MangaID: rm2, WorkID: remoteWork.ID, Feature: "nsfw", Value: "1"},
			{MangaID: lmOnlyA, WorkID: localOnlyWork.ID, Feature: "nsfw", Value: "1"},
		}); err != nil {
			t.Fatal(err)
		}
		// Grouped legacy marks are already omitted even for admins.
		if err := fix.env.db.SetMeta(ctx, uid, map[model.MetaKey]string{
			{Scope: model.MetaGlobal, Key: localKey}:                                  "1",
			{Scope: model.MetaGlobal, Key: remoteKey}:                                 "0",
			{Scope: model.MetaGlobal, Key: fmt.Sprintf("sukimi.nsfw.m.%d", lm)}:       "1",
			{Scope: model.MetaGlobal, Key: fmt.Sprintf("sukimi.nsfw.m.%d", rmMapped)}: "1",
		}); err != nil {
			t.Fatal(err)
		}
		return mixedWork.ID, localOnlyWork.ID
	}

	_, userLocalOnlyWorkID := seedUserData(t, fix.regularUser.ID)
	seedUserData(t, fix.adminUser.ID)

	// Non-admin preview excludes local manga, local-only work, local-only work marks, and local outside-library entry,
	// while still counting visible mixed works consistently with filterExcludedGlobalMeta.
	var userPreview api.BackupExportPreview
	fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/backup/export/preview", fix.userToken, nil, &userPreview)
	if userPreview.Skipped != 0 || len(userPreview.SkippedTitles) != 0 {
		t.Fatalf("non-admin preview leaked local skipped manga: %+v", userPreview)
	}
	if userPreview.WorksOmitted != 2 {
		t.Fatalf("non-admin preview WorksOmitted = %d, want 2 (pure remote + mixed work; local-only excluded)", userPreview.WorksOmitted)
	}
	if userPreview.WorkMarksOmitted != 2 {
		t.Fatalf("non-admin preview WorkMarksOmitted = %d, want 2 (pure remote + mixed work; local-only excluded)", userPreview.WorkMarksOmitted)
	}
	if userPreview.OutsideLibraryOmitted != 0 {
		t.Fatalf("non-admin preview OutsideLibraryOmitted = %d, want 0", userPreview.OutsideLibraryOmitted)
	}

	// Non-admin export must succeed (not fail on local category_manga / track rows),
	// report X-Shiki-Skipped: 0, and omit local manga, local legacy global meta, and local-only work meta.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fix.env.url+"/api/v1/backup/export", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fix.userToken)
	resp, err := fix.env.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("non-admin export status = %d, body = %s", resp.StatusCode, string(body))
	}
	if got := resp.Header.Get("X-Shiki-Skipped"); got != "0" {
		t.Fatalf("non-admin export X-Shiki-Skipped = %q, want \"0\"", got)
	}
	exported, err := mihon.Decode(resp.Body, 1<<20)
	if err != nil {
		t.Fatalf("decode non-admin backup: %v", err)
	}
	if len(exported.Manga) != 1 || exported.Manga[0].Title != "Synthetic Mapped Manga" {
		t.Fatalf("non-admin exported manga = %+v, want only Synthetic Mapped Manga", exported.Manga)
	}
	tracks, _, err := mihon.SplitTracking(exported.Manga[0].Unknown, func(mihon.Tracking) bool { return true })
	if err != nil || len(tracks) != 1 || tracks[0].MediaID != 2001 {
		t.Fatalf("mixed work export tracks = %+v, %v, want only remote track 2001", tracks, err)
	}
	if _, found := exported.Meta[localKey]; found || exported.Meta[remoteKey] != "0" {
		t.Fatalf("non-admin standalone marks = %+v, want only remote mark", exported.Meta)
	}
	if _, leaked := exported.Meta[fmt.Sprintf("sukimi.nsfw.m.%d", lm)]; leaked {
		t.Fatalf("non-admin export leaked local legacy global meta: %+v", exported.Meta)
	}
	if _, leaked := exported.Meta[fmt.Sprintf("sukimi.work.%d", userLocalOnlyWorkID)]; leaked {
		t.Fatalf("non-admin export leaked local-only work meta: %+v", exported.Meta)
	}

	// Admin preview and export retain full visibility of local manga, mixed work, and local-only work.
	var adminPreview api.BackupExportPreview
	fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/backup/export/preview", fix.adminToken, nil, &adminPreview)
	if adminPreview.Skipped != 1 || !slices.Contains(adminPreview.SkippedTitles, "SyntheticLocalBook") {
		t.Fatalf("admin preview = %+v, want Skipped=1 with SyntheticLocalBook", adminPreview)
	}
	if adminPreview.WorksOmitted != 3 || adminPreview.WorkMarksOmitted != 3 || adminPreview.OutsideLibraryOmitted != 1 {
		t.Fatalf("admin preview counts = %+v, want WorksOmitted=3, WorkMarksOmitted=3, OutsideLibraryOmitted=1", adminPreview)
	}

	adminReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fix.env.url+"/api/v1/backup/export", nil)
	if err != nil {
		t.Fatal(err)
	}
	adminReq.Header.Set("Authorization", "Bearer "+fix.adminToken)
	adminResp, err := fix.env.hc.Do(adminReq)
	if err != nil {
		t.Fatal(err)
	}
	defer adminResp.Body.Close()
	if adminResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(adminResp.Body)
		t.Fatalf("admin export status = %d, body = %s", adminResp.StatusCode, string(body))
	}
	if got := adminResp.Header.Get("X-Shiki-Skipped"); got != "1" {
		t.Fatalf("admin export X-Shiki-Skipped = %q, want \"1\"", got)
	}
	adminExport, err := mihon.Decode(adminResp.Body, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if adminExport.Meta[localKey] != "1" || adminExport.Meta[remoteKey] != "0" {
		t.Fatalf("admin standalone marks = %+v, want both marks", adminExport.Meta)
	}
}

func BenchmarkCheckLocalState(b *testing.B) {
	ctx := b.Context()
	// Seed 2,000 remote manga with 1 chapter each so both chapter and manga
	// benchmarks can run up to 2,000 items.
	fix := newLocalBatchFixture(b, false, 2000, 1)
	req := reqWithUser(ctx, fix.regularUser)

	for _, n := range []int{5, 200, 2000} {
		chIDs := fix.remoteChaps[:n]
		mgIDs := fix.remoteManga[:n]

		b.Run(fmt.Sprintf("chapters_per_item_%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				for _, cid := range chIDs {
					if err := fix.env.s.checkLocalState(req, 0, cid); err != nil {
						b.Fatal(err)
					}
				}
			}
		})

		b.Run(fmt.Sprintf("chapters_batch_%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if err := fix.env.s.checkLocalChapters(req, chIDs); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run(fmt.Sprintf("manga_per_item_%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				for _, mid := range mgIDs {
					if err := fix.env.s.checkLocalState(req, mid, 0); err != nil {
						b.Fatal(err)
					}
				}
			}
		})

		b.Run(fmt.Sprintf("manga_batch_%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if err := fix.env.s.checkLocalManga(req, mgIDs); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
