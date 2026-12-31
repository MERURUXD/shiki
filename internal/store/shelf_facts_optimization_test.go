package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

type shelfModeBenchEnv struct {
	db  *DB
	uid model.UserID
}

// seedShelfModeBenchLibrary builds a synthetic library with ~85% single-source
// cards and ~15% dual-source works for benchmarking tiered shelf chapter modes.
func seedShelfModeBenchLibrary(tb testing.TB, works, chaptersPerWork int, rules []ShelfRule) shelfModeBenchEnv {
	tb.Helper()
	ctx := context.Background()
	db := openTest(tb)

	user, err := db.CreateUser(ctx, "bench-reader", model.RoleUser, "pw-hash")
	if err != nil {
		tb.Fatal(err)
	}
	srcA, err := db.UpsertSource(ctx, model.Source{
		Key:  "bench-src-a",
		Kind: model.SourcePlugin,
		Name: "Bench A",
		Lang: "en",
	})
	if err != nil {
		tb.Fatal(err)
	}
	srcB, err := db.UpsertSource(ctx, model.Source{
		Key:  "bench-src-b",
		Kind: model.SourcePlugin,
		Name: "Bench B",
		Lang: "zh",
	})
	if err != nil {
		tb.Fatal(err)
	}

	nowMs := time.Now().UnixMilli()
	oldReadMs := time.Now().Add(-72 * time.Hour).UnixMilli()
	recentFetchMs := time.Now().Add(-24 * time.Hour).UnixMilli()

	if works > 0 {
		err = db.tx(ctx, func(tx *sql.Tx) error {
			insertManga, err := tx.PrepareContext(ctx, `
				INSERT INTO manga (source_id, url, title, author, genres, initialized, created_at, fetched_at)
				VALUES (?, ?, ?, ?, '["Action"]', 1, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertManga.Close()

			insertLib, err := tx.PrepareContext(ctx, `
				INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertLib.Close()

			insertWork, err := tx.PrepareContext(ctx, `
				INSERT INTO work (user_id, revision) VALUES (?, 1)`)
			if err != nil {
				return err
			}
			defer insertWork.Close()

			insertWorkMember, err := tx.PrepareContext(ctx, `
				INSERT INTO work_member (user_id, work_id, manga_id, is_primary) VALUES (?, ?, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertWorkMember.Close()

			insertChapters, err := tx.PrepareContext(ctx, `
				WITH RECURSIVE seq(c) AS (
					SELECT 0
					UNION ALL
					SELECT c + 1 FROM seq WHERE c + 1 < ?
				)
				INSERT INTO chapter (manga_id, url, name, scanlator, number, source_order, fetched_at)
				SELECT ?, '/bench/m-' || ? || '/ch-' || (c + 1), 'Ch. ' || (c + 1), 'BenchScan', CAST(c + 1 AS REAL), ? - c, ?
				FROM seq`)
			if err != nil {
				return err
			}
			defer insertChapters.Close()

			insertState, err := tx.PrepareContext(ctx, `
				INSERT INTO chapter_state (user_id, chapter_id, read, last_page, last_read_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertState.Close()

			insertDownload, err := tx.PrepareContext(ctx, `
				INSERT INTO download (chapter_id, state, position, file, pages, size, queued_at, completed_at)
				VALUES (?, 'done', ?, ?, 12, 1024, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertDownload.Close()

			dlPos := 1
			for i := range works {
				res, err := insertManga.ExecContext(ctx,
					srcA,
					fmt.Sprintf("/bench/work-%d-a", i),
					fmt.Sprintf("Bench Work %d", i),
					"Bench Author",
					nowMs,
					recentFetchMs,
				)
				if err != nil {
					return err
				}
				midAInt, err := res.LastInsertId()
				if err != nil {
					return err
				}
				midA := model.MangaID(midAInt)
				if _, err := insertLib.ExecContext(ctx, user.ID, midA, nowMs); err != nil {
					return err
				}

				if chaptersPerWork > 0 {
					chRes, err := insertChapters.ExecContext(ctx, chaptersPerWork, midA, midA, chaptersPerWork, recentFetchMs)
					if err != nil {
						return err
					}
					lastCID, err := chRes.LastInsertId()
					if err != nil {
						return err
					}
					c0 := model.ChapterID(lastCID - int64(chaptersPerWork) + 1)
					// ~60% started cards.
					if i%5 < 3 {
						if _, err := insertState.ExecContext(ctx, user.ID, c0, 1, 10, oldReadMs, oldReadMs); err != nil {
							return err
						}
					}
					if i%3 == 0 {
						for c := range min(2, chaptersPerWork) {
							if _, err := insertDownload.ExecContext(ctx, c0+model.ChapterID(c), dlPos, fmt.Sprintf("bench-%d-%d.cbz", i, c), nowMs, nowMs); err != nil {
								return err
							}
							dlPos++
						}
					}
				}

				// ~15% dual-source works (3 out of every 20).
				if i%20 < 3 {
					resB, err := insertManga.ExecContext(ctx,
						srcB,
						fmt.Sprintf("/bench/work-%d-b", i),
						fmt.Sprintf("Bench Work %d", i),
						"Bench Author",
						nowMs,
						recentFetchMs,
					)
					if err != nil {
						return err
					}
					midBInt, err := resB.LastInsertId()
					if err != nil {
						return err
					}
					midB := model.MangaID(midBInt)
					wRes, err := insertWork.ExecContext(ctx, user.ID)
					if err != nil {
						return err
					}
					wid, err := wRes.LastInsertId()
					if err != nil {
						return err
					}
					if _, err := insertWorkMember.ExecContext(ctx, user.ID, wid, midA, 1); err != nil {
						return err
					}
					if _, err := insertWorkMember.ExecContext(ctx, user.ID, wid, midB, 0); err != nil {
						return err
					}
					if chaptersPerWork > 0 {
						if _, err := insertChapters.ExecContext(ctx, chaptersPerWork, midB, midB, chaptersPerWork, recentFetchMs); err != nil {
							return err
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			tb.Fatal(err)
		}
	}

	if _, err := db.SaveShelf(ctx, user.ID, Shelf{
		Name:     "Bench Target Shelf",
		Position: 1,
		Match:    "all",
		Rules:    rules,
	}); err != nil {
		tb.Fatal(err)
	}

	return shelfModeBenchEnv{db: db, uid: user.ID}
}

func explainPlan(t *testing.T, tx *sql.Tx, query string, args ...any) string {
	t.Helper()
	rows, err := tx.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v\nquery:\n%s", err, query)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func TestShelfChapterModeClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		field string
		want  shelfChapterMode
	}{
		{"category", shelfChaptersNone},
		{"source", shelfChaptersNone},
		{"author", shelfChaptersNone},
		{"tag", shelfChaptersNone},
		{"genre", shelfChaptersNone},
		{"favorite", shelfChaptersNone},
		{"later", shelfChaptersNone},
		{"nsfw", shelfChaptersNone},
		{"estimatedMinutes", shelfChaptersNone},
		{"lastReadDays", shelfChaptersActivity},
		{"updatedDays", shelfChaptersActivity},
		{"started", shelfChaptersStarted},
		{"unread", shelfChaptersCounts},
		{"downloaded", shelfChaptersCounts},
		{"downloadedUnread", shelfChaptersCounts},
		{"", shelfChaptersCounts},
		{"futureMetric", shelfChaptersCounts},
	}
	for _, tc := range cases {
		if got := shelfRuleChapterMode(tc.field); got != tc.want {
			t.Errorf("shelfRuleChapterMode(%q) = %v, want %v", tc.field, got, tc.want)
		}
	}

	metaShelf := Shelf{Name: "Meta", Match: "all", Rules: []ShelfRule{{Field: "favorite", Op: "is"}}}
	activityShelf := Shelf{Name: "Activity", Match: "all", Rules: []ShelfRule{{Field: "updatedDays", Op: "lte", Number: 7}}}
	startedShelf := Shelf{Name: "Started", Match: "all", Rules: []ShelfRule{{Field: "started", Op: "is"}}}
	countsShelf := Shelf{Name: "Counts", Match: "all", Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 1}}}
	invalidCounts := Shelf{Name: "Invalid", Match: "all", InvalidCategory: true, Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 1}}}

	if got := shelvesChapterMode([]Shelf{metaShelf, invalidCounts}); got != shelfChaptersNone {
		t.Errorf("meta + invalid = %v, want shelfChaptersNone", got)
	}
	if got := shelvesChapterMode([]Shelf{metaShelf, activityShelf, invalidCounts}); got != shelfChaptersActivity {
		t.Errorf("meta + activity + invalid = %v, want shelfChaptersActivity", got)
	}
	if got := shelvesChapterMode([]Shelf{metaShelf, activityShelf, startedShelf, invalidCounts}); got != shelfChaptersStarted {
		t.Errorf("meta + activity + started + invalid = %v, want shelfChaptersStarted", got)
	}
	if got := shelvesChapterMode([]Shelf{metaShelf, activityShelf, startedShelf, countsShelf}); got != shelfChaptersCounts {
		t.Errorf("all modes = %v, want shelfChaptersCounts", got)
	}
}

func TestShelfFactsExplainQueryPlans(t *testing.T) {
	t.Parallel()
	env := seedShelfModeBenchLibrary(t, 20, 20, []ShelfRule{{Field: "unread", Op: "gte", Number: 1}})
	var firstManga model.MangaID
	if err := env.db.readTx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT manga_id FROM library_entry WHERE user_id = ?1 LIMIT 1`, env.uid).Scan(&firstManga)
	}); err != nil {
		t.Fatal(err)
	}

	queries := []struct {
		name        string
		sql         string
		args        []any
		wantContain []string
	}{
		{
			name:        "loadShelfReadStates",
			sql:         shelfReadStatesSQL,
			args:        []any{env.uid},
			wantContain: []string{"PRIMARY KEY"},
		},
		{
			name:        "loadShelfDoneDownloads",
			sql:         shelfDoneDownloadsSQL,
			args:        nil,
			wantContain: []string{"COVERING INDEX download_queue"},
		},
		{
			name:        "loadShelfDeviceDownloads",
			sql:         shelfDoneDownloadsSQL + shelfDeviceDownloadsSQL,
			args:        []any{"[1,2,2]"},
			wantContain: []string{"COVERING INDEX download_queue", "SEARCH c USING INTEGER PRIMARY KEY"},
		},
		{
			name:        "checkServerFilesAlongsideDeviceDownloads",
			sql:         shelfDownloadFilesSQL + shelfDeviceDownloadsSQL,
			args:        []any{"[1,2,2]"},
			wantContain: []string{"SEARCH d USING INDEX download_queue", "SEARCH c USING INTEGER PRIMARY KEY"},
		},
		{
			name:        "loadShelfChapterActivity",
			sql:         shelfMembers + shelfChapterActivitySQL,
			args:        []any{env.uid},
			wantContain: []string{"COVERING INDEX chapter_manga_live"},
		},
		{
			name:        "loadShelfStartedComplete",
			sql:         shelfStartedChaptersSQL,
			args:        []any{firstManga},
			wantContain: []string{"INDEX chapter_manga_live"},
		},
		{
			name:        "loadShelfChapterCounts",
			sql:         shelfMembers + shelfChapterCountsSQL,
			args:        []any{env.uid},
			wantContain: []string{"INDEX chapter_manga_live"},
		},
	}

	err := env.db.readTx(t.Context(), func(tx *sql.Tx) error {
		for _, tc := range queries {
			plan := explainPlan(t, tx, tc.sql, tc.args...)
			if strings.Contains(plan, "USE TEMP B-TREE") {
				t.Errorf("%s uses TEMP B-TREE:\n%s", tc.name, plan)
			}
			for _, sub := range tc.wantContain {
				if !strings.Contains(plan, sub) {
					t.Errorf("%s plan missing %q:\n%s", tc.name, sub, plan)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// loadShelfFactsLegacy runs the original monolithic loadShelfChapters query as
// a ground-truth reference for semantic equivalence testing.
func loadShelfFactsLegacy(ctx context.Context, tx *sql.Tx, uid model.UserID) ([]shelfFacts, error) {
	q := shelfQuery{members: shelfMembers, args: []any{uid}, chapterMode: shelfChaptersCounts}
	rows, err := tx.QueryContext(ctx, q.members+`
		SELECT b.work_id, b.mid, b.preferred, m.source_id, m.title, m.author, m.genres, s.content_rating = 'adult'
		FROM members b JOIN manga m ON m.id = b.mid JOIN source s ON s.id = m.source_id
		ORDER BY b.work_id, b.mid`, q.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	adult := map[model.SourceID]bool{}
	var facts []shelfFacts
	byMember := map[model.MangaID]int{}
	titles := map[model.MangaID]string{}
	for rows.Next() {
		var wid model.WorkID
		var mid model.MangaID
		var preferred, isAdult bool
		var source model.SourceID
		var title, author, raw string
		if err := rows.Scan(&wid, &mid, &preferred, &source, &title, &author, &raw, &isAdult); err != nil {
			return nil, err
		}
		adult[source] = isAdult
		if wid == 0 || len(facts) == 0 || facts[len(facts)-1].Work != wid {
			facts = append(facts, shelfFacts{Work: wid})
		}
		i := len(facts) - 1
		f := &facts[i]
		byMember[mid] = i
		titles[mid] = title
		if preferred {
			f.Primary = mid
		}
		f.Members = append(f.Members, mid)
		if !slices.Contains(f.Sources, source) {
			f.Sources = append(f.Sources, source)
		}
		if author != "" && !slices.Contains(f.Authors, author) {
			f.Authors = append(f.Authors, author)
		}
		var genres []string
		if err := json.Unmarshal([]byte(raw), &genres); err != nil {
			return nil, err
		}
		for _, g := range genres {
			if !slices.Contains(f.Genres, g) {
				f.Genres = append(f.Genres, g)
			}
		}
	}
	if err := rows.Err(); err != nil || len(facts) == 0 {
		return nil, err
	}
	links, err := tx.QueryContext(ctx, q.members+allCategoryLinksSQL(` AND manga_id IN (SELECT mid FROM members)`)+` ORDER BY category_id`, q.args...)
	if err != nil {
		return nil, err
	}
	defer links.Close()
	for links.Next() {
		var mid model.MangaID
		var cid model.CategoryID
		if err := links.Scan(&mid, &cid); err != nil {
			return nil, err
		}
		if i, ok := byMember[mid]; ok {
			f := &facts[i]
			if n := len(f.Categories); n == 0 || f.Categories[n-1] != cid {
				f.Categories = append(f.Categories, cid)
			}
		}
	}
	if err := links.Err(); err != nil {
		return nil, err
	}
	meta, err := globalMarks(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	if err := applyShelfMarks(facts, byMember, meta, adult); err != nil {
		return nil, err
	}
	if err := q.loadShelfOverrides(ctx, tx, uid, facts, byMember); err != nil {
		return nil, err
	}
	if err := q.loadShelfChapters(ctx, tx, facts, byMember, titles); err != nil {
		return nil, err
	}
	return facts, nil
}

func TestShelfFactsOptimizationEquivalence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("empty_library", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		user, err := db.CreateUser(ctx, "empty-user", model.RoleUser, "pw")
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name  string
			rules []ShelfRule
		}{
			{"activity", []ShelfRule{{Field: "updatedDays", Op: "lte", Number: 7}, {Field: "lastReadDays", Op: "lte", Number: 7}}},
			{"started", []ShelfRule{{Field: "started", Op: "is"}}},
			{"counts", []ShelfRule{{Field: "unread", Op: "gte", Number: 1}, {Field: "downloaded", Op: "gte", Number: 0}}},
		} {
			preview, err := db.PreviewShelf(ctx, user.ID, 0, "all", tc.rules)
			if err != nil {
				t.Fatalf("PreviewShelf(%s): %v", tc.name, err)
			}
			if len(preview.Matched) != 0 || len(preview.Unknown) != 0 {
				t.Fatalf("PreviewShelf(%s) = %+v, want empty", tc.name, preview)
			}
		}
	})

	t.Run("edge_cases_and_download_isolation", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		user, err := db.CreateUser(ctx, "edge-user", model.RoleUser, "pw")
		if err != nil {
			t.Fatal(err)
		}
		srcA, err := db.UpsertSource(ctx, model.Source{Key: "edge-a", Kind: model.SourcePlugin, Name: "Edge A", Lang: "zh"})
		if err != nil {
			t.Fatal(err)
		}
		srcB, err := db.UpsertSource(ctx, model.Source{Key: "edge-b", Kind: model.SourcePlugin, Name: "Edge B", Lang: "en"})
		if err != nil {
			t.Fatal(err)
		}
		addLib := func(src model.SourceID, url, title string) model.MangaID {
			t.Helper()
			m := addWorkManga(t, db, src, url)
			if err := db.UpdateMangaDetails(ctx, m, model.MangaInfo{Title: title}); err != nil {
				t.Fatal(err)
			}
			if err := db.AddToLibrary(ctx, user.ID, m); err != nil {
				t.Fatal(err)
			}
			return m
		}
		markDone := func(cid model.ChapterID, file string) {
			t.Helper()
			if _, err := db.EnqueueDownloads(ctx, []model.ChapterID{cid}); err != nil {
				t.Fatal(err)
			}
			if ok, err := db.StartDownload(ctx, cid); !ok || err != nil {
				t.Fatalf("start download: %v %v", ok, err)
			}
			if ok, err := db.FinishDownload(ctx, cid, file, 10, 1024); !ok || err != nil {
				t.Fatalf("finish download: %v %v", ok, err)
			}
		}

		readAt := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Millisecond)

		// 1. Single-source multi-scanlator same-chapter merge:
		// Ch 1 has two scanlators: group A read, group B downloaded.
		// Ch 2 has one scanlator: unread & downloaded.
		mMultiScan := addLib(srcA, "/edge/multi-scan", "MultiScan Work")
		sMultiScan, err := db.SyncChapters(ctx, mMultiScan, []model.ChapterInfo{
			{URL: "/ms/2", Name: "第2话", Scanlator: "甲组", Number: 2, SourceOrder: 0},
			{URL: "/ms/1b", Name: "第1话", Scanlator: "乙组", Number: 1, SourceOrder: 1},
			{URL: "/ms/1a", Name: "第1话", Scanlator: "甲组", Number: 1, SourceOrder: 2},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.PatchChapterStates(ctx, user.ID, []model.ChapterID{sMultiScan.IDs[2]}, StatePatch{Read: ptr(true), ReadAt: readAt}); err != nil {
			t.Fatal(err)
		}
		markDone(sMultiScan.IDs[1], "ms-1b.cbz")
		markDone(sMultiScan.IDs[0], "ms-2.cbz")

		// 2. Single-source duplicate chapter ambiguity (Complete = false, unstarted).
		mAmbig := addLib(srcA, "/edge/ambig", "Ambiguous Work")
		if _, err := db.SyncChapters(ctx, mAmbig, []model.ChapterInfo{
			{URL: "/am/2", Name: "第2话", Number: 2, SourceOrder: 0},
			{URL: "/am/1b", Name: "第1话", Number: 1, SourceOrder: 1},
			{URL: "/am/1a", Name: "第1话", Number: 1, SourceOrder: 2},
		}); err != nil {
			t.Fatal(err)
		}

		// 3. All-missing chapters with read state (Started = true, LastRead != 0, Updated = 0, Complete = false).
		mMissing := addLib(srcA, "/edge/all-missing", "All Missing Work")
		sMissing, err := db.SyncChapters(ctx, mMissing, []model.ChapterInfo{
			{URL: "/miss/1", Name: "第1话", Number: 1, SourceOrder: 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.PatchChapterStates(ctx, user.ID, sMissing.IDs, StatePatch{Read: ptr(true), ReadAt: readAt}); err != nil {
			t.Fatal(err)
		}
		// Mark chapter missing.
		if err := db.tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE chapter SET missing_since = ? WHERE manga_id = ?`, time.Now().UnixMilli(), mMissing)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// 4. Bookmark-only chapter_state (no read, last_page=0, last_read_at=NULL -> Started = false).
		mBookmark := addLib(srcA, "/edge/bookmark-only", "Bookmark Only Work")
		sBookmark, err := db.SyncChapters(ctx, mBookmark, []model.ChapterInfo{
			{URL: "/bm/1", Name: "第1话", Number: 1, SourceOrder: 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.PatchChapterStates(ctx, user.ID, sBookmark.IDs, StatePatch{Bookmarked: ptr(true)}); err != nil {
			t.Fatal(err)
		}

		// 5. Multi-source conflict (Complete = false, unstarted).
		mConflictA := addLib(srcA, "/edge/conflict-a", "Conflict Work")
		mConflictB := addWorkManga(t, db, srcB, "/edge/conflict-b")
		if _, err := db.SyncChapters(ctx, mConflictA, []model.ChapterInfo{
			{URL: "/ca/1", Name: "第1话", Number: 1, SourceOrder: 0},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SyncChapters(ctx, mConflictB, []model.ChapterInfo{
			{URL: "/cb/10", Name: "第10话", Number: 10, SourceOrder: 0},
		}); err != nil {
			t.Fatal(err)
		}
		createTestWork(t, db, user.ID, mConflictA, mConflictA, mConflictB)

		// 6. Multi-source clean merge (Complete = true, started on secondary).
		mCleanA := addLib(srcA, "/edge/clean-a", "Clean Work")
		mCleanB := addWorkManga(t, db, srcB, "/edge/clean-b")
		if _, err := db.SyncChapters(ctx, mCleanA, []model.ChapterInfo{
			{URL: "/cla/2", Name: "第2话", Number: 2, SourceOrder: 0},
			{URL: "/cla/1", Name: "第1话", Number: 1, SourceOrder: 1},
		}); err != nil {
			t.Fatal(err)
		}
		sCleanB, err := db.SyncChapters(ctx, mCleanB, []model.ChapterInfo{
			{URL: "/clb/2", Name: "Ch. 2", Number: 2, SourceOrder: 0},
			{URL: "/clb/1", Name: "Ch. 1", Number: 1, SourceOrder: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.PatchChapterStates(ctx, user.ID, []model.ChapterID{sCleanB.IDs[1]}, StatePatch{LastPage: ptr(5), ReadAt: readAt}); err != nil {
			t.Fatal(err)
		}
		createTestWork(t, db, user.ID, mCleanA, mCleanA, mCleanB)

		// Load ground-truth legacy facts once.
		var legacyFacts []shelfFacts
		if err := db.readTx(ctx, func(tx *sql.Tx) error {
			var err error
			legacyFacts, err = loadShelfFactsLegacy(ctx, tx, user.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Verify shelfChaptersCounts facts match legacyFacts bit-for-bit.
		var newFullFacts []shelfFacts
		if err := db.readTx(ctx, func(tx *sql.Tx) error {
			var err error
			newFullFacts, err = loadShelfFacts(ctx, tx, user.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(newFullFacts, legacyFacts) {
			t.Fatalf("loadShelfFacts mismatch vs legacy:\ngot:  %+v\nwant: %+v", newFullFacts, legacyFacts)
		}

		// Verify each tiered mode produces identical ShelfResult / ShelfPreview to legacyFacts.
		ruleSets := []struct {
			name  string
			match string
			rules []ShelfRule
			mode  shelfChapterMode
		}{
			{
				name:  "activity_only",
				match: "any",
				rules: []ShelfRule{
					{Field: "updatedDays", Op: "lte", Number: 7},
					{Field: "lastReadDays", Op: "lte", Number: 7},
				},
				mode: shelfChaptersActivity,
			},
			{
				name:  "started_is",
				match: "all",
				rules: []ShelfRule{{Field: "started", Op: "is"}},
				mode:  shelfChaptersStarted,
			},
			{
				name:  "started_isNot",
				match: "all",
				rules: []ShelfRule{{Field: "started", Op: "isNot"}},
				mode:  shelfChaptersStarted,
			},
			{
				name:  "started_and_activity",
				match: "all",
				rules: []ShelfRule{
					{Field: "started", Op: "is"},
					{Field: "lastReadDays", Op: "lte", Number: 7},
					{Field: "updatedDays", Op: "lte", Number: 7},
				},
				mode: shelfChaptersStarted,
			},
			{
				name:  "counts_all",
				match: "all",
				rules: []ShelfRule{
					{Field: "unread", Op: "gte", Number: 1},
					{Field: "downloaded", Op: "gte", Number: 1},
					{Field: "downloadedUnread", Op: "gte", Number: 1},
				},
				mode: shelfChaptersCounts,
			},
		}

		at := time.Now()
		for _, rs := range ruleSets {
			if gotMode := shelfRulesChapterMode(rs.rules); gotMode != rs.mode {
				t.Fatalf("%s: mode = %v, want %v", rs.name, gotMode, rs.mode)
			}
			var tieredFacts []shelfFacts
			if err := db.readTx(ctx, func(tx *sql.Tx) error {
				var err error
				tieredFacts, err = loadShelfFactsForShelves(ctx, tx, user.ID, rs.mode)
				return err
			}); err != nil {
				t.Fatalf("%s: loadShelfFactsForShelves: %v", rs.name, err)
			}
			s := Shelf{Name: rs.name, Match: rs.match, Rules: rs.rules}
			gotRes := s.evaluate(tieredFacts, at, true)
			wantRes := s.evaluate(legacyFacts, at, true)
			if !reflect.DeepEqual(gotRes, wantRes) {
				t.Fatalf("%s: ShelfResult mismatch:\ngot:  %+v\nwant: %+v", rs.name, gotRes, wantRes)
			}
			// Also verify DB.PreviewShelf matches.
			preview, err := db.PreviewShelf(ctx, user.ID, 0, rs.match, rs.rules)
			if err != nil {
				t.Fatalf("%s: PreviewShelf: %v", rs.name, err)
			}
			if !slices.Equal(preview.Matched, wantRes.Matched) || !slices.Equal(preview.Unknown, wantRes.Unknown) {
				t.Fatalf("%s: PreviewShelf mismatch:\ngot:  matched=%v unknown=%v\nwant: matched=%v unknown=%v",
					rs.name, preview.Matched, preview.Unknown, wantRes.Matched, wantRes.Unknown)
			}
		}

		// Explicit semantic assertions on key edge cases.
		byPrimary := map[model.MangaID]shelfFacts{}
		for _, f := range newFullFacts {
			byPrimary[f.Primary] = f
		}
		if f := byPrimary[mMultiScan]; !f.Complete || f.Total != 2 || f.Unread != 1 || f.Downloaded != 2 || f.DownloadedUnread != 1 || !f.Started {
			t.Fatalf("mMultiScan facts = %+v, want Complete=true Total=2 Unread=1 Downloaded=2 DownloadedUnread=1 Started=true", f)
		}
		if f := byPrimary[mAmbig]; f.Complete || f.Started {
			t.Fatalf("mAmbig facts = %+v, want Complete=false Started=false", f)
		}
		if f := byPrimary[mMissing]; f.Complete || !f.Started || f.LastRead.IsZero() || !f.Updated.IsZero() {
			t.Fatalf("mMissing facts = %+v, want Complete=false Started=true LastRead!=0 Updated=0", f)
		}
		if f := byPrimary[mBookmark]; !f.Complete || f.Started || !f.LastRead.IsZero() {
			t.Fatalf("mBookmark facts = %+v, want Complete=true Started=false LastRead=0", f)
		}
		if f := byPrimary[mConflictA]; f.Complete || f.Started {
			t.Fatalf("mConflictA facts = %+v, want Complete=false Started=false", f)
		}
		if f := byPrimary[mCleanA]; !f.Complete || !f.Started || f.Total != 2 || f.Unread != 2 {
			t.Fatalf("mCleanA facts = %+v, want Complete=true Started=true Total=2 Unread=2", f)
		}

		// Verify DB.DownloadWork isolation (still populates Unified, Numbers, Read, Reading, ShelfMatch).
		startedShelf, err := db.SaveShelf(ctx, user.ID, Shelf{
			Name:     "Started BG",
			Position: 1,
			Match:    "all",
			Rules:    []ShelfRule{{Field: "started", Op: "is"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		dw, err := db.DownloadWork(ctx, user.ID, mMultiScan, startedShelf.ID)
		if err != nil {
			t.Fatalf("DownloadWork: %v", err)
		}
		if len(dw.Unified.Sequences) != 1 || len(dw.Unified.Sequences[0].Entries) != 2 {
			t.Fatalf("DownloadWork.Unified = %+v, want 1 sequence with 2 entries", dw.Unified)
		}
		if len(dw.Numbers) != 3 || !dw.Read[sMultiScan.IDs[2]] || dw.Reading != mMultiScan || !dw.ShelfMatch {
			t.Fatalf("DownloadWork fields mismatch: %+v", dw)
		}
	})
}

func BenchmarkShelfFactsModes(b *testing.B) {
	modes := []struct {
		name  string
		rules []ShelfRule
	}{
		{
			name: "ActivityOnly",
			rules: []ShelfRule{
				{Field: "updatedDays", Op: "lte", Number: 30},
				{Field: "lastReadDays", Op: "lte", Number: 30},
			},
		},
		{
			name: "StartedLastRead",
			rules: []ShelfRule{
				{Field: "started", Op: "is"},
				{Field: "lastReadDays", Op: "lte", Number: 30},
				{Field: "updatedDays", Op: "lte", Number: 30},
			},
		},
		{
			name: "UnreadDownloaded",
			rules: []ShelfRule{
				{Field: "unread", Op: "gte", Number: 1},
				{Field: "downloaded", Op: "gte", Number: 0},
				{Field: "downloadedUnread", Op: "gte", Number: 0},
			},
		},
	}
	scales := []struct {
		name     string
		works    int
		chapters int
	}{
		{name: "Empty_0x0", works: 0, chapters: 0},
		{name: "Small_10x20", works: 10, chapters: 20},
		{name: "Typical_200x100", works: 200, chapters: 100},
		{name: "Stress_500x100", works: 500, chapters: 100},
	}

	ctx := context.Background()
	for _, m := range modes {
		for _, sc := range scales {
			b.Run(m.name+"/"+sc.name, func(b *testing.B) {
				env := seedShelfModeBenchLibrary(b, sc.works, sc.chapters, m.rules)
				if _, err := env.db.Shelves(ctx, env.uid); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					if _, err := env.db.Shelves(ctx, env.uid); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
