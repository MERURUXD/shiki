package store

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestChaptersOfQueryCount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	u, err := db.CreateUser(ctx, "reader", model.RoleUser, "hash")
	if err != nil {
		t.Fatal(err)
	}
	uid := u.ID
	mangaIDs := seedChaptersOfBenchData(t, db, uid, 20, 5)

	spy := &querySpyConnector{drv: db.r.Driver(), dsn: dsn(db.path, true)}
	spyDB := sql.OpenDB(spy)
	t.Cleanup(func() { _ = spyDB.Close() })

	wrapped := *db
	wrapped.r = spyDB

	// Empty input should issue 0 SQL queries.
	spy.reset()
	if chs, st, err := wrapped.ChaptersOf(ctx, uid, nil); err != nil {
		t.Fatal(err)
	} else if len(chs) != 0 || st == nil || len(st) != 0 {
		t.Fatalf("empty ChaptersOf = (%d, %v), want empty slice and non-nil empty map", len(chs), st)
	}
	if qs := spy.reset(); len(qs) != 0 {
		t.Errorf("empty ChaptersOf executed %d SQL queries, want 0", len(qs))
	}

	// Single manga should issue <= 2 SQL queries.
	if chs, _, err := wrapped.ChaptersOf(ctx, uid, mangaIDs[:1]); err != nil {
		t.Fatal(err)
	} else if len(chs) != 5 {
		t.Fatalf("single ChaptersOf len = %d, want 5", len(chs))
	}
	if qs := spy.reset(); len(qs) > 2 {
		t.Errorf("single ChaptersOf executed %d SQL queries, want <= 2", len(qs))
	}

	// 20 manga should issue <= 2 SQL queries (not 2*N = 40).
	if chs, _, err := wrapped.ChaptersOf(ctx, uid, mangaIDs); err != nil {
		t.Fatal(err)
	} else if len(chs) != 100 {
		t.Fatalf("batch ChaptersOf(20) len = %d, want 100", len(chs))
	}
	if qs := spy.reset(); len(qs) > 2 {
		t.Errorf("batch ChaptersOf(20) executed %d SQL queries, want <= 2", len(qs))
	}

	// 20 manga with excludeSource should also issue <= 2 SQL queries.
	if chs, _, err := wrapped.ChaptersOfExcludingSource(ctx, uid, mangaIDs, 999); err != nil {
		t.Fatal(err)
	} else if len(chs) != 100 {
		t.Fatalf("batch ChaptersOfExcludingSource(20) len = %d, want 100", len(chs))
	}
	if qs := spy.reset(); len(qs) > 2 {
		t.Errorf("batch ChaptersOfExcludingSource(20) executed %d SQL queries, want <= 2", len(qs))
	}

	// All manga excluded should skip the state query (1 SQL query).
	if chs, st, err := wrapped.ChaptersOfExcludingSource(ctx, uid, mangaIDs, 1); err != nil {
		t.Fatal(err)
	} else if len(chs) != 0 || st == nil || len(st) != 0 {
		t.Fatalf("all-excluded ChaptersOfExcludingSource = (%d, %v), want empty", len(chs), st)
	}
	if qs := spy.reset(); len(qs) != 1 {
		t.Errorf("all-excluded ChaptersOfExcludingSource executed %d SQL queries, want 1", len(qs))
	}
}

