package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// queryPlan returns the details of SQLite's plan for q.
func queryPlan(t *testing.T, db *DB, q string, args ...any) string {
	t.Helper()
	rows, err := db.r.QueryContext(context.Background(), `EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan, "; ")
}

// TestChapterReferencesUseIndexes: checking whether anything refers to a
// chapter searches each table instead of scanning it, which took tens of
// milliseconds per moved chapter in a library of a few thousand manga.
func TestChapterReferencesUseIndexes(t *testing.T) {
	t.Parallel()
	plan := queryPlan(t, openTest(t), chapterReferencedQuery, 1)
	for _, table := range []string{"chapter_state", "read_event", "user_meta", "download"} {
		if !strings.Contains(plan, "SEARCH "+table+" ") {
			t.Errorf("%s is not searched by index: %s", table, plan)
		}
	}
}

// TestDownloadedCountWalksChapters: a manga's finished downloads are counted
// from its chapters in narrow per-manga queries. Driven by download_queue
// instead, a per-manga lookup visits every finished download of the server for
// each manga, which took seconds once a few thousand chapters were downloaded.
func TestDownloadedCountWalksChapters(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	for name, q := range map[string]string{
		"narrowSummary": narrowSummaryQuery(``, `SELECT m.id AS manga_id FROM manga m WHERE m.id = 1`, ``, ``),
		"downloads":     `SELECT ` + downloadedCount + ` FROM manga m WHERE m.id = 1`,
	} {
		plan := queryPlan(t, db, q, 1)
		if strings.Contains(plan, "download_queue") || !strings.Contains(plan, "SEARCH d USING INTEGER PRIMARY KEY") {
			t.Errorf("%s: downloads are not looked up by chapter: %s", name, plan)
		}
	}
}

// TestChapterReadEventsUseIndex: a chapter's reading events are found by
// index whether or not the lookup filters on imported. Without one, an
// export scans the user's whole history for every chapter it writes.
func TestChapterReadEventsUseIndex(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	rows, err := db.r.QueryContext(context.Background(),
		`EXPLAIN QUERY PLAN SELECT max(read_at) FROM read_event WHERE user_id = 1 AND chapter_id = 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(plan, "; "); !strings.Contains(got, "read_event_chapter (user_id=? AND chapter_id=?") {
		t.Fatalf("plan: %s", got)
	}
}

// TestReadingTimeUsesIndexes: summing a period's reading time reads the
// events and the local sessions subtracted from imported ones from indexes
// alone, without visiting each event's row, and an export still finds a
// chapter's events through read_event_chapter rather than walking all of
// the user's events in read_event_span for every chapter.
func TestReadingTimeUsesIndexes(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	plan := queryPlan(t, db, `SELECT sum(duration_ms) FROM counted_read_event
		WHERE user_id = ?1 AND read_at >= ?2 AND read_at < ?3`, 1, 0, 1<<62)
	if !strings.Contains(plan, "COVERING INDEX read_event_span (user_id=? AND read_at>? AND read_at<?)") ||
		strings.Contains(plan, "SEARCH local USING INDEX") {
		t.Errorf("period sum visits event rows: %s", plan)
	}
	plan = queryPlan(t, db, userReadEventsQuery, 1)
	if !strings.Contains(plan, "COVERING INDEX read_event_chapter (user_id=?)") || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("user read events do not walk read_event_chapter as a covering index: %s", plan)
	}
	for _, tc := range []struct {
		name string
		q    string
		args []any
	}{
		{"export", exportChaptersQuery, []any{1, `[1,2]`}},
		{"sync", syncChaptersQuery, []any{1}},
	} {
		full := queryPlan(t, db, tc.q, tc.args...)
		if strings.Contains(full, "read_event") {
			t.Errorf("%s chapters query still references read_event: %s", tc.name, full)
		}
		if top := topLevelQueryPlan(t, db, tc.q, tc.args...); strings.Contains(top, "TEMP B-TREE") {
			t.Errorf("%s chapters query sorts in a temp B-tree: %s", tc.name, top)
		}
	}
}

