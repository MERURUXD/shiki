package store

import (
	"database/sql"
	"testing"
	"time"
)

// TestMigrationClearsOutOfRangeReadAt: a reading time stored before such
// times were refused becomes unknown, so it no longer stays the last read.
// Everything else about the chapter's state, and the reading events, stay.
func TestMigrationClearsOutOfRangeReadAt(t *testing.T) {
	t.Parallel()
	before := time.Now().UnixMilli()
	db := upgradeFrom(t, 29,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'alice', 'user', 0)`,
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'fiction', 'plugin', 'Fiction')`,
		`INSERT INTO manga (id, source_id, url, title, created_at) VALUES (1, 1, '/a', 'A', 0)`,
		`INSERT INTO chapter (id, manga_id, url, name, fetched_at) VALUES
			(1, 1, '/1', '1', 0), (2, 1, '/2', '2', 0), (3, 1, '/3', '3', 0), (4, 1, '/4', '4', 0), (5, 1, '/5', '5', 0)`,
		`INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at) VALUES
			(1, 1, 1, 1, 7, 253402300800000, 100),
			(1, 2, 0, 0, 3, -62167219200001, 100),
			(1, 3, 1, 0, 0, 253402300799999, 100),
			(1, 4, 1, 0, 0, 1700000000000, 100),
			(1, 5, 1, 0, 0, NULL, 100)`,
		`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES (1, 1, 253402300800000, 9000, 1)`,
	)
	type state struct {
		read, bookmarked bool
		page             int
		readAt           sql.NullInt64
		updated          int64
	}
	ms := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	want := map[int]state{
		1: {true, true, 7, sql.NullInt64{}, 0},
		2: {false, false, 3, sql.NullInt64{}, 0},
		3: {true, false, 0, ms(253402300799999), 100},
		4: {true, false, 0, ms(1700000000000), 100},
		5: {true, false, 0, sql.NullInt64{}, 100},
	}
	rows, err := db.r.Query(`SELECT chapter_id, read, bookmarked, last_page, last_read_at, updated_at FROM chapter_state ORDER BY chapter_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id int
		var got state
		if err := rows.Scan(&id, &got.read, &got.bookmarked, &got.page, &got.readAt, &got.updated); err != nil {
			t.Fatal(err)
		}
		n++
		w := want[id]
		if w.updated == 0 && got.updated >= before {
			w.updated = got.updated // cleared rows move updated_at to the migration's time
		}
		if got != w {
			t.Errorf("chapter %d state = %+v, want %+v", id, got, w)
		}
	}
	if err := rows.Err(); err != nil || n != len(want) {
		t.Fatalf("read %d states, %v", n, err)
	}
	var readAt, duration int64
	if err := db.r.QueryRow(`SELECT read_at, duration_ms FROM read_event`).Scan(&readAt, &duration); err != nil ||
		readAt != 253402300800000 || duration != 9000 {
		t.Fatalf("read event = %d, %d, %v; want it unchanged", readAt, duration, err)
	}

	ctx := t.Context()
	for _, tc := range []struct {
		name     string
		q        StatsQuery
		wantDays int
	}{
		{"utc0 manga", StatsQuery{Top: 5}, 2},
		{"utc+8 work", StatsQuery{Top: 5, Offset: 8 * time.Hour, GroupByWork: true}, 1},
	} {
		s, err := db.Stats(ctx, 1, tc.q)
		if err != nil {
			t.Fatalf("Stats(%s) after migration 0030: %v", tc.name, err)
		}
		if s.Duration != 9*time.Second || s.Sessions != 1 || s.ChaptersRead != 2 {
			t.Fatalf("Stats(%s) totals = %+v, want duration=9s sessions=1 chaptersRead=2", tc.name, s)
		}
		if len(s.Days) != tc.wantDays {
			t.Fatalf("Stats(%s) days = %+v, want %d valid days", tc.name, s.Days, tc.wantDays)
		}
		for _, d := range s.Days {
			if d.Date == "" {
				t.Fatalf("Stats(%s) produced empty day bucket: %+v", tc.name, s.Days)
			}
		}
	}
}
