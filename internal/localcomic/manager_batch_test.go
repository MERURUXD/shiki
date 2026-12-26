package localcomic

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

type countingStore struct {
	*store.DB
	mangaCalls      atomic.Int64
	mangaByIDsCalls atomic.Int64
	chaptersCalls   atomic.Int64
	snapshotCalls   atomic.Int64
	failSnapshot    atomic.Bool
}

func (c *countingStore) Manga(ctx context.Context, id model.MangaID) (model.Manga, error) {
	c.mangaCalls.Add(1)
	return c.DB.Manga(ctx, id)
}

func (c *countingStore) MangaByIDs(ctx context.Context, ids []model.MangaID) (map[model.MangaID]model.Manga, error) {
	c.mangaByIDsCalls.Add(1)
	return c.DB.MangaByIDs(ctx, ids)
}

func (c *countingStore) Chapters(ctx context.Context, manga model.MangaID) ([]model.Chapter, error) {
	c.chaptersCalls.Add(1)
	return c.DB.Chapters(ctx, manga)
}

func (c *countingStore) SourceActiveCatalog(ctx context.Context, source model.SourceID) (store.LocalCatalogSnapshot, error) {
	c.snapshotCalls.Add(1)
	if c.failSnapshot.Load() {
		return store.LocalCatalogSnapshot{}, errors.New("injected snapshot error")
	}
	return c.DB.SourceActiveCatalog(ctx, source)
}

func (c *countingStore) reset() {
	c.mangaCalls.Store(0)
	c.mangaByIDsCalls.Store(0)
	c.chaptersCalls.Store(0)
	c.snapshotCalls.Store(0)
}