// referenceChaptersOf is the original serial per-manga implementation used as
// an equivalence oracle across edge cases.
func referenceChaptersOf(t *testing.T, db *DB, uid model.UserID, manga []model.MangaID, excludeSource model.SourceID) ([]model.Chapter, map[model.ChapterID]model.ChapterState) {
	t.Helper()
	ctx := context.Background()
	chs := []model.Chapter{}
	states := map[model.ChapterID]model.ChapterState{}
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		seen := map[model.MangaID]bool{}
		for _, id := range manga {
			if seen[id] {
				continue
			}
			seen[id] = true
			if excludeSource != 0 {
				var srcID model.SourceID
				err := tx.QueryRowContext(ctx, `SELECT source_id FROM manga WHERE id = ?`, id).Scan(&srcID)
				if err == sql.ErrNoRows || srcID == excludeSource {
					continue
				}
				if err != nil {
					return err
				}
			}
			list, err := listChapters(ctx, tx, id, false)
			if err != nil {
				return err
			}
			st, err := chapterStates(ctx, tx, uid, id)
			if err != nil {
				return err
			}
			chs = append(chs, list...)
			for _, ch := range list {
				if state, ok := st[ch.ID]; ok {
					states[ch.ID] = state
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return chs, states
}

func TestChaptersOfEquivalence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	localSrc, err := f.db.UpsertSource(ctx, model.Source{Key: model.LocalSourceKey, Kind: model.SourceForeign, Name: "Local", Lang: "und"})
	if err != nil {
		t.Fatal(err)
	}
	remoteManga, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{
		{URL: "/comic/eq-a", Title: "Remote A"},
		{URL: "/comic/eq-b", Title: "Remote B"},
		{URL: "/comic/eq-empty", Title: "Remote Empty"},
	})
	if err != nil {
		t.Fatal(err)
	}
	localManga, err := f.db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{
		{URL: "/local/eq-l", Title: "Local L"},
	})
	if err != nil {
		t.Fatal(err)
	}
	mA, mB, mEmpty, mLocal := remoteManga[0].ID, remoteManga[1].ID, remoteManga[2].ID, localManga[0].ID

	// mA: 3 chapters, then drop chapter 2 so it has missing_since != NULL.
	syncA, err := f.db.SyncChapters(ctx, mA, []model.ChapterInfo{
		{URL: "a/1", Name: "A1", Number: 1, SourceOrder: 2, UploadedAt: day},
		{URL: "a/2", Name: "A2", Number: 2, SourceOrder: 1},
		{URL: "a/3", Name: "A3", Number: 3, SourceOrder: 0, Scanlator: "TeamX"},
	})
	if err != nil {
		t.Fatal(err)
	}
	a1, a2, a3 := syncA.IDs[0], syncA.IDs[1], syncA.IDs[2]
	// Record states on all three (including a2 which will become missing) and for bob to test user isolation.
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{a1}, StatePatch{Read: ptr(true), LastPage: ptr(12), ReadAt: day}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{a2}, StatePatch{Read: ptr(true), Bookmarked: ptr(true), ReadAt: day.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.bob, []model.ChapterID{a3}, StatePatch{Read: ptr(true), ReadAt: day}); err != nil {
		t.Fatal(err)
	}
	// Mark a1 as done download and a3 as queued (not done).
	if _, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{a1, a3}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.StartDownload(ctx, a1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.FinishDownload(ctx, a1, "a1.cbz", 10, 100); err != nil {
		t.Fatal(err)
	}
	// Drop a2 so it gets missing_since set.
	if _, err := f.db.SyncChapters(ctx, mA, []model.ChapterInfo{
		{URL: "a/1", Name: "A1", Number: 1, SourceOrder: 1, UploadedAt: day},
		{URL: "a/3", Name: "A3", Number: 3, SourceOrder: 0, Scanlator: "TeamX"},
	}); err != nil {
		t.Fatal(err)
	}

	// mB: chapters with tied source_order to verify tie-breaking by c.id ASC.
	syncB, err := f.db.SyncChapters(ctx, mB, []model.ChapterInfo{
		{URL: "b/1", Name: "B1", Number: 1, SourceOrder: 5},
		{URL: "b/2", Name: "B2", Number: 2, SourceOrder: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{syncB.IDs[1]}, StatePatch{Bookmarked: ptr(true), LastPage: ptr(3)}); err != nil {
		t.Fatal(err)
	}

	// mLocal: chapters with state for alice.
	syncL, err := f.db.SyncChapters(ctx, mLocal, []model.ChapterInfo{
		{URL: "l/1", Name: "L1", Number: 1, SourceOrder: 0},
		{URL: "l/2", Name: "L2", Number: 2, SourceOrder: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{syncL.IDs[0]}, StatePatch{Read: ptr(true), ReadAt: day}); err != nil {
		t.Fatal(err)
	}

	const unknown model.MangaID = 999999
	cases := []struct {
		name          string
		ids           []model.MangaID
		excludeSource model.SourceID
	}{
		{"empty_nil", nil, 0},
		{"empty_slice", []model.MangaID{}, localSrc},
		{"single_remote", []model.MangaID{mA}, 0},
		{"single_remote_with_exclude", []model.MangaID{mA}, localSrc},
		{"single_local_allowed", []model.MangaID{mLocal}, 0},
		{"single_local_excluded", []model.MangaID{mLocal}, localSrc},
		{"single_dup_collapsed", []model.MangaID{mA, mA, mA}, localSrc},
		{"single_unknown", []model.MangaID{unknown}, localSrc},
		{"single_empty_manga", []model.MangaID{mEmpty}, 0},
		{"multi_reverse_dups_unknown", []model.MangaID{mB, unknown, mLocal, mA, mB, mEmpty, mLocal}, 0},
		{"multi_reverse_dups_unknown_exclude_local", []model.MangaID{mB, unknown, mLocal, mA, mB, mEmpty, mLocal}, localSrc},
		{"multi_all_invisible", []model.MangaID{mLocal, unknown, mLocal}, localSrc},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantChs, wantStates := referenceChaptersOf(t, f.db, f.alice, tc.ids, tc.excludeSource)
			var (
				gotChs    []model.Chapter
				gotStates map[model.ChapterID]model.ChapterState
				err       error
			)
			if tc.excludeSource == 0 {
				gotChs, gotStates, err = f.db.ChaptersOf(ctx, f.alice, tc.ids)
			} else {
				gotChs, gotStates, err = f.db.ChaptersOfExcludingSource(ctx, f.alice, tc.ids, tc.excludeSource)
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotStates == nil {
				t.Fatalf("got nil states map, want non-nil")
			}
			if !reflect.DeepEqual(gotChs, wantChs) {
				t.Fatalf("chapters mismatch:\n got: %+v\nwant: %+v", gotChs, wantChs)
			}
			if !reflect.DeepEqual(gotStates, wantStates) {
				t.Fatalf("states mismatch:\n got: %+v\nwant: %+v", gotStates, wantStates)
			}
		})
	}
}

func TestChaptersOfQueryPlans(t *testing.T) {
	t.Parallel()
	db := openTest(t)

	chapterQueries := []struct {
		name string
		q    string
		args []any
	}{
		{"single", chaptersOfSingleQuery, []any{1}},
		{"single_exclude", chaptersOfSingleExcludingSourceQuery, []any{1, 2}},
		{"batch", chaptersOfBatchQuery, []any{`[1,2]`}},
		{"batch_exclude", chaptersOfBatchExcludingSourceQuery, []any{`[1,2]`, 2}},
	}
	for _, tc := range chapterQueries {
		plan := queryPlan(t, db, tc.q, tc.args...)
		t.Logf("chapters/%s: %s", tc.name, plan)
		if strings.Contains(plan, "download_queue") {
			t.Errorf("%s: query plan uses download_queue: %s", tc.name, plan)
		}
		if !strings.Contains(plan, "SEARCH d USING INTEGER PRIMARY KEY") {
			t.Errorf("%s: downloads not looked up by INTEGER PRIMARY KEY: %s", tc.name, plan)
		}
		if strings.Contains(plan, "SCAN c") {
			t.Errorf("%s: full table scan on chapter: %s", tc.name, plan)
		}
	}

	stateQueries := []struct {
		name string
		q    string
		args []any
	}{
		{"single_states", chaptersOfSingleStatesQuery, []any{1, 1}},
		{"batch_states", chaptersOfBatchStatesQuery, []any{`[1,2]`, 1}},
		{"batch_states_exclude", chaptersOfBatchStatesExcludingSourceQuery, []any{`[1,2]`, 2, 1}},
	}
	for _, tc := range stateQueries {
		plan := queryPlan(t, db, tc.q, tc.args...)
		t.Logf("states/%s: %s", tc.name, plan)
		if strings.Contains(plan, "SCAN s") || strings.Contains(plan, "SCAN c") {
			t.Errorf("%s: unexpected full table scan: %s", tc.name, plan)
		}
		if !strings.Contains(plan, "SEARCH s USING PRIMARY KEY (user_id=? AND chapter_id=?)") {
			t.Errorf("%s: chapter_state not searched by primary key (user_id, chapter_id): %s", tc.name, plan)
		}
	}
}

func seedChaptersOfBenchData(tb testing.TB, db *DB, uid model.UserID, numManga, chapsPerManga int) []model.MangaID {
	tb.Helper()
	if numManga == 0 {
		return nil
	}
	ctx := context.Background()
	nowMs := time.UnixMilli(1700000000000).UTC().UnixMilli()
	totalChaps := numManga * chapsPerManga

	queries := []string{
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'bench-src', 'plugin', 'Bench Source')`,
		fmt.Sprintf(`WITH RECURSIVE m(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM m WHERE i < %d)
			INSERT INTO manga (id, source_id, url, title, created_at)
			SELECT i, 1, '/m/' || i, 'Manga ' || i, %d FROM m`, numManga, nowMs),
		fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d)
			INSERT INTO chapter (id, manga_id, url, name, number, source_order, fetched_at)
			SELECT i, ((i - 1) / %d) + 1, '/c/' || i, 'Chapter ' || i, ((i - 1) %% %d) + 1, (i - 1) %% %d, %d FROM c`,
			totalChaps, chapsPerManga, chapsPerManga, chapsPerManga, nowMs),
		// Mark ~30% of chapters with reading state.
		fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d)
			INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at)
			SELECT %d, i, CASE WHEN i %% 2 = 0 THEN 1 ELSE 0 END, CASE WHEN i %% 5 = 0 THEN 1 ELSE 0 END, i %% 20, %d, %d
			FROM c WHERE i %% 3 = 0`, totalChaps, uid, nowMs, nowMs),
		// Mark ~20% of chapters as finished downloads.
		fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d)
			INSERT INTO download (chapter_id, state, position, queued_at)
			SELECT i, 'done', i, %d FROM c WHERE i %% 5 = 0`, totalChaps, nowMs),
	}
	for _, q := range queries {
		if _, err := db.w.ExecContext(ctx, q); err != nil {
			tb.Fatalf("%s: %v", q, err)
		}
	}
	ids := make([]model.MangaID, numManga)
	for i := range numManga {
		ids[i] = model.MangaID(i + 1)
	}
	return ids
}

