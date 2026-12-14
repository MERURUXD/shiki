package store

import (
	"context"
	"strings"
	"testing"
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
	plan := queryPlan(t, openTest(t), chapterReferencedQuery, 1)
	for _, table := range []string{"chapter_state", "read_event", "user_meta", "download"} {
		if !strings.Contains(plan, "SEARCH "+table+" ") {
			t.Errorf("%s is not searched by index: %s", table, plan)
		}
	}
}

// TestChapterReadEventsUseIndex: a chapter's reading events are found by
// index whether or not the lookup filters on imported. Without one, an
// export scans the user's whole history for every chapter it writes.
func TestChapterReadEventsUseIndex(t *testing.T) {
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
	db := openTest(t)
	plan := queryPlan(t, db, `SELECT sum(duration_ms) FROM counted_read_event
		WHERE user_id = ?1 AND read_at >= ?2 AND read_at < ?3`, 1, 0, 1<<62)
	if !strings.Contains(plan, "COVERING INDEX read_event_span (user_id=? AND read_at>? AND read_at<?)") ||
		strings.Contains(plan, "SEARCH local USING INDEX") {
		t.Errorf("period sum visits event rows: %s", plan)
	}
	plan = queryPlan(t, db, exportStatesQuery, 1, 2)
	if strings.Contains(plan, "read_event_span") || strings.Contains(plan, "USING INDEX read_event") {
		t.Errorf("export reads a chapter's events through the wrong index: %s", plan)
	}
}

// TestWALSizeLimit: the writer cuts a WAL that a long read let grow back to
// walSizeLimit when it starts over, instead of keeping the peak on disk.
func TestWALSizeLimit(t *testing.T) {
	db := openTest(t)
	var limit int64
	if err := db.w.QueryRowContext(context.Background(), `PRAGMA journal_size_limit`).Scan(&limit); err != nil || limit != walSizeLimit {
		t.Fatalf("journal_size_limit = %d, %v", limit, err)
	}
}
