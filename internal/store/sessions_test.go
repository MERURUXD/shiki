package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestReadingSessionsUpgrade(t *testing.T) {
	t.Parallel()
	db := upgradeFrom(t, 25,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'fictional', 'user', 0)`,
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'fake', 'plugin', 'Fake')`,
		`INSERT INTO manga (id, source_id, url, title, created_at) VALUES (1, 1, '/m', 'M', 0)`,
		`INSERT INTO chapter (id, manga_id, url, name, fetched_at) VALUES (1, 1, '/c', 'C', 0)`,
		`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported)
			VALUES (1, 1, 3000, 200, 0), (1, 1, 4000, 800, 1)`,
	)
	legacy := ReadSession{Chapter: 1, StartedAt: fromMillis(3000), Duration: 200 * time.Millisecond}
	wantReadingEntries(t, db, 1, ReadingEntry{ReadSession: legacy, Manga: 1, Source: 1})
	var nullDetails bool
	if err := db.r.QueryRowContext(t.Context(), `SELECT session_id IS NULL AND ended_at IS NULL
		AND completed_at IS NULL AND page_count IS NULL AND pages IS NULL
		FROM read_event WHERE imported = 0`).Scan(&nullDetails); err != nil || !nullDetails {
		t.Fatalf("legacy details are not NULL: %v", err)
	}

	report := legacy
	report.SessionID = "upgraded-session"
	report.Pages = []PageRange{}
	recordTestReading(t, db, 1, report)
	want := ReadingEntry{ReadSession: report, Manga: 1, Source: 1}
	wantReadingEntries(t, db, 1, want)
	stats, err := db.Stats(t.Context(), 1, StatsQuery{})
	if err != nil || stats.Duration != 800*time.Millisecond {
		t.Fatalf("stats after legacy promotion = %+v, %v, want 800ms including remaining imported time", stats, err)
	}

	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if err := db.Snapshot(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	wantReadingEntries(t, openAt(t, snapshot), 1, want)
	if _, err := db.ClearHistory(t.Context(), 1, HistoryClear{Chapters: []model.ChapterID{1}}); err != nil {
		t.Fatal(err)
	}
	wantReadingEntries(t, db, 1)
}

func TestReadingSessionReplay(t *testing.T) {
	t.Parallel()
	start := fromMillis(100_000)
	for _, reverse := range []bool{false, true} {
		name := "old-first"
		if reverse {
			name = "new-first"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			chapter := f.chapters[0]
			legacy := ReadSession{Chapter: chapter, StartedAt: start, Duration: 20 * time.Second}
			recordTestReading(t, f.db, f.alice, legacy)
			old := ReadSession{Chapter: chapter, StartedAt: start, SessionID: "same",
				Duration: 6 * time.Second, EndedAt: start.Add(10 * time.Second), CompletedAt: start.Add(7 * time.Second),
				Pages: []PageRange{{7, 8}, {1, 3}}}
			newer := ReadSession{Chapter: chapter, StartedAt: start, SessionID: "same",
				Duration: 9 * time.Second, EndedAt: start.Add(12 * time.Second), CompletedAt: start.Add(8 * time.Second),
				PageCount: 10, Pages: []PageRange{{3, 7}, {0, 2}, {9, 10}}}
			reports := []ReadSession{old, newer}
			if reverse {
				slices.Reverse(reports)
			}
			recordTestReading(t, f.db, f.alice, reports...)
			// A legacy retry extends only to the known elapsed window.
			recordTestReading(t, f.db, f.alice, legacy)
			want := newer
			want.Duration = 12 * time.Second
			want.CompletedAt = old.CompletedAt
			want.Pages = []PageRange{{0, 8}, {9, 10}}
			wantReadingEntries(t, f.db, f.alice, ReadingEntry{ReadSession: want, Manga: f.manga, Source: f.source})

			another := ReadSession{Chapter: chapter, StartedAt: start, SessionID: "another", Pages: []PageRange{}}
			recordTestReading(t, f.db, f.alice, another, legacy)
			wantReadingEntries(t, f.db, f.alice,
				ReadingEntry{ReadSession: another, Manga: f.manga, Source: f.source}, ReadingEntry{ReadSession: want, Manga: f.manga, Source: f.source})

			bob := another
			bob.Chapter = f.chapters[1]
			bob.Pages = nil
			recordTestReading(t, f.db, f.bob, bob)
			wantReadingEntries(t, f.db, f.bob, ReadingEntry{ReadSession: bob, Manga: f.manga, Source: f.source})
		})
	}
}

