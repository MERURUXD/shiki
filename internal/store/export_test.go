package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

// referenceExportSizeQuery mirrors the original 11-table byte-accounting
// formula so tests can verify exact budget boundaries independently of the
// production implementation.
const referenceExportSizeQuery = `WITH manga_ids(id) AS MATERIALIZED (` + exportedMangaQuery + `), payload(bytes) AS (
	SELECT length(CAST(m.url AS BLOB)) + length(CAST(m.title AS BLOB)) + length(CAST(m.author AS BLOB)) +
		length(CAST(m.artist AS BLOB)) + length(CAST(m.description AS BLOB)) + length(CAST(m.genres AS BLOB)) +
		length(CAST(m.thumbnail_url AS BLOB)) + length(CAST(m.web_url AS BLOB)) + length(CAST(s.name AS BLOB))
		FROM manga m JOIN manga_ids x ON x.id = m.id JOIN source s ON s.id = m.source_id
	UNION ALL SELECT length(CAST(c.url AS BLOB)) + length(CAST(c.name AS BLOB)) + length(CAST(c.scanlator AS BLOB))
		FROM chapter c JOIN manga_ids x ON x.id = c.manga_id
	UNION ALL SELECT coalesce(length(residue), 0) + coalesce(length(history_residue), 0) FROM chapter_state WHERE user_id = ?1
	UNION ALL SELECT length(CAST(name AS BLOB)) + coalesce(length(residue), 0) FROM category WHERE user_id = ?1
	UNION ALL SELECT 0 FROM category_manga WHERE user_id = ?1
	UNION ALL SELECT length(CAST(key AS BLOB)) + length(CAST(value AS BLOB)) FROM user_meta WHERE user_id = ?1
	UNION ALL SELECT length(CAST(title AS BLOB)) + length(CAST(url AS BLOB)) + coalesce(length(backup), 0) FROM track WHERE user_id = ?1
	UNION ALL SELECT length(data) FROM manga_residue WHERE user_id = ?1
	UNION ALL SELECT length(data) FROM backup_residue WHERE user_id = ?1
	UNION ALL SELECT length(CAST(name AS BLOB)) + length(data) FROM mihon_source_residue WHERE user_id = ?1
	UNION ALL SELECT length(CAST(url AS BLOB)) + length(data) FROM mihon_orphan_history WHERE user_id = ?1
) SELECT coalesce(sum(1024 + 8 * bytes), 0) FROM payload`

func referenceExportSize(t *testing.T, db *DB, uid model.UserID) int64 {
	t.Helper()
	var size int64
	if err := db.r.QueryRowContext(context.Background(), referenceExportSizeQuery, uid).Scan(&size); err != nil {
		t.Fatalf("referenceExportSizeQuery: %v", err)
	}
	return size
}

// TestExportWithinEquivalenceAndBudget verifies that ExportUserWithin produces
// the exact same UserExport as ExportUser/exportUserPerManga across all 11
// tables, honors exactSize vs exactSize-1 boundaries, and treats budget <= 0
// as unlimited.
func TestExportWithinEquivalenceAndBudget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for seed := range uint64(4) {
		t.Run("seed-"+strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			db := openTest(t)
			users := exportFixture(t, db, seed)
			for _, uid := range users {
				exact := referenceExportSize(t, db, uid)
				want, err := db.exportUserPerManga(ctx, uid)
				if err != nil {
					t.Fatalf("exportUserPerManga(%d): %v", uid, err)
				}
				gotExact, err := db.ExportUserWithin(ctx, uid, exact)
				if err != nil {
					t.Fatalf("ExportUserWithin(uid=%d, budget=%d): %v", uid, exact, err)
				}
				if !reflect.DeepEqual(gotExact, want) {
					t.Fatalf("ExportUserWithin(uid=%d, exact=%d) mismatch", uid, exact)
				}
				if exact > 0 {
					if _, err := db.ExportUserWithin(ctx, uid, exact-1); !errors.Is(err, ErrExportTooLarge) {
						t.Fatalf("ExportUserWithin(uid=%d, budget=%d) err = %v, want ErrExportTooLarge", uid, exact-1, err)
					}
					// Early-abort check with a tiny budget (1 byte).
					if _, err := db.ExportUserWithin(ctx, uid, 1); !errors.Is(err, ErrExportTooLarge) {
						t.Fatalf("ExportUserWithin(uid=%d, budget=1) err = %v, want ErrExportTooLarge", uid, err)
					}
				}
				gotNeg, err := db.ExportUserWithin(ctx, uid, -1)
				if err != nil {
					t.Fatalf("ExportUserWithin(uid=%d, budget=-1): %v", uid, err)
				}
				if !reflect.DeepEqual(gotNeg, want) {
					t.Fatalf("ExportUserWithin(uid=%d, budget=-1) mismatch", uid)
				}
			}
		})
	}
}

