package store

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestReadingStats(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	c1, c2 := f.chapters[0], f.chapters[1]
	late := time.Date(2026, 11, 29, 23, 30, 0, 0, time.UTC)
	sessions := []ReadSession{
		{Chapter: c1, StartedAt: late, Duration: 10 * time.Minute},
		{Chapter: c1, StartedAt: late, Duration: 15 * time.Minute}, // the same session, grown
		{Chapter: c2, StartedAt: late.Add(time.Hour), Duration: 5 * time.Minute},
		{Chapter: 999, StartedAt: late, Duration: time.Minute},
	}
	if skipped, err := f.db.RecordReading(ctx, f.alice, sessions); err != nil || skipped != 1 {
		t.Fatalf("record = %d, %v", skipped, err)
	}
	// Sent again after a lost reply: nothing doubles or shrinks.
	if _, err := f.db.RecordReading(ctx, f.alice, sessions[:1]); err != nil {
		t.Fatal(err)
	}
	f.db.RecordReading(ctx, f.bob, []ReadSession{{Chapter: c1, StartedAt: late, Duration: time.Minute}})
	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c1}, StatePatch{Read: ptr(true), ReadAt: late.Add(10 * time.Minute)})

	s, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 5})
	if err != nil {
		t.Fatal(err)
	}
	if s.Duration != 20*time.Minute || s.Sessions != 2 || s.ChaptersRead != 1 {
		t.Fatalf("totals = %+v", s)
	}
	oneSession := ReadingActivity{ReportedSessions: 1}
	if len(s.Days) != 2 || s.Days[0] != (DayStats{Date: "2026-11-29", Duration: 15 * time.Minute, ChaptersRead: 1, Reading: oneSession}) ||
		s.Days[1] != (DayStats{Date: "2026-11-30", Duration: 5 * time.Minute, Reading: oneSession}) {
		t.Fatalf("days = %+v", s.Days)
	}
	if s.Library != (LibraryStats{Manga: 1, Chapters: 2, Read: 1}) {
		t.Fatalf("library = %+v", s.Library)
	}
	if len(s.TopManga) != 1 || s.TopManga[0].Manga.ID != f.manga || s.TopManga[0].Duration != 20*time.Minute {
		t.Fatalf("top = %+v", s.TopManga)
	}

	// At UTC+8 both sessions fall on the same day.
	s, _ = f.db.Stats(ctx, f.alice, StatsQuery{Offset: 8 * time.Hour})
	if len(s.Days) != 1 || s.Days[0].Date != "2026-11-30" || s.Days[0].Duration != 20*time.Minute {
		t.Fatalf("days at +8 = %+v", s.Days)
	}
	s, _ = f.db.Stats(ctx, f.alice, StatsQuery{Since: late.Add(30 * time.Minute)})
	if s.Duration != 5*time.Minute || s.ChaptersRead != 0 {
		t.Fatalf("since = %+v", s)
	}

	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c2}, StatePatch{Read: ptr(true)})
	if s, _ := f.db.Stats(ctx, f.alice, StatsQuery{}); s.Library.Finished != 1 {
		t.Fatalf("finished = %+v", s.Library)
	}
	if s, _ := f.db.Stats(ctx, f.bob, StatsQuery{}); s.Duration != time.Minute || s.Library.Read != 0 {
		t.Fatalf("bob = %+v", s)
	}
}