func TestReadingSessionLateEndBoundsLegacyDuration(t *testing.T) {
	t.Parallel()
	for _, order := range []struct {
		name string
		seq  [3]int
	}{
		{"legacy first", [3]int{0, 1, 2}},
		{"legacy after checkpoint", [3]int{1, 0, 2}},
		{"legacy after end", [3]int{1, 2, 0}},
	} {
		t.Run(order.name, func(t *testing.T) {
			f := newFixture(t)
			start := fromMillis(100_000)
			legacy := ReadSession{Chapter: f.chapters[0], StartedAt: start, Duration: 2 * time.Minute}
			checkpoint := ReadSession{Chapter: legacy.Chapter, StartedAt: start, SessionID: "identify", Duration: 30 * time.Second}
			ended := checkpoint
			ended.Duration, ended.EndedAt = time.Minute, start.Add(time.Minute)
			reports := []ReadSession{legacy, checkpoint, ended}
			for _, i := range order.seq {
				recordTestReading(t, f.db, f.alice, reports[i])
			}
			wantReadingEntries(t, f.db, f.alice, ReadingEntry{ReadSession: ended, Manga: f.manga, Source: f.source})

			later := ended
			later.EndedAt = start.Add(90 * time.Second)
			recordTestReading(t, f.db, f.alice, later)
			later.Duration = 90 * time.Second
			wantReadingEntries(t, f.db, f.alice, ReadingEntry{ReadSession: later, Manga: f.manga, Source: f.source})
		})
	}
}

func TestReadingSessionConflictsRollback(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	start := fromMillis(100_000)
	existing := ReadSession{Chapter: f.chapters[0], StartedAt: start, SessionID: "existing",
		Duration: time.Second, PageCount: 10, EndedAt: start.Add(3 * time.Second), Pages: []PageRange{{0, 2}}}
	recordTestReading(t, f.db, f.alice, existing)
	for _, c := range []struct {
		name   string
		change func(*ReadSession)
	}{
		{"started", func(s *ReadSession) { s.StartedAt = start.Add(time.Millisecond) }},
		{"chapter", func(s *ReadSession) { s.Chapter = f.chapters[1] }},
		{"invalid chapter", func(s *ReadSession) { s.Chapter = 0 }},
		{"snapshot changed", func(s *ReadSession) { s.PageCount = 20 }},
		{"pages exceed prior snapshot", func(s *ReadSession) { s.Pages = []PageRange{{9, 11}} }},
		{"completion after prior end", func(s *ReadSession) { s.CompletedAt = start.Add(4 * time.Second) }},
		{"duration exceeds prior end", func(s *ReadSession) { s.Duration = 4 * time.Second }},
	} {
		t.Run(c.name, func(t *testing.T) {
			bad := ReadSession{Chapter: existing.Chapter, StartedAt: start, SessionID: existing.SessionID}
			c.change(&bad)
			insert := ReadSession{Chapter: existing.Chapter, StartedAt: start, SessionID: "rolled-back"}
			if _, err := f.db.RecordReading(t.Context(), f.alice, []ReadSession{insert, bad}); !errors.Is(err, model.ErrConflict) {
				t.Fatalf("RecordReading = %v, want ErrConflict", err)
			}
			wantReadingEntries(t, f.db, f.alice, ReadingEntry{ReadSession: existing, Manga: f.manga, Source: f.source})
		})
	}

	unbounded := ReadSession{Chapter: existing.Chapter, StartedAt: start, SessionID: "pages", Pages: []PageRange{{11, 12}}}
	recordTestReading(t, f.db, f.alice, unbounded)
	snapshot := unbounded
	snapshot.Pages, snapshot.PageCount = nil, 10
	if _, err := f.db.RecordReading(t.Context(), f.alice, []ReadSession{snapshot}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("RecordReading with late incompatible snapshot = %v, want ErrConflict", err)
	}
	wantReadingEntries(t, f.db, f.alice,
		ReadingEntry{ReadSession: unbounded, Manga: f.manga, Source: f.source}, ReadingEntry{ReadSession: existing, Manga: f.manga, Source: f.source})
}