func BenchmarkChaptersOf(b *testing.B) {
	ctx := context.Background()
	for _, chapsPerManga := range []int{10, 100} {
		db, err := Open(ctx, b.TempDir()+"/shiki.db")
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = db.Close() })
		u, err := db.CreateUser(ctx, "bench", model.RoleUser, "hash")
		if err != nil {
			b.Fatal(err)
		}
		uid := u.ID
		allIDs := seedChaptersOfBenchData(b, db, uid, 500, chapsPerManga)

		scenarios := []struct {
			name string
			n    int
		}{
			{name: "Empty_0", n: 0},
			{name: "Single_1", n: 1},
			{name: "Small_5", n: 5},
			{name: "Typical_50", n: 50},
			{name: "Typical_200", n: 200},
			{name: "Stress_500", n: 500},
		}
		for _, sc := range scenarios {
			ids := allIDs[:sc.n]
			wantChaps := sc.n * chapsPerManga
			b.Run(fmt.Sprintf("%dch/%s", chapsPerManga, sc.name), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					chs, _, err := db.ChaptersOf(ctx, uid, ids)
					if err != nil {
						b.Fatal(err)
					}
					if len(chs) != wantChaps {
						b.Fatalf("got %d chapters, want %d", len(chs), wantChaps)
					}
				}
			})
		}
	}
}