// TestExportBudgetNullAndEmptyBoundaries exercises subtle NULL vs empty-row
// cases: empty backup_residue and manga_residue rows (still charged 1024),
// multi-byte UTF-8 genres JSON, NULL vs empty blobs, and user_meta rows
// excluded/overlaid after reading.
func TestExportBudgetNullAndEmptyBoundaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)

	u, err := db.CreateUser(ctx, "edge", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.tx(ctx, func(tx *sql.Tx) error {
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		exec(`INSERT INTO source (id, key, kind, name, lang) VALUES (1, 's1', 'plugin', '源一', 'zh')`)
		exec(`INSERT INTO source_alias (mihon_id, source_id, chapter_url_rule) VALUES (10, 1, '')`)
		// Multi-byte UTF-8 genres JSON with extra whitespace preserved in SQLite.
		exec(`INSERT INTO manga (id, source_id, url, title, author, artist, description, genres, status, thumbnail_url, web_url, initialized, created_at)
			VALUES (1, 1, '/m/1', '标题', '作者', '画师', '简介', '["热血", "冒险"]', 1, '/thumb', '/web', 1, 1700000000000)`)
		exec(`INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, 1, 1700000000000)`, u.ID)
		// Empty BLOB (not NULL) in backup_residue and manga_residue: each must charge 1024.
		exec(`INSERT INTO backup_residue (user_id, data, imported_at) VALUES (?, X'', 1)`, u.ID)
		exec(`INSERT INTO manga_residue (user_id, manga_id, data) VALUES (?, 1, X'')`, u.ID)
		exec(`INSERT INTO mihon_source_residue (user_id, mihon_id, name, data) VALUES (?, 10, '源一', X'')`, u.ID)
		exec(`INSERT INTO mihon_orphan_history (user_id, manga_id, url, data) VALUES (?, 1, '/orphan', X'')`, u.ID)
		// Category with NULL residue and category with empty BLOB residue.
		exec(`INSERT INTO category (id, user_id, name, sort, flags, residue) VALUES (101, ?, '自定义一', 100, 0, NULL), (102, ?, '自定义空', 101, 0, X'')`, u.ID, u.ID)
		exec(`INSERT INTO category_manga (user_id, category_id, manga_id) VALUES (?, 101, 1), (?, 102, 1)`, u.ID, u.ID)
		// Track with NULL backup.
		exec(`INSERT INTO track (user_id, manga_id, tracker, remote_id, title, url, status, last_chapter_read, score, backup)
			VALUES (?, 1, 1, 42, '跟踪', 'https://example.invalid/1', 1, 1, 8, NULL)`, u.ID)
		// Chapters: one with state (NULL residue/history_residue), one with state (empty blobs), one without state.
		exec(`INSERT INTO chapter (id, manga_id, url, name, scanlator, number, source_order, fetched_at) VALUES
			(10, 1, '/c/10', '第一章', '汉化组', 1, 0, 1700000000000),
			(11, 1, '/c/11', '第二章', '', 2, 1, 1700000000000),
			(12, 1, '/c/12', '第三章', '', 3, 2, 1700000000000)`)
		exec(`INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at, residue, history_residue) VALUES
			(?, 10, 1, 0, 5, 1700000001000, 1700000002000, NULL, NULL),
			(?, 11, 0, 1, 0, NULL, 1700000002000, X'', X'')`, u.ID, u.ID)
		exec(`INSERT INTO download (chapter_id, state, position, queued_at) VALUES (10, 'done', 1, 0), (11, 'queued', 2, 0)`)
		// Global meta row that may be touched after reading.
		exec(`INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'global', 0, 'k', '值')`, u.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	exact := referenceExportSize(t, db, u.ID)
	want, err := db.ExportUser(ctx, u.ID)
	if err != nil {
		t.Fatalf("ExportUser: %v", err)
	}
	got, err := db.ExportUserWithin(ctx, u.ID, exact)
	if err != nil {
		t.Fatalf("ExportUserWithin(exact=%d): %v", exact, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExportUserWithin(exact=%d) mismatch:\n got %+v\nwant %+v", exact, got, want)
	}
	if _, err := db.ExportUserWithin(ctx, u.ID, exact-1); !errors.Is(err, ErrExportTooLarge) {
		t.Fatalf("ExportUserWithin(exact-1=%d) err = %v, want ErrExportTooLarge", exact-1, err)
	}
}

// TestExportQueryPlans checks that the export queries avoid full chapter table
// scans and correlated scalar subqueries on source_alias and download, and that
// completed downloads are loaded via the download_queue covering index.
func TestExportQueryPlans(t *testing.T) {
	t.Parallel()
	db := openTest(t)

	mangaPlan := queryPlan(t, db, exportMangaQuery, 1)
	t.Logf("exportMangaQuery: %s", mangaPlan)
	if strings.Contains(mangaPlan, "SEARCH source_alias") && strings.Contains(mangaPlan, "CORRELATED SCALAR SUBQUERY") {
		// Check specifically whether source_alias is inside a correlated subquery.
		if idx := strings.Index(mangaPlan, "SEARCH source_alias"); idx != -1 {
			if sub := strings.LastIndex(mangaPlan[:idx], "CORRELATED SCALAR SUBQUERY"); sub != -1 {
				t.Errorf("exportMangaQuery uses correlated scalar subquery for source_alias: %s", mangaPlan)
			}
		}
	}

	chaptersPlan := queryPlan(t, db, exportChaptersQuery, 1, `[1,2]`)
	t.Logf("exportChaptersQuery: %s", chaptersPlan)
	if strings.Contains(chaptersPlan, "SCAN c") {
		t.Errorf("exportChaptersQuery scans chapter table: %s", chaptersPlan)
	}
	if strings.Contains(chaptersPlan, "CORRELATED SCALAR SUBQUERY") {
		t.Errorf("exportChaptersQuery uses correlated scalar subquery: %s", chaptersPlan)
	}
	if strings.Contains(chaptersPlan, "download") {
		t.Errorf("exportChaptersQuery still queries download table: %s", chaptersPlan)
	}
	if strings.Contains(chaptersPlan, "MERGE (UNION)") {
		t.Errorf("exportChaptersQuery still re-evaluates exportedMangaQuery UNION: %s", chaptersPlan)
	}

	dlPlan := queryPlan(t, db, exportDownloadedChaptersQuery)
	t.Logf("exportDownloadedChaptersQuery: %s", dlPlan)
	if !strings.Contains(dlPlan, "SEARCH download USING COVERING INDEX download_queue (state=?)") {
		t.Errorf("exportDownloadedChaptersQuery does not use download_queue covering index: %s", dlPlan)
	}
}