func TestReadingDurationsSaturate(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	manga, err := f.db.Manga(ctx, f.manga)
	if err != nil {
		t.Fatal(err)
	}
	// The largest per-chapter total a backup import accepts.
	huge := time.Duration(math.MaxInt64/int64(time.Millisecond)) * time.Millisecond
	at := time.Date(2025, 10, 1, 12, 0, 0, 0, time.UTC)
	if _, err := f.db.ImportManga(ctx, f.alice, manga.SourceID, ImportManga{
		Info: model.MangaInfo{URL: manga.URL, Title: manga.Title},
		Chapters: []ImportChapter{
			{Info: model.ChapterInfo{URL: "fiction/1"}, LastReadAt: at, ReadDuration: huge},
			{Info: model.ChapterInfo{URL: "fiction/2"}, LastReadAt: at, ReadDuration: huge},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.RecordReading(ctx, f.alice, []ReadSession{{Chapter: f.chapters[0], StartedAt: at.Add(time.Hour), Duration: time.Minute}}); err != nil {
		t.Fatal(err)
	}
	const most = time.Duration(math.MaxInt64)
	s, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 1})
	if err != nil {
		t.Fatal(err)
	}
	if s.Duration != most || len(s.Days) != 1 || s.Days[0].Duration != most ||
		len(s.TopManga) != 1 || s.TopManga[0].Duration != most {
		t.Fatalf("stats = %v, days %+v, top %+v; want saturated totals", s.Duration, s.Days, s.TopManga)
	}
	s, err = f.db.Stats(ctx, f.alice, StatsQuery{Top: 1, GroupByWork: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.TopWorks) != 1 || s.TopWorks[0].Duration != most {
		t.Fatalf("top works = %+v", s.TopWorks)
	}
	exp, err := f.db.ExportUser(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range exp.Manga {
		for _, c := range m.Chapters {
			if c.ReadDuration < huge {
				t.Fatalf("exported chapter %s duration = %v, want at least %v", c.URL, c.ReadDuration, huge)
			}
		}
	}
}

// TestStatsQueriesMatchReference: the library is counted in one pass and the
// period's counted events are materialized once; both give what the queries
// that scanned the library twice and summed each imported event's local
// sessions at every use of its duration gave, for every user and scope.
func TestStatsQueriesMatchReference(t *testing.T) {
	const refLibrary = `WITH lib AS (
			SELECT c.manga_id, c.id, coalesce(st.read, 0) AS read,
				EXISTS (SELECT 1 FROM download d WHERE d.chapter_id = c.id AND d.state = 'done') AS downloaded
			FROM library_entry e
			JOIN chapter c ON c.manga_id = e.manga_id AND c.missing_since IS NULL
			LEFT JOIN chapter_state st ON st.user_id = e.user_id AND st.chapter_id = c.id
			WHERE e.user_id = ?1)
		SELECT (SELECT count(*) FROM library_entry WHERE user_id = ?1),
			(SELECT count(*) FROM (SELECT manga_id FROM lib GROUP BY manga_id HAVING min(read) = 1)),
			count(*), coalesce(sum(read), 0), coalesce(sum(downloaded), 0)
		FROM lib`
	refDays := func(scope string) string {
		return `SELECT date((read_at + ?4) / 1000.0, 'unixepoch') AS day,
			total(duration_ms), count(*), count(*) FILTER (WHERE imported = 0)
			FROM counted_read_event WHERE user_id = ?1 AND read_at >= ?2 AND read_at < ?3
			AND (imported = 0 OR duration_ms > 0)` + scope + ` GROUP BY day`
	}
	refRank := func(scope string, groupByWork bool) string {
		byManga := `SELECT c.manga_id, total(e.duration_ms) AS ms FROM counted_read_event e JOIN chapter c ON c.id = e.chapter_id
			WHERE e.user_id = ?1 AND e.read_at >= ?2 AND e.read_at < ?3` + scope + `
			GROUP BY c.manga_id`
		if !groupByWork {
			return `SELECT ` + mangaColumns + `, t.ms, 0 FROM (` + byManga + `
				HAVING ms > 0 ORDER BY ms DESC, c.manga_id LIMIT ?4) t
				JOIN manga m ON m.id = t.manga_id ORDER BY t.ms DESC, m.id`
		}
		return `WITH ranked AS (
			SELECT wm.work_id, CASE WHEN wm.work_id IS NULL THEN t.manga_id END AS standalone_id, total(t.ms) AS ms
			FROM (` + byManga + `) t
			LEFT JOIN work_member wm ON wm.user_id = ?1 AND wm.manga_id = t.manga_id
			GROUP BY wm.work_id, standalone_id HAVING total(t.ms) > 0
			ORDER BY ms DESC, wm.work_id, standalone_id LIMIT ?4)
		SELECT ` + mangaColumns + `, r.ms, coalesce(r.work_id, 0)
		FROM ranked r
		LEFT JOIN work_member p ON p.user_id = ?1 AND p.work_id = r.work_id AND p.is_primary = 1
		JOIN manga m ON m.id = coalesce(p.manga_id, r.standalone_id)
		ORDER BY r.ms DESC, r.work_id, r.standalone_id`
	}
	ctx := t.Context()
	all := func(db *DB, q string, args ...any) string {
		t.Helper()
		rows, err := db.r.QueryContext(ctx, q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		var out []string
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(vals...))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, "\n")
	}
	for seed := range uint64(4) {
		db := openTest(t)
		users := exportFixture(t, db, seed)
		// Local sessions before an imported total are taken off it; some
		// add up to more than the total, which leaves it no time.
		if _, err := db.w.ExecContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms)
			SELECT user_id, chapter_id, read_at - 1000 * (chapter_id % 4), duration_ms * (chapter_id % 3) / 2
			FROM read_event WHERE imported = 1 AND chapter_id % 4 > 0`); err != nil {
			t.Fatal(err)
		}
		var work model.WorkID
		var chapter model.ChapterID
		if err := db.r.QueryRowContext(ctx, `SELECT (SELECT id FROM work WHERE user_id = ?1),
			(SELECT max(chapter_id) FROM read_event WHERE user_id = ?1 AND imported = 1)`, users[0]).Scan(&work, &chapter); err != nil {
			t.Fatal(err)
		}
		for _, uid := range users {
			if got, want := all(db, libraryStatsQuery, uid), all(db, refLibrary, uid); got != want {
				t.Errorf("seed %d user %d library = %s, want %s", seed, uid, got, want)
			}
			for _, q := range []StatsQuery{
				{},
				{Since: time.UnixMilli(1_700_500_000_000), Until: time.UnixMilli(1_703_000_000_000)},
				{Manga: 3}, {Chapter: chapter}, {Work: work},
			} {
				scope, args := workChapterScope(q.Work, []any{uid, readingBound(q.Since), int64(1 << 62), int64(8 * time.Hour / time.Millisecond)})
				if !q.Until.IsZero() {
					args[2] = readingBound(q.Until)
				}
				if q.Manga != 0 {
					args = append(args, q.Manga)
					scope += fmt.Sprintf(" AND chapter_id IN (SELECT id FROM chapter WHERE manga_id = ?%d)", len(args))
				}
				if q.Chapter != 0 {
					args = append(args, q.Chapter)
					scope += fmt.Sprintf(" AND chapter_id = ?%d", len(args))
				}
				if got, want := all(db, readingDaysQuery(scope), args...), all(db, refDays(scope), args...); got != want {
					t.Errorf("seed %d user %d %+v days = %s, want %s", seed, uid, q, got, want)
				}
				args[3] = 5
				for _, byWork := range []bool{false, true} {
					if got, want := all(db, rankQuery(scope, byWork), args...), all(db, refRank(scope, byWork), args...); got != want {
						t.Errorf("seed %d user %d %+v by work %v: top = %s, want %s", seed, uid, q, byWork, got, want)
					}
				}
			}
		}
	}
}
