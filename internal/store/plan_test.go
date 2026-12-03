package store

import (
	"context"
	"strings"
	"testing"
)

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
