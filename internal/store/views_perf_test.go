package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

// seedSummaryScaleDB populates a realistic synthetic library of n manga with
// chaptersPerManga chapters each, including read/unread mix, downloads,
// missing chapters, zero-chapter manga, all-read manga, negative/tied
// source_order, and Mihon-style identical last_read_at timestamps.
func seedSummaryScaleDB(tb testing.TB, n, chaptersPerManga int) (*DB, model.UserID, []model.MangaID) {
	tb.Helper()
	ctx := context.Background()
	db := openTest(tb)
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		tb.Fatal(err)
	}
	other, err := db.CreateUser(ctx, "bob", model.RoleUser, "")
	if err != nil {
		tb.Fatal(err)
	}
	if n == 0 {
		return db, u.ID, nil
	}
	src, err := db.UpsertSource(ctx, model.Source{Key: "synth", Kind: model.SourcePlugin, Name: "Synth", Lang: "en"})
	if err != nil {
		tb.Fatal(err)
	}
	cat, err := db.CreateCategory(ctx, u.ID, "Reading")
	if err != nil {
		tb.Fatal(err)
	}

	nowMs := int64(1_700_000_000_000)
	var mangaIDs []model.MangaID
	err = db.tx(ctx, func(tx *sql.Tx) error {
		insManga, err := tx.PrepareContext(ctx, `INSERT INTO manga (source_id, url, title, created_at) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insManga.Close()
		insLib, err := tx.PrepareContext(ctx, `INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insLib.Close()
		insCat, err := tx.PrepareContext(ctx, `INSERT INTO category_manga (user_id, category_id, manga_id, added_at) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insCat.Close()
		insCh, err := tx.PrepareContext(ctx, `INSERT INTO chapter (manga_id, url, name, number, source_order, uploaded_at, fetched_at, missing_since, page_count) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insCh.Close()
		insState, err := tx.PrepareContext(ctx, `INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insState.Close()
		insDL, err := tx.PrepareContext(ctx, `INSERT INTO download (chapter_id, state, position, file, pages, size, queued_at, completed_at) VALUES (?, 'done', ?, ?, 20, 1024, ?, ?)`)
		if err != nil {
			return err
		}
		defer insDL.Close()

		dlPos := int64(1)
		const sharedMihonReadAt = int64(1_700_000_123_000)
		for i := range n {
			res, err := insManga.ExecContext(ctx, src, fmt.Sprintf("/synth/%d", i), fmt.Sprintf("Synth %d", i), nowMs+int64(i))
			if err != nil {
				return err
			}
			midInt, err := res.LastInsertId()
			if err != nil {
				return err
			}
			mid := model.MangaID(midInt)
			mangaIDs = append(mangaIDs, mid)
			if _, err := insLib.ExecContext(ctx, u.ID, mid, nowMs+int64(i)*1000); err != nil {
				return err
			}
			if i%3 == 0 {
				if _, err := insCat.ExecContext(ctx, u.ID, cat.ID, mid, nowMs+int64(i)*1000); err != nil {
					return err
				}
			}

			// Edge cases baked into the dataset:
			// i%25 == 0: zero chapters
			// i%25 == 1: all chapters read
			// i%25 == 2: Mihon import with identical last_read_at across many manga
			// i%25 == 3: includes missing_since IS NOT NULL chapters (including read & downloaded missing)
			// i%25 == 4: negative and tied source_order values
			if i%25 == 0 {
				continue
			}
			for j := range chaptersPerManga {
				var missing any
				if i%25 == 3 && j%10 == 0 {
					missing = nowMs + int64(j)
				}
				var uploaded any = nowMs + int64(j)*60_000
				if j%7 == 0 {
					uploaded = nil
				}
				sourceOrder := chaptersPerManga - 1 - j
				if i%25 == 4 && j < 5 {
					sourceOrder = -2
				}
				cres, err := insCh.ExecContext(ctx, mid, fmt.Sprintf("/synth/%d/%d", i, j),
					fmt.Sprintf("Ch %d", j+1), float64(j+1), sourceOrder, uploaded, nowMs+int64(j)*1000, missing, 20)
				if err != nil {
					return err
				}
				cid, err := cres.LastInsertId()
				if err != nil {
					return err
				}

				readCount := chaptersPerManga / 2
				if i%25 == 1 {
					readCount = chaptersPerManga
				}
				if j < readCount {
					readAt := nowMs + int64(i*chaptersPerManga+j)*10
					if i%25 == 2 {
						readAt = sharedMihonReadAt
					}
					if _, err := insState.ExecContext(ctx, u.ID, cid, 1, j%11 == 0, 19, readAt, nowMs); err != nil {
						return err
					}
				} else if j == readCount && i%5 == 0 {
					// In-progress unread chapter
					if _, err := insState.ExecContext(ctx, u.ID, cid, 0, 1, 7, nowMs+int64(i), nowMs); err != nil {
						return err
					}
				}
				// Add another user's state to ensure user isolation.
				if i < 5 && j < 5 {
					if _, err := insState.ExecContext(ctx, other.ID, cid, 1, 0, 10, nowMs+999, nowMs); err != nil {
						return err
					}
				}
				// ~10% downloaded
				if (i+j)%10 == 0 {
					if _, err := insDL.ExecContext(ctx, cid, dlPos, fmt.Sprintf("dl/%d.cbz", cid), nowMs, nowMs); err != nil {
						return err
					}
					dlPos++
				}
			}
		}
		return nil
	})
	if err != nil {
		tb.Fatal(err)
	}
	return db, u.ID, mangaIDs
}

var libraryItemsReferenceQuery = narrowSummaryQuery(``,
	`SELECT e.manga_id, e.added_at FROM library_entry e WHERE e.user_id = ?1`,
	`, t.added_at, m.source_id IN (SELECT id FROM source WHERE key=?2)`,
	` ORDER BY t.added_at DESC, t.manga_id`)

func queryReferenceLibraryItems(t *testing.T, db *DB, uid model.UserID) []LibraryItem {
	t.Helper()
	var out []LibraryItem
	err := db.readTx(context.Background(), func(tx *sql.Tx) error {
		var err error
		out, err = queryLibraryItems(context.Background(), tx,
			libraryItemsReferenceQuery, []any{uid, model.LocalSourceKey},
			`SELECT cm.manga_id, cm.category_id
				FROM category_manga cm JOIN category c ON c.id = cm.category_id
				WHERE cm.user_id = ?1 ORDER BY c.sort, c.id`, []any{uid})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func querySummariesWithSQL(t *testing.T, db *DB, q string, uid model.UserID, ids []model.MangaID) []MangaSummary {
	t.Helper()
	raw, err := json.Marshal(ids)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.r.QueryContext(context.Background(), q, uid, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := make([]MangaSummary, 0, len(ids))
	seen := map[model.MangaID]bool{}
	for rows.Next() {
		var sum MangaSummary
		var pos int
		if err := scanSummary(rows, &sum, &pos); err != nil {
			t.Fatal(err)
		}
		if !seen[sum.Manga.ID] {
			seen[sum.Manga.ID] = true
			out = append(out, sum)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPerfV2Equivalence verifies bit-for-bit equivalence between the split-CTE
// wide summaryQuery and the chapter-driven narrowSummaryQuery across n = 0,
// 100, and 500 manga (including equal last_read_at, missing chapters, zero
// chapters, all-read manga, negative source_order, and small vs large explicit
// ID batches).
func TestPerfV2Equivalence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, n := range []int{0, 100, 500} {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			if testing.Short() && n > 100 {
				t.Skip("skipping large fixture in short mode")
			}
			t.Parallel()
			db, uid, ids := seedSummaryScaleDB(t, n, 100)

			got, err := db.LibraryItems(ctx, uid)
			if err != nil {
				t.Fatal(err)
			}
			want := queryReferenceLibraryItems(t, db, uid)
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("LibraryItems(n=%d) mismatch: got %d items, want %d items", n, len(got), len(want))
			}

			if n < 64 {
				return
			}

			// Verify LibraryItemsByIDs and MangaSummaries across small (<= 32)
			// and large (> 32) batches, including duplicates and unknown IDs.
			for _, batchSize := range []int{1, 10, 32, 33, 64} {
				batch := append([]model.MangaID{}, ids[:batchSize]...)
				batch = append(batch, 999999, ids[0])

				gotLib, err := db.LibraryItemsByIDs(ctx, uid, batch)
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(batch)
				var wantLib []LibraryItem
				if err := db.readTx(ctx, func(tx *sql.Tx) error {
					var err error
					// Compare against the opposite query path to ensure wide == narrow.
					altQ := libraryItemsByIDsQuery
					if len(batch) > summaryNarrowThreshold {
						altQ = libraryItemsByIDsNarrowQuery
					}
					wantLib, err = queryLibraryItems(ctx, tx, altQ, []any{uid, model.LocalSourceKey, string(raw)},
						`SELECT cm.manga_id, cm.category_id
							FROM category_manga cm JOIN category c ON c.id = cm.category_id
							WHERE cm.user_id = ?1 AND cm.manga_id IN (SELECT value FROM json_each(?2))
							ORDER BY c.sort, c.id`, []any{uid, string(raw)})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(wantLib, gotLib) {
					t.Fatalf("LibraryItemsByIDs(n=%d, batch=%d) wide vs narrow mismatch", n, batchSize)
				}

				gotSum, err := db.MangaSummaries(ctx, uid, batch)
				if err != nil {
					t.Fatal(err)
				}
				altSumQ := mangaSummariesQuery
				if len(batch) > summaryNarrowThreshold {
					altSumQ = mangaSummariesNarrowQuery
				}
				wantSum := querySummariesWithSQL(t, db, altSumQ, uid, batch)
				if !reflect.DeepEqual(wantSum, gotSum) {
					t.Fatalf("MangaSummaries(n=%d, batch=%d) wide vs narrow mismatch", n, batchSize)
				}
			}
		})
	}
}

// TestLibraryItemsEmptyFastPath verifies that DB.LibraryItems takes the
// existence check fast path on an empty library and skips the summary CTEs.
func TestLibraryItemsEmptyFastPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, uid, _ := seedSummaryScaleDB(t, 0, 0)

	spy := &querySpyConnector{drv: db.r.Driver(), dsn: dsn(db.path, true)}
	spyDB := sql.OpenDB(spy)
	t.Cleanup(func() { _ = spyDB.Close() })
	wrapped := &DB{r: spyDB, w: db.w, path: db.path}

	items, err := wrapped.LibraryItems(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("expected empty library, got %d items", len(items))
	}
	queries := spy.reset()
	if len(queries) != 1 || !strings.Contains(queries[0], "SELECT EXISTS (SELECT 1 FROM library_entry") {
		t.Fatalf("empty LibraryItems executed unexpected queries: %v", queries)
	}
}

// TestSummaryBatchRouting verifies that LibraryItemsByIDs and MangaSummaries
// route len(ids) <= 32 to narrowSummaryQuery and len(ids) > 32 to summaryQuery.
func TestSummaryBatchRouting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, uid, ids := seedSummaryScaleDB(t, 40, 5)

	spy := &querySpyConnector{drv: db.r.Driver(), dsn: dsn(db.path, true)}
	spyDB := sql.OpenDB(spy)
	t.Cleanup(func() { _ = spyDB.Close() })
	wrapped := &DB{r: spyDB, w: db.w, path: db.path}

	for _, tc := range []struct {
		size       int
		wantMarker string
	}{
		{1, "chapter_agg AS"},
		{32, "chapter_agg AS"},
		{33, "st_agg AS MATERIALIZED"},
		{40, "st_agg AS MATERIALIZED"},
	} {
		batch := ids[:tc.size]
		spy.reset()
		if _, err := wrapped.LibraryItemsByIDs(ctx, uid, batch); err != nil {
			t.Fatal(err)
		}
		qs := spy.reset()
		if len(qs) == 0 || !strings.Contains(qs[0], tc.wantMarker) {
			t.Errorf("LibraryItemsByIDs(len=%d) did not route to %q: %v", tc.size, tc.wantMarker, qs)
		}

		spy.reset()
		if _, err := wrapped.MangaSummaries(ctx, uid, batch); err != nil {
			t.Fatal(err)
		}
		qs = spy.reset()
		if len(qs) == 0 || !strings.Contains(qs[0], tc.wantMarker) {
			t.Errorf("MangaSummaries(len=%d) did not route to %q: %v", tc.size, tc.wantMarker, qs)
		}
	}
}

// TestMigration0045ChapterMangaLive verifies upgrading an existing v44 database
// to v45 creates chapter_manga_live cleanly, preserves integrity, and is
// idempotent on reopen.
func TestMigration0045ChapterMangaLive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "upgrade45.db")

	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) < 45 {
		t.Fatalf("expected at least 45 migrations, got %d", len(ms))
	}

	// Build a database at schema version 44 with live and missing chapters.
	rawDB, err := sql.Open(driverName, dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[:44] {
		if _, err := rawDB.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("apply %s: %v", m.name, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, 1)`, m.version); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO source (id, key, kind, name) VALUES (1, 's', 'plugin', 'S')`); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO manga (id, source_id, url, title, created_at) VALUES (1, 1, '/m', 'M', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO chapter (id, manga_id, url, name, source_order, fetched_at, missing_since) VALUES (1, 1, '/c1', 'C1', 1, 10, NULL), (2, 1, '/c2', 'C2', 0, 20, 30)`); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Upgrade to latest (including 0045) via Open, then reopen to verify idempotency.
	for run := range 2 {
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatalf("Open run %d: %v", run, err)
		}
		var ver int
		if err := db.r.QueryRowContext(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&ver); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if ver != len(ms) {
			db.Close()
			t.Fatalf("run %d: schema version = %d, want %d", run, ver, len(ms))
		}
		var idxSQL string
		if err := db.r.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'chapter_manga_live'`).Scan(&idxSQL); err != nil {
			db.Close()
			t.Fatalf("run %d: chapter_manga_live index missing: %v", run, err)
		}
		if !strings.Contains(idxSQL, "WHERE missing_since IS NULL") {
			db.Close()
			t.Fatalf("run %d: unexpected index DDL: %s", run, idxSQL)
		}
		var integrity string
		if err := db.r.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
			db.Close()
			t.Fatalf("run %d: integrity_check = %q, %v", run, integrity, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func BenchmarkLibraryItemsV2(b *testing.B) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		manga    int
		chapters int
	}{
		{"n=0", 0, 0},
		{"n=100", 100, 100},
		{"n=500", 500, 100},
	} {
		b.Run(tc.name, func(b *testing.B) {
			db, uid, ids := seedSummaryScaleDB(b, tc.manga, tc.chapters)
			b.Run("LibraryItems", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					items, err := db.LibraryItems(ctx, uid)
					if err != nil {
						b.Fatal(err)
					}
					if len(items) != tc.manga {
						b.Fatalf("len(items) = %d, want %d", len(items), tc.manga)
					}
				}
			})
			if tc.manga == 500 {
				for _, batchSize := range []int{1, 10, 32, 64} {
					batch := ids[:batchSize]
					b.Run(fmt.Sprintf("LibraryItemsByIDs_%d", batchSize), func(b *testing.B) {
						b.ReportAllocs()
						b.ResetTimer()
						for range b.N {
							items, err := db.LibraryItemsByIDs(ctx, uid, batch)
							if err != nil {
								b.Fatal(err)
							}
							if len(items) != batchSize {
								b.Fatalf("len(items) = %d, want %d", len(items), batchSize)
							}
						}
					})
					b.Run(fmt.Sprintf("MangaSummaries_%d", batchSize), func(b *testing.B) {
						b.ReportAllocs()
						b.ResetTimer()
						for range b.N {
							sums, err := db.MangaSummaries(ctx, uid, batch)
							if err != nil {
								b.Fatal(err)
							}
							if len(sums) != batchSize {
								b.Fatalf("len(sums) = %d, want %d", len(sums), batchSize)
							}
						}
					})
				}
			}
		})
	}
}

type historyPattern int

const (
	historyBinge historyPattern = iota
	historyInterleaved
)

// seedHistoryScaleDB populates a synthetic database for history pagination
// benchmarks with realistic manga descriptions, genres JSON, downloads, and
// read chapter_state timestamps arranged in either binge-reading or
// interleaved order.
func seedHistoryScaleDB(tb testing.TB, mangaCount, chaptersPerManga int, pattern historyPattern) (*DB, model.UserID) {
	tb.Helper()
	ctx := context.Background()
	db := openTest(tb)
	u, err := db.CreateUser(ctx, "reader", model.RoleUser, "")
	if err != nil {
		tb.Fatal(err)
	}
	if mangaCount == 0 || chaptersPerManga == 0 {
		return db, u.ID
	}
	src, err := db.UpsertSource(ctx, model.Source{Key: "synth-hist", Kind: model.SourcePlugin, Name: "SynthHist", Lang: "en"})
	if err != nil {
		tb.Fatal(err)
	}

	nowMs := int64(1_700_000_000_000)
	desc := strings.Repeat("Synthetic synopsis text for history benchmark. ", 8)
	genres := `["Action","Adventure","Comedy","Drama","Fantasy","Slice of Life"]`

	err = db.tx(ctx, func(tx *sql.Tx) error {
		insManga, err := tx.PrepareContext(ctx, `INSERT INTO manga (source_id, url, title, author, artist, description, genres, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insManga.Close()
		insCh, err := tx.PrepareContext(ctx, `INSERT INTO chapter (manga_id, url, name, scanlator, number, source_order, uploaded_at, fetched_at, page_count) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insCh.Close()
		insState, err := tx.PrepareContext(ctx, `INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at) VALUES (?, ?, 1, ?, 18, ?, ?)`)
		if err != nil {
			return err
		}
		defer insState.Close()
		insDL, err := tx.PrepareContext(ctx, `INSERT INTO download (chapter_id, state, position, file, pages, size, queued_at, completed_at) VALUES (?, 'done', ?, ?, 20, 2048, ?, ?)`)
		if err != nil {
			return err
		}
		defer insDL.Close()

		dlPos := int64(1)
		for i := range mangaCount {
			res, err := insManga.ExecContext(ctx, src, fmt.Sprintf("/hist/%d", i), fmt.Sprintf("History Comic %d", i),
				fmt.Sprintf("Author %d", i%30), fmt.Sprintf("Artist %d", i%30), desc, genres, nowMs+int64(i))
			if err != nil {
				return err
			}
			mid, err := res.LastInsertId()
			if err != nil {
				return err
			}
			for j := range chaptersPerManga {
				cres, err := insCh.ExecContext(ctx, mid, fmt.Sprintf("/hist/%d/%d", i, j),
					fmt.Sprintf("Chapter %d", j+1), "SynthGroup", float64(j+1), chaptersPerManga-1-j,
					nowMs+int64(j)*60_000, nowMs+int64(j)*1000, 20)
				if err != nil {
					return err
				}
				cid, err := cres.LastInsertId()
				if err != nil {
					return err
				}
				var readAt int64
				if pattern == historyBinge {
					// All chapters of manga i are read consecutively before moving to manga i+1.
					readAt = nowMs + int64(i*chaptersPerManga+j)*1000
				} else {
					// Chapter j of every manga is read in round-robin order.
					readAt = nowMs + int64(j*mangaCount+i)*1000
				}
				if _, err := insState.ExecContext(ctx, u.ID, cid, j%10 == 0, readAt, readAt); err != nil {
					return err
				}
				if (i+j)%8 == 0 {
					if _, err := insDL.ExecContext(ctx, cid, dlPos, fmt.Sprintf("dl/hist-%d.cbz", cid), nowMs, nowMs); err != nil {
						return err
					}
					dlPos++
				}
			}
		}
		return nil
	})
	if err != nil {
		tb.Fatal(err)
	}
	return db, u.ID
}

func BenchmarkHistory(b *testing.B) {
	ctx := context.Background()
	cases := []struct {
		name     string
		manga    int
		chapters int
		pattern  historyPattern
		limit    int
		pages    int
	}{
		{"empty", 0, 0, historyBinge, 50, 1},
		{"small", 10, 5, historyBinge, 50, 1},
		{"binge", 500, 30, historyBinge, 50, 5},
		{"interleaved", 300, 20, historyInterleaved, 50, 5},
		{"stress_binge", 1000, 50, historyBinge, 50, 10},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			db, uid := seedHistoryScaleDB(b, tc.manga, tc.chapters, tc.pattern)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				var after HistoryCursor
				for range tc.pages {
					entries, next, err := db.History(ctx, uid, HistoryQuery{After: after, Limit: tc.limit})
					if err != nil {
						b.Fatal(err)
					}
					if tc.manga > 0 && len(entries) == 0 {
						b.Fatalf("expected non-empty page")
					}
					if next.ReadAt.IsZero() {
						break
					}
					after = next
				}
			}
		})
	}
}