func TestReadingSessionsKeysetAndFilters(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	start := fromMillis(100_000)
	chapter := f.chapters[0]
	older := ReadSession{Chapter: chapter, StartedAt: start.Add(-time.Millisecond)}
	x := ReadSession{Chapter: chapter, StartedAt: start, SessionID: "x"}
	y := ReadSession{Chapter: chapter, StartedAt: start, SessionID: "y"}
	other := ReadSession{Chapter: f.chapters[1], StartedAt: start, SessionID: "other"}
	end := ReadSession{Chapter: chapter, StartedAt: start.Add(time.Millisecond), SessionID: "end"}
	recordTestReading(t, f.db, f.alice, older, x, y, other, end)
	recordTestReading(t, f.db, f.bob, x)
	missing := ReadSession{Chapter: 9999, StartedAt: start, SessionID: "missing"}
	if skipped, err := f.db.RecordReading(t.Context(), f.alice, []ReadSession{missing}); skipped != 1 || err != nil {
		t.Fatalf("RecordReading for missing chapter = %d, %v", skipped, err)
	}
	q := ReadingQuery{Since: start, Until: end.StartedAt, Manga: f.manga, Chapter: chapter, Limit: 1}
	entries, next, err := f.db.ReadingSessions(t.Context(), f.alice, q)
	if err != nil || !slices.EqualFunc(entries, []ReadingEntry{{ReadSession: y, Manga: f.manga, Source: f.source}}, sameReadingEntry) ||
		!next.StartedAt.Equal(start) || next.ID <= 0 {
		t.Fatalf("first page = %+v, %+v, %v", entries, next, err)
	}
	q.Before = next
	entries, next, err = f.db.ReadingSessions(t.Context(), f.alice, q)
	if err != nil || !slices.EqualFunc(entries, []ReadingEntry{{ReadSession: x, Manga: f.manga, Source: f.source}}, sameReadingEntry) ||
		next != (ReadingCursor{}) {
		t.Fatalf("second page = %+v, %+v, %v", entries, next, err)
	}
	q.Manga, q.Before = f.manga+1, ReadingCursor{}
	entries, next, err = f.db.ReadingSessions(t.Context(), f.alice, q)
	if err != nil || len(entries) != 0 || next != (ReadingCursor{}) {
		t.Fatalf("page for other manga = %+v, %+v, %v", entries, next, err)
	}
}