// topLevelQueryPlan returns the top-level (parent == 0) steps of SQLite's
// query plan for q, excluding nested CTE materialization steps.
func topLevelQueryPlan(t *testing.T, db *DB, q string, args ...any) string {
	t.Helper()
	rows, err := db.r.QueryContext(context.Background(), `EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		if parent == 0 {
			plan = append(plan, detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan, "; ")
}

// TestWALSizeLimit: the writer cuts a WAL that a long read let grow back to
// walSizeLimit when it starts over, instead of keeping the peak on disk.
func TestWALSizeLimit(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	var limit int64
	if err := db.w.QueryRowContext(context.Background(), `PRAGMA journal_size_limit`).Scan(&limit); err != nil || limit != walSizeLimit {
		t.Fatalf("journal_size_limit = %d, %v", limit, err)
	}
}

// TestHistoryWalksIndex: a history page reads the user's history newest
// first by index and stops when the page is full, instead of sorting all of
// it. Picking each manga's last read chapter before sorting took half a
// second per page in a library of a few thousand manga.
func TestHistoryWalksIndex(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	after := HistoryCursor{ReadAt: time.UnixMilli(1700000000000), Chapter: 3}
	for _, hq := range []HistoryQuery{
		{Limit: 50}, {Limit: 50, After: after},
		{Limit: 50, ExcludeSource: 7}, {Limit: 50, After: after, ExcludeSource: 7},
	} {
		q, args := historyIDsQuery(1, hq.ExcludeSource, hq.After)
		plan := queryPlan(t, db, q, args...)
		if !strings.HasPrefix(plan, "SEARCH h USING COVERING INDEX chapter_state_history ") || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%+v: phase 1 history does not walk covering index: %s", hq, plan)
		}
		if hq.ExcludeSource == 0 && strings.Contains(plan, "manga") {
			t.Errorf("%+v: phase 1 should not join manga without ExcludeSource: %s", hq, plan)
		}
	}
	hydratePlan := queryPlan(t, db, historyHydrateQuery, `[1,2]`, 1)
	for _, want := range []string{
		"SEARCH c USING INTEGER PRIMARY KEY",
		"SEARCH m USING INTEGER PRIMARY KEY",
		"SEARCH h USING PRIMARY KEY (user_id=? AND chapter_id=?)",
	} {
		if !strings.Contains(hydratePlan, want) {
			t.Errorf("history hydrate plan missing %q: %s", want, hydratePlan)
		}
	}
	for _, bad := range []string{"SCAN c", "SCAN m", "SCAN h"} {
		if strings.Contains(hydratePlan, bad) {
			t.Errorf("history hydrate plan performs table scan %q: %s", bad, hydratePlan)
		}
	}

	for _, hq := range []HistoryQuery{
		{Limit: 50, PerChapter: true}, {Limit: 50, PerChapter: true, After: after},
		{Limit: 50, PerChapter: true, Work: 2, After: after},
		{Limit: 50, PerChapter: true, ExcludeSource: 7}, {Limit: 50, PerChapter: true, After: after, ExcludeSource: 7},
		{Limit: 50, PerChapter: true, Work: 2, After: after, ExcludeSource: 7},
	} {
		q, args := historyQuery(1, hq)
		plan := queryPlan(t, db, q, args...)
		if !strings.HasPrefix(plan, "SEARCH h USING INDEX chapter_state_history ") || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%+v: history is not read in index order: %s", hq, plan)
		}
	}
}

// TestHistoryDefaultUsesCoveringIndexTwoPhase verifies that default per-manga
// history pagination executes Phase 1 via COVERING INDEX chapter_state_history
// without touching manga/download columns, and short-circuits when empty.
func TestHistoryDefaultUsesCoveringIndexTwoPhase(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{f.chapters[0]}, StatePatch{
		Read:   ptr(true),
		ReadAt: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}

	spy := &querySpyConnector{drv: f.db.r.Driver(), dsn: dsn(f.db.path, true)}
	spyDB := sql.OpenDB(spy)
	t.Cleanup(func() { _ = spyDB.Close() })
	wrapped := &DB{r: spyDB, w: f.db.w, path: f.db.path}

	// Non-empty default per-manga page: Phase 1 must be covering-index scan without manga/download hydration,
	// followed by Phase 2 PK hydration.
	spy.reset()
	entries, _, err := wrapped.History(ctx, f.alice, HistoryQuery{Limit: 10})
	if err != nil || len(entries) != 1 {
		t.Fatalf("History(alice) = %d entries, err=%v", len(entries), err)
	}
	qs := spy.reset()
	if len(qs) < 2 {
		t.Fatalf("expected two-phase queries for non-empty history, got %d: %v", len(qs), qs)
	}
	if strings.Contains(qs[0], "m.genres") || strings.Contains(qs[0], "FROM download") {
		t.Fatalf("phase 1 should not hydrate manga/download columns: %s", qs[0])
	}
	plan := queryPlan(t, f.db, qs[0], f.alice)
	if !strings.HasPrefix(plan, "SEARCH h USING COVERING INDEX chapter_state_history ") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("phase 1 does not walk chapter_state_history as covering index: %s", plan)
	}

	// Empty history (bob): must short-circuit after Phase 1 without running Phase 2 or user_meta.
	spy.reset()
	entries, _, err = wrapped.History(ctx, f.bob, HistoryQuery{Limit: 10})
	if err != nil || len(entries) != 0 {
		t.Fatalf("History(bob) = %d entries, err=%v", len(entries), err)
	}
	qs = spy.reset()
	if len(qs) != 1 {
		t.Fatalf("expected empty history to short-circuit after phase 1, got %d queries: %v", len(qs), qs)
	}
}

func TestHistorySnapshotDuringClear(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, uid := seedHistoryScaleDB(t, 2, 1, historyBinge)
	page := HistoryQuery{Limit: 1}
	first, cursor, err := db.History(ctx, uid, page)
	if err != nil || len(first) != 1 || cursor.ReadAt.IsZero() {
		t.Fatalf("initial page = %+v, cursor = %+v, err = %v", first, cursor, err)
	}
	cid := first[0].Chapter.ID
	key := model.MetaKey{Scope: model.MetaChapter, TargetID: int64(cid), Key: "note"}
	if err := db.SetMeta(ctx, uid, map[model.MetaKey]string{key: "before"}); err != nil {
		t.Fatal(err)
	}

	// Commit on the WAL writer after choosing IDs and before reading the page.
	spy := &querySpyConnector{drv: db.r.Driver(), dsn: dsn(db.path, true)}
	spy.beforeQuery = func(q string) {
		if q != historyHydrateQuery {
			return
		}
		if n, err := db.ClearHistory(ctx, uid, HistoryClear{Chapters: []model.ChapterID{cid}}); err != nil || n != 1 {
			t.Errorf("clear = %d, %v", n, err)
			return
		}
		if err := db.SetMeta(ctx, uid, map[model.MetaKey]string{key: "after"}); err != nil {
			t.Error(err)
		}
	}
	reader := sql.OpenDB(spy)
	t.Cleanup(func() { _ = reader.Close() })
	wrapped := &DB{r: reader, w: db.w, path: db.path}
	got, next, err := wrapped.History(ctx, uid, page)
	if err != nil || len(got) != 1 || got[0].Chapter.ID != cid || got[0].Meta[key.Key] != "before" || next != cursor {
		t.Fatalf("mixed snapshots: page = %+v, cursor = %+v, err = %v", got, next, err)
	}
	got, next, err = db.History(ctx, uid, page)
	if err != nil || len(got) != 1 || got[0].Chapter.ID == cid || !next.ReadAt.IsZero() {
		t.Fatalf("page after clear = %+v, cursor = %+v, err = %v", got, next, err)
	}
}

// TestReadDownloadsFindWorkFollowersByIndex: the work followers of a read
// chapter's manga are looked up by manga and then by work, not scanned.
// Whether a follower has the work's primary manga in their library is one
// lookup by user and manga, through the primary key or library_entry_manga,
// which hold both.
func TestReadDownloadsFindWorkFollowersByIndex(t *testing.T) {
	t.Parallel()
	plan := queryPlan(t, openTest(t), readDownloadsQuery, "[1]", "deleteAfterRead", 1)
	for _, step := range []string{
		"SEARCH wm USING INDEX work_member_manga (manga_id=?)",
		"SEARCH wo USING COVERING INDEX work_member_work (user_id=? AND work_id=?)",
	} {
		if !strings.Contains(plan, step) {
			t.Errorf("plan lacks %q: %s", step, plan)
		}
	}
	if !strings.Contains(plan, "SEARCH e USING PRIMARY KEY (user_id=? AND manga_id=?)") &&
		!strings.Contains(plan, "SEARCH e USING COVERING INDEX library_entry_manga (manga_id=? AND user_id=?)") {
		t.Errorf("library entries are not looked up by user and manga: %s", plan)
	}
}

// TestStatsQueryPlans: the library is counted in one pass over the user's
// entries in key order, without a second walk of their chapters or a sort,
// and the period's events are materialized once, so the local sessions
// taken off each imported event are summed once per event rather than at
// every use of its duration. Both walks of the library took half of a
// report over a few thousand manga.
func TestStatsQueryPlans(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	chaptersPlan := queryPlan(t, db, libraryChaptersQuery, 1)
	if strings.Count(chaptersPlan, "SEARCH e USING PRIMARY KEY (user_id=?)") != 1 ||
		strings.Count(chaptersPlan, "SEARCH c ") != 1 ||
		strings.Contains(chaptersPlan, "TEMP B-TREE") ||
		strings.Contains(chaptersPlan, "CORRELATED SCALAR SUBQUERY") {
		t.Errorf("library chapters: %s", chaptersPlan)
	}
	readPlan := queryPlan(t, db, libraryReadQuery, 1)
	if !strings.Contains(readPlan, "SEARCH st USING PRIMARY KEY (user_id=?)") ||
		!strings.Contains(readPlan, "SEARCH c USING INTEGER PRIMARY KEY") ||
		(!strings.Contains(readPlan, "SEARCH e USING PRIMARY KEY (user_id=? AND manga_id=?)") &&
			!strings.Contains(readPlan, "SEARCH e USING COVERING INDEX library_entry_manga")) ||
		strings.Contains(readPlan, "CORRELATED SCALAR SUBQUERY") {
		t.Errorf("library read: %s", readPlan)
	}
	dlPlan := queryPlan(t, db, libraryDownloadedQuery, 1)
	if !strings.Contains(dlPlan, "SEARCH d USING COVERING INDEX download_queue (state=?)") ||
		!strings.Contains(dlPlan, "SEARCH c USING INTEGER PRIMARY KEY") ||
		(!strings.Contains(dlPlan, "SEARCH e USING PRIMARY KEY (user_id=? AND manga_id=?)") &&
			!strings.Contains(dlPlan, "SEARCH e USING COVERING INDEX library_entry_manga")) ||
		strings.Contains(dlPlan, "TEMP B-TREE") ||
		strings.Contains(dlPlan, "CORRELATED SCALAR SUBQUERY") {
		t.Errorf("library downloaded: %s", dlPlan)
	}
	for name, tc := range map[string]struct {
		q    string
		args []any
	}{
		"days":              {readingDaysQuery(""), []any{1, 0, 1 << 62, 0}},
		"days+top manga":    {readingDaysAndRankQuery("", false, 5), []any{1, 0, 1 << 62, 0, 5}},
		"days+top works":    {readingDaysAndRankQuery("", true, 5), []any{1, 0, 1 << 62, 0, 5}},
		"chapter days":      {readingDaysQuery(" AND chapter_id = ?5"), []any{1, 0, 1 << 62, 0, 3}},
		"chapter days+top":  {readingDaysAndRankQuery(" AND chapter_id = ?5", false, 6), []any{1, 0, 1 << 62, 0, 3, 5}},
		"chapter days+work": {readingDaysAndRankQuery(" AND chapter_id = ?5", true, 6), []any{1, 0, 1 << 62, 0, 3, 5}},
	} {
		plan := queryPlan(t, db, tc.q, tc.args...)
		index := "read_event_span (user_id=? AND read_at>? AND read_at<?)"
		if strings.HasPrefix(name, "chapter") {
			index = "read_event_chapter (user_id=? AND chapter_id=? AND read_at>? AND read_at<?)"
		}
		if strings.Count(plan, "MATERIALIZE ev") != 1 || strings.Count(plan, "CORRELATED SCALAR SUBQUERY") != 1 ||
			!strings.Contains(plan, "SEARCH e USING COVERING INDEX "+index) ||
			!strings.Contains(plan, "SEARCH local USING COVERING INDEX read_event_local") {
			t.Errorf("%s: %s", name, plan)
		}
	}
}

type querySpyConnector struct {
	drv         driver.Driver
	dsn         string
	mu          sync.Mutex
	queries     []string
	beforeQuery func(string)
}

func (c *querySpyConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &querySpyConn{Conn: conn, spy: c}, nil
}

func (c *querySpyConnector) Driver() driver.Driver { return c.drv }

func (c *querySpyConnector) record(q string) {
	c.mu.Lock()
	c.queries = append(c.queries, q)
	c.mu.Unlock()
}

func (c *querySpyConnector) reset() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.queries
	c.queries = nil
	return out
}

type querySpyConn struct {
	driver.Conn
	spy *querySpyConnector
}

func (c *querySpyConn) Prepare(query string) (driver.Stmt, error) {
	c.spy.record(query)
	return c.Conn.Prepare(query)
}

func (c *querySpyConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.spy.record(query)
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}

func (c *querySpyConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.spy.record(query)
	if c.spy.beforeQuery != nil {
		c.spy.beforeQuery(query)
	}
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *querySpyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

// TestReadingStatsMaterializesCountedEventsOnce: all-time readingStats
// streams read_event via read_event_chapter without counted_read_event
// (joining chapter by PK only when Top > 0), while windowed readingStats
// evaluates counted_read_event once with chapter PK lookup in ranked;
// both skip manga hydration when StatsQuery.Top <= 0.
func TestReadingStatsMaterializesCountedEventsOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	at := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	if _, err := f.db.RecordReading(ctx, f.alice, []ReadSession{
		{Chapter: f.chapters[0], StartedAt: at, Duration: 5 * time.Minute},
	}); err != nil {
		t.Fatal(err)
	}
	spy := &querySpyConnector{drv: f.db.r.Driver(), dsn: dsn(f.db.path, true)}
	spyDB := sql.OpenDB(spy)
	t.Cleanup(func() { _ = spyDB.Close() })

	since := at.Add(-24 * time.Hour)
	until := at.Add(24 * time.Hour)
	for _, tc := range []struct {
		name        string
		q           StatsQuery
		wantCounted int
		wantHydrate bool
		wantJoinCh  bool
		wantUntil   bool
	}{
		{"all-time-top0", StatsQuery{Top: 0}, 0, false, false, false},
		{"all-time-top10", StatsQuery{Top: 10}, 0, true, true, false},
		{"all-time-top10-work", StatsQuery{Top: 10, GroupByWork: true}, 0, true, true, false},
		{"all-time-until-top0", StatsQuery{Until: until, Top: 0}, 0, false, false, true},
		{"all-time-until-top10", StatsQuery{Until: until, Top: 10}, 0, true, true, true},
		{"window-top0", StatsQuery{Since: since, Top: 0}, 1, false, false, false},
		{"window-top10", StatsQuery{Since: since, Top: 10}, 1, true, true, false},
		{"window-top10-work", StatsQuery{Since: since, Top: 10, GroupByWork: true}, 1, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy.reset()
			tx, err := spyDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			_, err = readingStats(ctx, tx, f.alice, tc.q)
			_ = tx.Rollback()
			if err != nil {
				t.Fatal(err)
			}
			queries := spy.reset()
			counted := 0
			hydrated := false
			allTimeStream := false
			allTimeJoinedChapter := false
			allTimePushedUntil := false
			for _, q := range queries {
				if strings.Contains(q, "counted_read_event") {
					counted++
				}
				if strings.Contains(q, "FROM manga m WHERE m.id IN") {
					hydrated = true
				}
				if strings.Contains(q, "FROM read_event e") && strings.Contains(q, "ORDER BY e.chapter_id, e.read_at, e.imported") {
					allTimeStream = true
					if strings.Contains(q, "CROSS JOIN chapter c ON c.id = e.chapter_id") {
						allTimeJoinedChapter = true
					}
					if strings.Contains(q, "e.read_at < ?2") {
						allTimePushedUntil = true
					}
				}
			}
			if counted != tc.wantCounted {
				t.Fatalf("counted_read_event queries = %d, want %d", counted, tc.wantCounted)
			}
			if hydrated != tc.wantHydrate {
				t.Fatalf("manga hydration = %v, want %v", hydrated, tc.wantHydrate)
			}
			if tc.q.Since.IsZero() {
				if !allTimeStream {
					t.Fatalf("all-time query did not use single-pass read_event stream")
				}
				if allTimeJoinedChapter != tc.wantJoinCh {
					t.Fatalf("all-time chapter join = %v, want %v", allTimeJoinedChapter, tc.wantJoinCh)
				}
				if allTimePushedUntil != tc.wantUntil {
					t.Fatalf("all-time until pushdown = %v, want %v", allTimePushedUntil, tc.wantUntil)
				}
			}
		})
	}
}

// TestReadingStatsQueryPlans: all-time reading stats walks read_event_chapter
// as a covering index without correlated subqueries or chapter_manga_fetched
// scans (joining chapter by PK only when Top > 0), pushes read_at < until down
// only when Until is set, and windowed readingDaysAndRankQuery pre-aggregates
// ev by chapter_id before joining chapter by INTEGER PRIMARY KEY.
func TestReadingStatsQueryPlans(t *testing.T) {
	t.Parallel()
	db := openTest(t)

	for _, tc := range []struct {
		name      string
		withManga bool
		hasUntil  bool
		args      []any
	}{
		{"all-time/top0", false, false, []any{1}},
		{"all-time/top10", true, false, []any{1}},
		{"all-time-until/top0", false, true, []any{1, 2000}},
		{"all-time-until/top10", true, true, []any{1, 2000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := queryPlan(t, db, readingAllTimeQuery("", tc.withManga, tc.hasUntil), tc.args...)
			if !tc.hasUntil {
				if !strings.Contains(plan, "SEARCH e USING COVERING INDEX read_event_chapter (user_id=?)") {
					t.Errorf("plan does not walk read_event_chapter: %s", plan)
				}
				if strings.Contains(plan, "TEMP B-TREE") {
					t.Errorf("plan sorts in temp B-tree: %s", plan)
				}
			} else if !strings.Contains(plan, "COVERING INDEX read_event_") {
				t.Errorf("until plan does not use a read_event covering index: %s", plan)
			}
			if strings.Contains(plan, "CORRELATED SCALAR SUBQUERY") {
				t.Errorf("plan contains correlated scalar subquery: %s", plan)
			}
			if strings.Contains(plan, "chapter_manga_fetched") {
				t.Errorf("plan scans chapter_manga_fetched: %s", plan)
			}
			hasChapterPK := strings.Contains(plan, "SEARCH c USING INTEGER PRIMARY KEY (rowid=?)")
			if hasChapterPK != tc.withManga {
				t.Errorf("plan chapter PK lookup = %v, want %v: %s", hasChapterPK, tc.withManga, plan)
			}
		})
	}

	for _, groupByWork := range []bool{false, true} {
		name := "window/manga"
		if groupByWork {
			name = "window/work"
		}
		t.Run(name, func(t *testing.T) {
			plan := queryPlan(t, db, readingDaysAndRankQuery("", groupByWork, 5), 1, 1000, 2000, 0, 10)
			if strings.Contains(plan, "chapter_manga_fetched") {
				t.Errorf("plan scans chapter_manga_fetched: %s", plan)
			}
			if strings.Contains(plan, "AUTOMATIC COVERING INDEX") {
				t.Errorf("plan builds automatic covering index: %s", plan)
			}
			if !strings.Contains(plan, "SEARCH c USING INTEGER PRIMARY KEY (rowid=?)") {
				t.Errorf("plan does not look up chapter by primary key: %s", plan)
			}
		})
	}
}

// TestMangaAudienceUsesIndex: finding who has a manga in their library
// searches library_entry by manga instead of scanning every user's
// library, which took milliseconds per refreshed manga on a server of a
// few users with a few thousand manga each.
func TestMangaAudienceUsesIndex(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	for name, q := range map[string]string{
		"Followers":            followersQuery,
		"CatalogMangaAudience": catalogMangaAudienceQuery,
		"manga foreign key":    `DELETE FROM manga WHERE id = ?`,
	} {
		plan := queryPlan(t, db, q, `[1]`)
		if strings.Contains(plan, "SCAN library_entry") || !strings.Contains(plan, "library_entry_manga") {
			t.Errorf("%s does not search library_entry by manga: %s", name, plan)
		}
	}
}

// TestReadingPagesQueryPlans: the pages read in a period are counted from
// the events that recorded pages only, not from every event of the period
// looked up in the table, imported ones included; a report on a chapter,
// manga or work still searches by chapter.
func TestReadingPagesQueryPlans(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	for scope, index := range map[string]string{
		"":                     "read_event_pages (user_id=? AND read_at>? AND read_at<?)",
		" AND chapter_id = ?5": "read_event_chapter (user_id=? AND chapter_id=? AND read_at>? AND read_at<?)",
		" AND chapter_id IN (SELECT id FROM chapter WHERE manga_id = ?5)": "read_event_chapter (user_id=? AND chapter_id=? AND read_at>? AND read_at<?)",
	} {
		if plan := queryPlan(t, db, readingPagesQuery(scope), 1, 0, 1<<62, 5, 3); !strings.HasPrefix(plan, "SEARCH read_event USING INDEX "+index) {
			t.Errorf("%q: %s", scope, plan)
		}
	}
	work, args := workChapterScope(2, []any{1, 0, 1 << 62, 5})
	if plan := queryPlan(t, db, readingPagesQuery(work), args...); !strings.HasPrefix(plan, "SEARCH read_event USING INDEX read_event_chapter ") {
		t.Errorf("work: %s", plan)
	}
}

// TestSummaryQueryPlans: wide summary queries split chapter, state, download,
// and last-read-chapter aggregations into independent CTEs (using covering
// indexes chapter_manga_live, download_queue, and chapter_state_history, plus
// a guarded chapter_manga_live lookup for first-unread without temp B-tree
// sorting), while narrow explicit-ID queries walk target chapters and look up
// downloads by INTEGER PRIMARY KEY.
func TestSummaryQueryPlans(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	wideCases := []struct {
		name string
		q    string
		args []any
	}{
		{"LibraryItems", libraryItemsQuery, []any{1, model.LocalSourceKey}},
		{"LibraryWorks", libraryWorksQuery, []any{1}},
		{"LibraryItemsByIDs", libraryItemsByIDsQuery, []any{1, model.LocalSourceKey, `[1,2]`}},
		{"MangaSummaries", mangaSummariesQuery, []any{1, `[1,2]`}},
	}
	for _, tc := range wideCases {
		plan := queryPlan(t, db, tc.q, tc.args...)
		t.Logf("%s: %s", tc.name, plan)
		for _, want := range []string{
			"MATERIALIZE ch_agg",
			"SEARCH c USING COVERING INDEX chapter_manga_live (manga_id=?)",
			"MATERIALIZE st_agg",
			"SEARCH s USING PRIMARY KEY (user_id=?)",
			"MATERIALIZE dl_agg",
			"SEARCH d USING COVERING INDEX download_queue (state=?)",
			"MATERIALIZE lc_pick",
			"SEARCH s USING COVERING INDEX chapter_state_history (user_id=? AND last_read_at=?)",
			"SEARCH lc USING INTEGER PRIMARY KEY",
			"SEARCH fu USING INTEGER PRIMARY KEY",
			"SEARCH c3 USING COVERING INDEX chapter_manga_live (manga_id=?)",
		} {
			if !strings.Contains(plan, want) {
				t.Errorf("%s: plan missing %q: %s", tc.name, want, plan)
			}
		}
		if strings.Contains(plan, "MATERIALIZE chapter_agg") {
			t.Errorf("%s: wide query still uses monolithic chapter_agg: %s", tc.name, plan)
		}
		// ch_agg must stream in manga_id order without a TEMP B-TREE.
		if chStart := strings.Index(plan, "MATERIALIZE ch_agg"); chStart != -1 {
			if stStart := strings.Index(plan[chStart:], "MATERIALIZE st_agg"); stStart != -1 {
				chPlan := plan[chStart : chStart+stStart]
				if strings.Contains(chPlan, "TEMP B-TREE") {
					t.Errorf("%s: ch_agg uses TEMP B-TREE: %s", tc.name, chPlan)
				}
			}
		}
		// Guarded fu subquery must read chapter_manga_live in order without a TEMP B-TREE.
		if fuStart := strings.Index(plan, "SEARCH c3 USING COVERING INDEX chapter_manga_live"); fuStart != -1 {
			if fsStart := strings.Index(plan[fuStart:], "SEARCH fs USING PRIMARY KEY"); fsStart != -1 {
				fuPlan := plan[fuStart : fuStart+fsStart]
				if strings.Contains(fuPlan, "TEMP B-TREE") {
					t.Errorf("%s: fu subquery uses TEMP B-TREE: %s", tc.name, fuPlan)
				}
			}
		}
	}

	narrowCases := []struct {
		name string
		q    string
		args []any
	}{
		{"LibraryItemsByIDsNarrow", libraryItemsByIDsNarrowQuery, []any{1, model.LocalSourceKey, `[1,2]`}},
		{"MangaSummariesNarrow", mangaSummariesNarrowQuery, []any{1, `[1,2]`}},
	}
	for _, tc := range narrowCases {
		plan := queryPlan(t, db, tc.q, tc.args...)
		t.Logf("%s: %s", tc.name, plan)
		if strings.Contains(plan, "download_queue") || !strings.Contains(plan, "SEARCH d USING INTEGER PRIMARY KEY") {
			t.Errorf("%s: narrow query does not look up downloads by chapter primary key: %s", tc.name, plan)
		}
		if !strings.Contains(plan, "MATERIALIZE chapter_agg") ||
			!strings.Contains(plan, "SEARCH lc USING INTEGER PRIMARY KEY") ||
			!strings.Contains(plan, "SEARCH fu USING INTEGER PRIMARY KEY") ||
			!strings.Contains(plan, "SEARCH c3 USING COVERING INDEX chapter_manga_live (manga_id=?)") {
			t.Errorf("%s: unexpected narrow query plan: %s", tc.name, plan)
		}
	}
}

// TestUpdatesReadOnlyThePage: a page of updates takes each manga's latest
// update from the index and then reads only the chapters between the page's
// bounds. Reading and sorting every update of the library took hundreds of
// milliseconds per page.
func TestUpdatesReadOnlyThePage(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	for name, tc := range map[string]struct {
		after UpdateCursor
		index string
	}{
		"first page": {UpdateCursor{}, "SEARCH c USING INDEX chapter_manga_fetched (manga_id=? AND fetched_at>?)"},
		"next page":  {UpdateCursor{FetchedAt: time.UnixMilli(1000), Chapter: 1}, "SEARCH c USING INDEX chapter_manga_fetched (manga_id=? AND fetched_at>? AND fetched_at<?)"},
	} {
		for _, excludeSource := range []model.SourceID{0, 7} {
			q, args := updatesQuery(1, tc.after, 50, excludeSource)
			plan := queryPlan(t, db, q, args...)
			// Once for the latest update of each manga, once for the page.
			if strings.Count(plan, tc.index) != 2 || strings.Contains(plan, "SCAN c") {
				t.Errorf("%s (exclude=%d): %s", name, excludeSource, plan)
			}
			latest, _, ok := strings.Cut(plan, "MATERIALIZE oldest")
			if !ok || strings.Contains(latest, "TEMP B-TREE") {
				t.Errorf("%s (exclude=%d) sorts to find the latest updates: %s", name, excludeSource, plan)
			}
		}
	}
}

// TestShelfMembersReadWorksOnce: expanding the library into works and their
// members reads the user's works once, not again for every card, which took
// half a second in a library of a few thousand works before any shelf rule
// was evaluated.
func TestShelfMembersReadWorksOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	spy := &querySpyConnector{drv: f.db.r.Driver(), dsn: dsn(f.db.path, true)}
	spyDB := sql.OpenDB(spy)
	t.Cleanup(func() { _ = spyDB.Close() })
	tx, err := spyDB.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if facts, err := loadShelfFacts(t.Context(), tx, f.alice); err != nil || len(facts) == 0 {
		t.Fatalf("facts = %+v, %v", facts, err)
	}
	checked := 0
	for _, q := range spy.reset() {
		if !strings.HasPrefix(q, shelfMembers) {
			continue
		}
		checked++
		if plan := queryPlan(t, f.db, q, f.alice); strings.Contains(plan, "(user_id=?) LEFT-JOIN") {
			t.Errorf("reads every work of the user for each card: %s", plan)
		}
	}
	if checked < 4 {
		t.Fatalf("checked %d queries, want the facts, categories, overrides and chapters", checked)
	}
}

// TestLocalComicBatchQueryPlans verifies that MangaByIDs and
// SourceActiveCatalog use the existing primary/unique indexes without scanning
// manga or chapter, touching download, or joining chapter via json_each.
func TestLocalComicBatchQueryPlans(t *testing.T) {
	t.Parallel()
	db := openTest(t)

	plan := queryPlan(t, db, mangaByIDsQuery, `[1,2]`)
	t.Logf("mangaByIDsQuery: %s", plan)
	if !strings.Contains(plan, "SEARCH m USING INTEGER PRIMARY KEY") || strings.Contains(plan, "SCAN m") || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("mangaByIDsQuery does not use primary key lookup: %s", plan)
	}

	plan = queryPlan(t, db, sourceMangaURLsQuery, 1)
	t.Logf("sourceMangaURLsQuery: %s", plan)
	if !strings.Contains(plan, "SEARCH m USING COVERING INDEX sqlite_autoindex_manga_1 (source_id=?)") || strings.Contains(plan, "SCAN m") || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("sourceMangaURLsQuery does not use manga(source_id, url) covering index: %s", plan)
	}

	plan = queryPlan(t, db, sourceActiveChapterURLsQuery, 1)
	t.Logf("sourceActiveChapterURLsQuery: %s", plan)
	usesChapterMangaIndex := strings.Contains(plan, "SEARCH c USING INDEX sqlite_autoindex_chapter_1 (manga_id=?)") ||
		strings.Contains(plan, "SEARCH c USING INDEX chapter_manga_fetched (manga_id=?)") ||
		strings.Contains(plan, "SEARCH c USING INDEX chapter_manga_live (manga_id=?)")
	if !strings.Contains(plan, "SEARCH m USING COVERING INDEX sqlite_autoindex_manga_1 (source_id=?)") ||
		!usesChapterMangaIndex ||
		strings.Contains(plan, "SCAN c") || strings.Contains(plan, "download") || strings.Contains(plan, "json_each") || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("sourceActiveChapterURLsQuery does not use manga(source_id, url) and chapter(manga_id, ...) indexes: %s", plan)
	}
}

func TestCompletedDownloadPageUsesCursorIndex(t *testing.T) {
	t.Parallel()
	db := openTest(t)
	for _, cursor := range []DownloadCursor{{}, {At: time.UnixMilli(1), Chapter: 2}} {
		for _, exclude := range []model.SourceID{0, 1} {
			q, args := completedDownloadPage(cursor, 200, exclude)
			plan := queryPlan(t, db, q, args...)
			if !strings.Contains(plan, "USING INDEX download_completed") || strings.Contains(plan, "TEMP B-TREE") {
				t.Errorf("page should already be in index order: %s", plan)
			}
			if cursor.Chapter != 0 && !strings.Contains(plan, "SEARCH d USING INDEX download_completed") {
				t.Errorf("later pages must seek to the cursor: %s", plan)
			}
		}
	}
}