func TestLocalComicConstantQueriesRegression(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("empty_library_zero_extra_queries", func(t *testing.T) {
		t.Parallel()
		db, dir := managerDB(t)
		rootDir := t.TempDir()
		m := mustOpen(t, db, dir, true)
		spy := &countingStore{DB: db}
		m.db = spy

		root, err := m.Add(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		spy.reset()
		if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != 0 || res.Failed != 0 || res.Changed {
			t.Fatalf("empty rescan: res=%+v err=%v", res, err)
		}
		if spy.snapshotCalls.Load() != 0 || spy.mangaCalls.Load() != 0 || spy.chaptersCalls.Load() != 0 {
			t.Fatalf("empty rescan issued unexpected queries: snapshot=%d manga=%d chapters=%d",
				spy.snapshotCalls.Load(), spy.mangaCalls.Load(), spy.chaptersCalls.Load())
		}

		spy.reset()
		got, more, err := m.Browse(ctx, "", 1)
		if err != nil || len(got) != 0 || more {
			t.Fatalf("empty browse: len=%d more=%v err=%v", len(got), more, err)
		}
		if spy.mangaByIDsCalls.Load() != 0 || spy.mangaCalls.Load() != 0 {
			t.Fatalf("empty browse issued unexpected queries: byIDs=%d manga=%d",
				spy.mangaByIDsCalls.Load(), spy.mangaCalls.Load())
		}
	})

	t.Run("first_scan_skips_snapshot_then_unchanged_is_constant", func(t *testing.T) {
		t.Parallel()
		db, dir := managerDB(t)
		rootDir := t.TempDir()
		img := syntheticPNG(t, 8, 8)
		cbz := syntheticCBZ(t, 2, "png", img)
		const totalBooks = 65
		for i := range totalBooks {
			putFixture(t, rootDir, fmt.Sprintf("Comic %d.cbz", i+1), cbz)
		}
		m := mustOpen(t, db, dir, true)
		spy := &countingStore{DB: db}
		m.db = spy

		root, err := m.Add(rootDir)
		if err != nil {
			t.Fatal(err)
		}

		// Initial scan: old.Books is empty so SourceActiveCatalog must not be called.
		spy.reset()
		if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != totalBooks || res.Failed != 0 || !res.Changed {
			t.Fatalf("initial rescan: res=%+v err=%v", res, err)
		}
		if spy.snapshotCalls.Load() != 0 {
			t.Fatalf("initial scan called SourceActiveCatalog %d times, want 0", spy.snapshotCalls.Load())
		}

		// Unchanged rescan: exactly 1 SourceActiveCatalog call, 0 per-book Manga/Chapters calls.
		spy.reset()
		if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != totalBooks || res.Failed != 0 || res.Changed {
			t.Fatalf("unchanged rescan: res=%+v err=%v", res, err)
		}
		if spy.snapshotCalls.Load() != 1 || spy.mangaCalls.Load() != 0 || spy.chaptersCalls.Load() != 0 {
			t.Fatalf("unchanged Rescan(%d books): snapshot=%d manga=%d chapters=%d, want 1/0/0",
				totalBooks, spy.snapshotCalls.Load(), spy.mangaCalls.Load(), spy.chaptersCalls.Load())
		}

		// Page 1 (50 books) and Page 2 (15 books): 1 MangaByIDs call per page, 0 per-book Manga calls.
		for _, tc := range []struct {
			page     int
			wantLen  int
			wantMore bool
		}{
			{1, 50, true},
			{2, 15, false},
		} {
			spy.reset()
			books, more, err := m.Browse(ctx, "", tc.page)
			if err != nil || len(books) != tc.wantLen || more != tc.wantMore {
				t.Fatalf("Browse(page=%d): len=%d more=%v err=%v", tc.page, len(books), more, err)
			}
			if spy.mangaByIDsCalls.Load() != 1 || spy.mangaCalls.Load() != 0 {
				t.Fatalf("Browse(page=%d): byIDs=%d manga=%d, want 1/0",
					tc.page, spy.mangaByIDsCalls.Load(), spy.mangaCalls.Load())
			}
		}

		// Page 3 (past end): 0 MangaByIDs calls.
		spy.reset()
		books, more, err := m.Browse(ctx, "", 3)
		if err != nil || len(books) != 0 || more {
			t.Fatalf("Browse(page=3): len=%d more=%v err=%v", len(books), more, err)
		}
		if spy.mangaByIDsCalls.Load() != 0 || spy.mangaCalls.Load() != 0 {
			t.Fatalf("Browse(page=3): byIDs=%d manga=%d, want 0/0",
				spy.mangaByIDsCalls.Load(), spy.mangaCalls.Load())
		}
	})
}

func TestLocalComicBatchEquivalenceAndEdgeCases(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("natural_sort_multi_page_and_multi_chapter_dirs", func(t *testing.T) {
		t.Parallel()
		db, dir := managerDB(t)
		rootDir := t.TempDir()
		img := syntheticPNG(t, 8, 8)
		cbz := syntheticCBZ(t, 2, "png", img)

		// 60 CBZs + 5 multi-chapter directories = 65 books with natural sort titles.
		for i := 1; i <= 60; i++ {
			putFixture(t, rootDir, fmt.Sprintf("Book %d.cbz", i), cbz)
		}
		for i := 61; i <= 65; i++ {
			for ch := 1; ch <= 4; ch++ {
				putFixture(t, rootDir, fmt.Sprintf("Book %d/Ch %d/01.png", i, ch), img)
			}
		}

		m := mustOpen(t, db, dir, true)
		root, err := m.Add(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != 65 || res.Failed != 0 {
			t.Fatalf("initial rescan: res=%+v err=%v", res, err)
		}
		if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != 65 || res.Failed != 0 || res.Changed {
			t.Fatalf("unchanged rescan: res=%+v err=%v", res, err)
		}

		p1, more1, err := m.Browse(ctx, "", 1)
		if err != nil || len(p1) != 50 || !more1 {
			t.Fatalf("page 1: len=%d more=%v err=%v", len(p1), more1, err)
		}
		p2, more2, err := m.Browse(ctx, "", 2)
		if err != nil || len(p2) != 15 || more2 {
			t.Fatalf("page 2: len=%d more=%v err=%v", len(p2), more2, err)
		}
		all := append(p1, p2...)
		gotTitles := make([]string, len(all))
		wantTitles := make([]string, 65)
		for i, b := range all {
			gotTitles[i] = b.Title
			wantTitles[i] = fmt.Sprintf("Book %d", i+1)
		}
		if !reflect.DeepEqual(gotTitles, wantTitles) {
			t.Fatalf("natural sort order mismatch:\ngot:  %v\nwant: %v", gotTitles[:15], wantTitles[:15])
		}
	})

	t.Run("missing_chapter_heals_and_snapshot_error_falls_back", func(t *testing.T) {
		t.Parallel()
		db, dir := managerDB(t)
		rootDir := t.TempDir()
		img := syntheticPNG(t, 8, 8)
		for i := 1; i <= 5; i++ {
			putFixture(t, rootDir, fmt.Sprintf("Series %d/Ch 1/01.png", i), img)
			putFixture(t, rootDir, fmt.Sprintf("Series %d/Ch 2/01.png", i), img)
		}
		m := mustOpen(t, db, dir, true)
		spy := &countingStore{DB: db}
		m.db = spy

		root, err := m.Add(rootDir)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != 5 || res.Failed != 0 {
			t.Fatalf("initial rescan: res=%+v err=%v", res, err)
		}

		// Mark one book missing in SQLite; Rescan must heal only that book while fast-pathing the other 4.
		books, _, err := m.Browse(ctx, "Series 3", 1)
		if err != nil || len(books) != 1 {
			t.Fatalf("browse Series 3: %+v %v", books, err)
		}
		if err := db.MarkLocalBooksMissing(ctx, map[string]model.MangaID{books[0].URL: books[0].ID}); err != nil {
			t.Fatal(err)
		}
		spy.reset()
		if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != 5 || res.Failed != 0 || !res.Changed {
			t.Fatalf("healing rescan: res=%+v err=%v", res, err)
		}
		if spy.snapshotCalls.Load() != 1 {
			t.Fatalf("healing rescan snapshot calls = %d, want 1", spy.snapshotCalls.Load())
		}
		chs, err := db.Chapters(ctx, books[0].ID)
		if err != nil || len(chs) != 2 || !chs[0].MissingSince.IsZero() || !chs[1].MissingSince.IsZero() {
			t.Fatalf("want healed chapters, got %+v err=%v", chs, err)
		}

		// Inject snapshot error: Rescan must fall back to syncBook and still succeed.
		spy.reset()
		spy.failSnapshot.Store(true)
		if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != 5 || res.Failed != 0 {
			t.Fatalf("fallback rescan: res=%+v err=%v", res, err)
		}
		if spy.snapshotCalls.Load() != 1 {
			t.Fatalf("fallback rescan snapshot calls = %d, want 1", spy.snapshotCalls.Load())
		}
	})

	t.Run("browse_missing_and_mismatched_errors", func(t *testing.T) {
		t.Parallel()
		for _, count := range []int{1, 5} {
			t.Run(fmt.Sprintf("books_%d", count), func(t *testing.T) {
				t.Parallel()
				db, dir := managerDB(t)
				dbPath := filepath.Join(dir, "fiction.db")
				rootDir := t.TempDir()
				img := syntheticPNG(t, 8, 8)
				cbz := syntheticCBZ(t, 1, "png", img)
				for i := 1; i <= count; i++ {
					putFixture(t, rootDir, fmt.Sprintf("Item %d.cbz", i), cbz)
				}
				m := mustOpen(t, db, dir, true)
				root, err := m.Add(rootDir)
				if err != nil {
					t.Fatal(err)
				}
				if res, err := m.Rescan(ctx, root.ID, nil); err != nil || res.Books != count {
					t.Fatalf("initial rescan: res=%+v err=%v", res, err)
				}
				books, _, err := m.Browse(ctx, "", 1)
				if err != nil || len(books) != count {
					t.Fatalf("initial browse: len=%d err=%v", len(books), err)
				}
				target := books[len(books)-1]

				raw, err := sql.Open("sqlite", dbPath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = raw.Close() })

				// URL mismatch -> errInvalid.
				if _, err := raw.ExecContext(ctx, `UPDATE manga SET url = 'local:tampered' WHERE id = ?`, target.ID); err != nil {
					t.Fatal(err)
				}
				if _, _, err := m.Browse(ctx, "", 1); !errors.Is(err, errInvalid) {
					t.Fatalf("Browse with mismatched URL = %v, want errInvalid", err)
				}

				// Restore URL, mismatch source_id -> errInvalid.
				otherSrc, err := db.UpsertSource(ctx, model.Source{Key: "other-src", Kind: model.SourceForeign, Name: "Other"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := raw.ExecContext(ctx, `UPDATE manga SET url = ?, source_id = ? WHERE id = ?`, target.URL, otherSrc, target.ID); err != nil {
					t.Fatal(err)
				}
				if _, _, err := m.Browse(ctx, "", 1); !errors.Is(err, errInvalid) {
					t.Fatalf("Browse with mismatched source_id = %v, want errInvalid", err)
				}

				// Delete manga row -> model.ErrNotFound.
				if _, err := raw.ExecContext(ctx, `DELETE FROM chapter WHERE manga_id = ?`, target.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := raw.ExecContext(ctx, `DELETE FROM manga WHERE id = ?`, target.ID); err != nil {
					t.Fatal(err)
				}
				if _, _, err := m.Browse(ctx, "", 1); !errors.Is(err, model.ErrNotFound) {
					t.Fatalf("Browse with deleted manga = %v, want model.ErrNotFound", err)
				}
			})
		}
	})
}

func benchWriteFile(b *testing.B, root, rel string, data []byte) {
	b.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		b.Fatal(err)
	}
}

func setupBenchLibrary(b *testing.B, books, chaptersPerBook int) (*Manager, string) {
	b.Helper()
	ctx := context.Background()
	dir := b.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })

	m, err := Open(db, dir, true, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { m.Close() })

	rootDir := b.TempDir()
	img := syntheticPNG(b, 8, 8)
	if chaptersPerBook <= 1 {
		cbz := syntheticCBZ(b, 2, "png", img)
		for i := range books {
			benchWriteFile(b, rootDir, fmt.Sprintf("Book_%04d.cbz", i+1), cbz)
		}
	} else {
		for i := range books {
			for c := range chaptersPerBook {
				benchWriteFile(b, rootDir, fmt.Sprintf("Series_%04d/Ch_%03d/01.png", i+1, c+1), img)
			}
		}
	}

	root, err := m.Add(rootDir)
	if err != nil {
		b.Fatal(err)
	}
	res, err := m.Rescan(ctx, root.ID, nil)
	if err != nil || res.Books != books || res.Failed != 0 {
		b.Fatalf("initial rescan: res=%+v err=%v", res, err)
	}
	return m, root.ID
}

func BenchmarkLocalComicRescanUnchanged(b *testing.B) {
	cases := []struct {
		name            string
		books           int
		chaptersPerBook int
	}{
		{"empty_0", 0, 1},
		{"cbz_1", 1, 1},
		{"cbz_5", 5, 1},
		{"cbz_100", 100, 1},
		{"cbz_500", 500, 1},
		{"dir10ch_5", 5, 10},
		{"dir10ch_100", 100, 10},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			m, rootID := setupBenchLibrary(b, tc.books, tc.chaptersPerBook)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				res, err := m.Rescan(ctx, rootID, nil)
				if err != nil || res.Books != tc.books || res.Failed != 0 || res.Changed {
					b.Fatalf("rescan: res=%+v err=%v", res, err)
				}
			}
		})
	}
}

func BenchmarkLocalComicBrowse(b *testing.B) {
	cases := []struct {
		name  string
		books int
	}{
		{"empty_0", 0},
		{"single_1", 1},
		{"small_5", 5},
		{"page_50", 50},
		{"multi_200", 200},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			m, _ := setupBenchLibrary(b, tc.books, 1)
			wantLen := min(tc.books, 50)
			wantMore := tc.books > 50
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, more, err := m.Browse(ctx, "", 1)
				if err != nil || len(got) != wantLen || more != wantMore {
					b.Fatalf("browse: len=%d more=%v err=%v", len(got), more, err)
				}
			}
		})
	}
}
