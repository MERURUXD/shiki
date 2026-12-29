package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestRemapSourceMergesActiveChapterAndMangaMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)

	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"}, []PluginSource{{Key: "site", Name: "Fiction Site"}}); err != nil {
		t.Fatal(err)
	}
	sources, err := f.db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var targetSource model.SourceID
	for _, s := range sources {
		if s.Key == "site" {
			targetSource = s.ID
			break
		}
	}
	if targetSource == 0 {
		t.Fatal("target plugin source not found")
	}

	// Target manga is uninitialized with an older fetched_at and a missing chapter.
	toMangas, err := f.db.AddBrowsedManga(ctx, targetSource, []model.MangaInfo{{URL: "/comic/a", Title: "Target Title"}})
	if err != nil {
		t.Fatal(err)
	}
	toMangaID := toMangas[0].ID
	toSync, err := f.db.SyncChapters(ctx, toMangaID, []model.ChapterInfo{{URL: "/comic/a/1", Name: "Chapter 1", Number: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, `UPDATE manga SET initialized = 0, fetched_at = 1000 WHERE id = ?`, toMangaID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, `UPDATE chapter SET missing_since = 1500 WHERE id = ?`, toSync.IDs[0]); err != nil {
		t.Fatal(err)
	}

	// Source manga under a foreign Mihon source is initialized with a newer fetched_at and an active chapter.
	foreignSource, err := f.db.ResolveMihonSource(ctx, 42, "Foreign Site")
	if err != nil {
		t.Fatal(err)
	}
	fromMangas, err := f.db.AddBrowsedManga(ctx, foreignSource, []model.MangaInfo{{URL: "/comic/a", Title: "Foreign Title"}})
	if err != nil {
		t.Fatal(err)
	}
	fromMangaID := fromMangas[0].ID
	if _, err := f.db.SyncChapters(ctx, fromMangaID, []model.ChapterInfo{{URL: "/comic/a/1", Name: "Chapter 1", Number: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, `UPDATE manga SET initialized = 1, fetched_at = 2000 WHERE id = ?`, fromMangaID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, fromMangaID); err != nil {
		t.Fatal(err)
	}

	// Claiming Mihon ID 42 remaps foreignSource into targetSource and merges the colliding manga.
	res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{{Key: "site", Name: "Fiction Site", MihonIDs: []int64{42}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.MergedManga != 1 {
		t.Fatalf("MergedManga = %d, want 1", res.MergedManga)
	}

	gotManga := mustManga(t, f.db, toMangaID)
	if !gotManga.Initialized {
		t.Errorf("merged manga Initialized = false, want true")
	}
	if got := gotManga.FetchedAt.UnixMilli(); got != 2000 {
		t.Errorf("merged manga FetchedAt = %d, want 2000", got)
	}

	gotCh, err := f.db.Chapter(ctx, toSync.IDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !gotCh.MissingSince.IsZero() {
		t.Errorf("merged chapter MissingSince = %v, want zero (active)", gotCh.MissingSince)
	}

	lib, err := f.db.LibraryItems(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	var found *LibraryItem
	for i := range lib {
		if lib[i].Manga.ID == toMangaID {
			found = &lib[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("target manga %d missing from alice library: %+v", toMangaID, lib)
	}
	if found.ChapterCount != 1 || found.UnreadCount != 1 {
		t.Errorf("library counts: ChapterCount=%d UnreadCount=%d, want 1/1", found.ChapterCount, found.UnreadCount)
	}
}

func TestMergeMangaFetchedAtAndInitialized(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name        string
		fromInit    int
		toInit      int
		fromFetched sql.NullInt64
		toFetched   sql.NullInt64
		wantInit    bool
		wantFetched sql.NullInt64
	}{
		{
			name:        "from initialized and fetched, to uninitialized and null fetched",
			fromInit:    1,
			toInit:      0,
			fromFetched: sql.NullInt64{Int64: 2000, Valid: true},
			toFetched:   sql.NullInt64{},
			wantInit:    true,
			wantFetched: sql.NullInt64{Int64: 2000, Valid: true},
		},
		{
			name:        "from uninitialized and null fetched, to initialized and fetched",
			fromInit:    0,
			toInit:      1,
			fromFetched: sql.NullInt64{},
			toFetched:   sql.NullInt64{Int64: 1500, Valid: true},
			wantInit:    true,
			wantFetched: sql.NullInt64{Int64: 1500, Valid: true},
		},
		{
			name:        "both uninitialized and null fetched",
			fromInit:    0,
			toInit:      0,
			fromFetched: sql.NullInt64{},
			toFetched:   sql.NullInt64{},
			wantInit:    false,
			wantFetched: sql.NullInt64{},
		},
		{
			name:        "from newer fetched_at wins",
			fromInit:    1,
			toInit:      1,
			fromFetched: sql.NullInt64{Int64: 3000, Valid: true},
			toFetched:   sql.NullInt64{Int64: 1000, Valid: true},
			wantInit:    true,
			wantFetched: sql.NullInt64{Int64: 3000, Valid: true},
		},
		{
			name:        "to newer fetched_at kept",
			fromInit:    0,
			toInit:      1,
			fromFetched: sql.NullInt64{Int64: 1000, Valid: true},
			toFetched:   sql.NullInt64{Int64: 3000, Valid: true},
			wantInit:    true,
			wantFetched: sql.NullInt64{Int64: 3000, Valid: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			srcFrom, err := f.db.ResolveMihonSource(ctx, 1001, "From Source")
			if err != nil {
				t.Fatal(err)
			}
			srcTo, err := f.db.ResolveMihonSource(ctx, 1002, "To Source")
			if err != nil {
				t.Fatal(err)
			}
			fromMS, err := f.db.AddBrowsedManga(ctx, srcFrom, []model.MangaInfo{{URL: "/comic/x", Title: "From"}})
			if err != nil {
				t.Fatal(err)
			}
			toMS, err := f.db.AddBrowsedManga(ctx, srcTo, []model.MangaInfo{{URL: "/comic/x", Title: "To"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.w.ExecContext(ctx, `UPDATE manga SET initialized = ?, fetched_at = ? WHERE id = ?`, tc.fromInit, tc.fromFetched, fromMS[0].ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.w.ExecContext(ctx, `UPDATE manga SET initialized = ?, fetched_at = ? WHERE id = ?`, tc.toInit, tc.toFetched, toMS[0].ID); err != nil {
				t.Fatal(err)
			}

			if err := f.db.tx(ctx, func(tx *sql.Tx) error {
				return mergeManga(ctx, tx, int64(fromMS[0].ID), int64(toMS[0].ID))
			}); err != nil {
				t.Fatal(err)
			}

			got := mustManga(t, f.db, toMS[0].ID)
			if got.Initialized != tc.wantInit {
				t.Errorf("Initialized = %t, want %t", got.Initialized, tc.wantInit)
			}
			if tc.wantFetched.Valid {
				if got.FetchedAt.IsZero() || got.FetchedAt.UnixMilli() != tc.wantFetched.Int64 {
					t.Errorf("FetchedAt = %v (%d), want %d", got.FetchedAt, got.FetchedAt.UnixMilli(), tc.wantFetched.Int64)
				}
			} else if !got.FetchedAt.IsZero() {
				t.Errorf("FetchedAt = %v, want zero (NULL)", got.FetchedAt)
			}
		})
	}
}

func TestInheritChapterMetadataMissingSince(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name        string
		fromMissing sql.NullInt64
		toMissing   sql.NullInt64
		fromFetched int64
		toFetched   int64
		fromPages   sql.NullInt64
		toPages     sql.NullInt64
		wantMissing sql.NullInt64
		wantFetched int64
		wantPages   int
	}{
		{
			name:        "active source clears missing destination",
			fromMissing: sql.NullInt64{},
			toMissing:   sql.NullInt64{Int64: 1500, Valid: true},
			fromFetched: 900,
			toFetched:   1000,
			fromPages:   sql.NullInt64{Int64: 24, Valid: true},
			toPages:     sql.NullInt64{Int64: 0, Valid: true},
			wantMissing: sql.NullInt64{},
			wantFetched: 900,
			wantPages:   24,
		},
		{
			name:        "missing source keeps active destination active",
			fromMissing: sql.NullInt64{Int64: 1500, Valid: true},
			toMissing:   sql.NullInt64{},
			fromFetched: 1200,
			toFetched:   1000,
			fromPages:   sql.NullInt64{Int64: 24, Valid: true},
			toPages:     sql.NullInt64{Int64: 18, Valid: true},
			wantMissing: sql.NullInt64{},
			wantFetched: 1000,
			wantPages:   18,
		},
		{
			name:        "both active remain active",
			fromMissing: sql.NullInt64{},
			toMissing:   sql.NullInt64{},
			fromFetched: 800,
			toFetched:   1000,
			fromPages:   sql.NullInt64{Int64: 12, Valid: true},
			toPages:     sql.NullInt64{},
			wantMissing: sql.NullInt64{},
			wantFetched: 800,
			wantPages:   12,
		},
		{
			name:        "both missing keeps earlier from missing_since",
			fromMissing: sql.NullInt64{Int64: 1200, Valid: true},
			toMissing:   sql.NullInt64{Int64: 1500, Valid: true},
			fromFetched: 800,
			toFetched:   1000,
			fromPages:   sql.NullInt64{Int64: 10, Valid: true},
			toPages:     sql.NullInt64{Int64: 10, Valid: true},
			wantMissing: sql.NullInt64{Int64: 1200, Valid: true},
			wantFetched: 800,
			wantPages:   10,
		},
		{
			name:        "both missing keeps earlier to missing_since",
			fromMissing: sql.NullInt64{Int64: 1800, Valid: true},
			toMissing:   sql.NullInt64{Int64: 1500, Valid: true},
			fromFetched: 1100,
			toFetched:   1000,
			fromPages:   sql.NullInt64{Int64: 10, Valid: true},
			toPages:     sql.NullInt64{Int64: 10, Valid: true},
			wantMissing: sql.NullInt64{Int64: 1500, Valid: true},
			wantFetched: 1000,
			wantPages:   10,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			fromID, toID := f.chapters[0], f.chapters[1]
			if _, err := f.db.w.ExecContext(ctx,
				`UPDATE chapter SET missing_since = ?, fetched_at = ?, page_count = ? WHERE id = ?`,
				tc.fromMissing, tc.fromFetched, tc.fromPages, fromID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.w.ExecContext(ctx,
				`UPDATE chapter SET missing_since = ?, fetched_at = ?, page_count = ? WHERE id = ?`,
				tc.toMissing, tc.toFetched, tc.toPages, toID); err != nil {
				t.Fatal(err)
			}

			if err := f.db.tx(ctx, func(tx *sql.Tx) error {
				return inheritChapterMetadata(ctx, tx, int64(fromID), int64(toID))
			}); err != nil {
				t.Fatal(err)
			}

			got, err := f.db.Chapter(ctx, toID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantMissing.Valid {
				wantTime := time.UnixMilli(tc.wantMissing.Int64).UTC()
				if !got.MissingSince.Equal(wantTime) {
					t.Errorf("MissingSince = %v (%d), want %v (%d)", got.MissingSince, got.MissingSince.UnixMilli(), wantTime, tc.wantMissing.Int64)
				}
			} else if !got.MissingSince.IsZero() {
				t.Errorf("MissingSince = %v, want zero (NULL)", got.MissingSince)
			}
			if got.FetchedAt.UnixMilli() != tc.wantFetched {
				t.Errorf("FetchedAt = %d, want %d", got.FetchedAt.UnixMilli(), tc.wantFetched)
			}
			if got.PageCount != tc.wantPages {
				t.Errorf("PageCount = %d, want %d", got.PageCount, tc.wantPages)
			}
		})
	}
}