func TestReadingSessionsCatalogMerge(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	from, to := f.chapters[0], f.chapters[1]
	start := fromMillis(100_000)
	moving := ReadSession{Chapter: from, StartedAt: start, SessionID: "moving", Duration: time.Second,
		EndedAt: start.Add(3 * time.Second), CompletedAt: start.Add(2 * time.Second),
		PageCount: 4, Pages: []PageRange{{0, 2}}}
	legacy := ReadSession{Chapter: to, StartedAt: start, Duration: 9 * time.Second}
	later := start.Add(time.Second)
	left := ReadSession{Chapter: from, StartedAt: later, SessionID: "left", Pages: []PageRange{}}
	right := ReadSession{Chapter: to, StartedAt: later, SessionID: "right", PageCount: 4}
	recordTestReading(t, f.db, f.alice, moving, legacy, left, right)

	if err := f.db.tx(t.Context(), func(tx *sql.Tx) error {
		if err := mergeChapter(t.Context(), tx, int64(from), int64(to)); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `DELETE FROM chapter WHERE id = ?`, from)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	retry := moving
	retry.Pages = []PageRange{{2, 4}}
	recordTestReading(t, f.db, f.alice, retry)
	retry.Chapter = to
	recordTestReading(t, f.db, f.alice, retry)
	left.Chapter, moving.Chapter = to, to
	moving.Duration, moving.Pages = 3*time.Second, []PageRange{{0, 4}}
	want := []ReadingEntry{
		{ReadSession: right, Manga: f.manga, Source: f.source}, {ReadSession: left, Manga: f.manga, Source: f.source},
		{ReadSession: moving, Manga: f.manga, Source: f.source},
	}
	wantReadingEntries(t, f.db, f.alice, want...)

	retry.EndedAt = start.Add(5 * time.Second)
	recordTestReading(t, f.db, f.alice, retry)
	want[2].Duration, want[2].EndedAt = 5*time.Second, retry.EndedAt
	wantReadingEntries(t, f.db, f.alice, want...)
}

func TestReadingSessionsMigrateManga(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	old, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/1", Name: "第1话", Number: 1, Scanlator: "A"},
		{URL: "fiction/1b", Name: "第1话", Number: 1, Scanlator: "B"},
		{URL: "fiction/2", Name: "第2话", Number: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	src, err := f.db.UpsertSource(ctx, model.Source{Key: "other", Kind: model.SourcePlugin, Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	manga, err := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/fiction", Title: "Fiction"}})
	if err != nil {
		t.Fatal(err)
	}
	dest := manga[0].ID
	ch, err := f.db.SyncChapters(ctx, dest, []model.ChapterInfo{{URL: "/1", Name: "Chapter 1", Number: 1}})
	if err != nil {
		t.Fatal(err)
	}
	from, other, to := old.IDs[0], old.IDs[1], ch.IDs[0]
	start := fromMillis(100_000)
	legacy := ReadSession{Chapter: from, StartedAt: start, Duration: 3 * time.Second}
	identified := ReadSession{Chapter: to, StartedAt: start, SessionID: "dest", Duration: time.Second,
		CompletedAt: start.Add(2 * time.Second), Pages: []PageRange{{0, 2}}}
	tie := start.Add(time.Second)
	left := ReadSession{Chapter: from, StartedAt: tie, SessionID: "left"}
	right := ReadSession{Chapter: other, StartedAt: tie, SessionID: "right"}
	ambiguous := ReadSession{Chapter: to, StartedAt: tie, Duration: 2 * time.Second}
	pending := ReadSession{Chapter: from, StartedAt: tie.Add(time.Second), Duration: time.Second}
	pendingOther := pending
	pendingOther.Chapter = other
	recordTestReading(t, f.db, f.alice, legacy, identified, left, right, ambiguous, pending, pendingOther)
	recordTestReading(t, f.db, f.bob, legacy)
	left.Chapter, right.Chapter = to, to
	wantPending := pending
	wantPending.Chapter = to
	want := []ReadingEntry{
		{ReadSession: wantPending, Manga: dest, Source: src}, {ReadSession: ambiguous, Manga: dest, Source: src}, {ReadSession: right, Manga: dest, Source: src},
		{ReadSession: left, Manga: dest, Source: src}, {ReadSession: identified, Manga: dest, Source: src},
	}
	want[4].Duration = legacy.Duration
	for range 2 {
		if _, err := f.db.MigrateManga(ctx, f.alice, f.manga, dest, true); err != nil {
			t.Fatal(err)
		}
		wantReadingEntries(t, f.db, f.alice, want...)
		wantReadingEntries(t, f.db, f.bob, ReadingEntry{ReadSession: legacy, Manga: f.manga, Source: f.source})
	}

	// Old chapter IDs still identify the moved session when offline
	// devices send a new ID or continue reporting in the old format.
	pending.SessionID, pending.Duration = "promoted-after-move", 2*time.Second
	pendingOther.Duration = 3 * time.Second
	legacy.Duration = 4 * time.Second
	recordTestReading(t, f.db, f.alice, pending, pendingOther, legacy)
	want[0].SessionID, want[0].Duration = pending.SessionID, pendingOther.Duration
	want[4].Duration = legacy.Duration
	wantReadingEntries(t, f.db, f.alice, want...)
}

func recordTestReading(t *testing.T, db *DB, uid model.UserID, reports ...ReadSession) {
	t.Helper()
	if skipped, err := db.RecordReading(t.Context(), uid, reports); err != nil || skipped != 0 {
		t.Fatalf("RecordReading = %d, %v", skipped, err)
	}
}

func wantReadingEntries(t *testing.T, db *DB, uid model.UserID, want ...ReadingEntry) {
	t.Helper()
	entries, next, err := db.ReadingSessions(t.Context(), uid, ReadingQuery{Limit: 10})
	if err != nil || next != (ReadingCursor{}) || !slices.EqualFunc(entries, want, sameReadingEntry) {
		t.Fatalf("ReadingSessions = %+v, %+v, %v; want %+v", entries, next, err, want)
	}
}

func sameReadingEntry(a, b ReadingEntry) bool {
	return reflect.DeepEqual(a, b)
}

func TestReadingSessionsExcludeSourcePagination(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	localSrc, err := f.db.UpsertSource(ctx, model.Source{Key: model.LocalSourceKey, Kind: model.SourcePlugin, Name: "Local"})
	if err != nil {
		t.Fatal(err)
	}
	localBooks, err := f.db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{{URL: "/local/book", Title: "Local Book"}})
	if err != nil {
		t.Fatal(err)
	}
	localChs, err := f.db.SyncChapters(ctx, localBooks[0].ID, []model.ChapterInfo{{URL: "/local/book/1", Name: "Ch 1"}})
	if err != nil {
		t.Fatal(err)
	}

	recordTestReading(t, f.db, f.alice,
		ReadSession{Chapter: f.chapters[0], SessionID: "r1", StartedAt: fromMillis(1000), Duration: time.Second},
		ReadSession{Chapter: localChs.IDs[0], SessionID: "l1", StartedAt: fromMillis(2000), Duration: time.Second},
		ReadSession{Chapter: f.chapters[1], SessionID: "r2", StartedAt: fromMillis(3000), Duration: time.Second},
		ReadSession{Chapter: localChs.IDs[0], SessionID: "l2", StartedAt: fromMillis(4000), Duration: time.Second},
	)

	var gotIDs []string
	var cur ReadingCursor
	for range 5 {
		entries, next, err := f.db.ReadingSessions(ctx, f.alice, ReadingQuery{
			Limit:         1,
			Before:        cur,
			ExcludeSource: localSrc,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Source == localSrc {
				t.Fatalf("ReadingSessions leaked excluded source entry: %+v", e)
			}
			gotIDs = append(gotIDs, e.SessionID)
		}
		if next == (ReadingCursor{}) {
			break
		}
		cur = next
	}
	if !slices.Equal(gotIDs, []string{"r2", "r1"}) {
		t.Fatalf("paginated ExcludeSource session IDs = %v, want [r2 r1]", gotIDs)
	}

	// ExcludeSource == 0 returns all 4 sessions.
	all, _, err := f.db.ReadingSessions(ctx, f.alice, ReadingQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Fatalf("ReadingSessions(ExcludeSource=0) len = %d, want 4", len(all))
	}
}
