package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestReadingStats(t *testing.T) {
	t.Parallel()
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

func TestStatsNullableDateBuckets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("historical out-of-range read_event", func(t *testing.T) {
		f := newFixture(t)
		manga, err := f.db.Manga(ctx, f.manga)
		if err != nil {
			t.Fatal(err)
		}
		second, err := f.db.AddBrowsedManga(ctx, manga.SourceID, []model.MangaInfo{{URL: "/second", Title: "Second"}})
		if err != nil {
			t.Fatal(err)
		}
		work, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, f.manga, []model.MangaID{f.manga, second[0].ID})
		if err != nil {
			t.Fatal(err)
		}
		// Migration 0030 preserves out-of-range imported read_event rows so total
		// reading duration is not lost.
		if _, err := f.db.w.ExecContext(ctx,
			`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES (?, ?, ?, ?, 1)`,
			f.alice, f.chapters[0], int64(253402300800000), int64(60_000)); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name string
			q    StatsQuery
		}{
			{"utc0 top0", StatsQuery{}},
			{"utc0 top5", StatsQuery{Top: 5}},
			{"utc0 top5 work", StatsQuery{Top: 5, GroupByWork: true}},
			{"utc+8 top0", StatsQuery{Offset: 8 * time.Hour}},
			{"utc+8 top5", StatsQuery{Top: 5, Offset: 8 * time.Hour}},
			{"utc+8 top5 work", StatsQuery{Top: 5, Offset: 8 * time.Hour, GroupByWork: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, err := f.db.Stats(ctx, f.alice, tc.q)
				if err != nil {
					t.Fatalf("Stats(%+v) error: %v", tc.q, err)
				}
				if s.Duration != time.Minute || s.Sessions != 1 || s.Reading.ReportedSessions != 0 {
					t.Fatalf("totals = %+v, want 1m / 1 session / 0 reported", s)
				}
				if len(s.Days) != 0 {
					t.Fatalf("days = %+v, want empty (no blank or fake 9999-12-31 bucket)", s.Days)
				}
				if tc.q.Top > 0 {
					if tc.q.GroupByWork {
						if len(s.TopWorks) != 1 || s.TopWorks[0].Work != work.ID || s.TopWorks[0].Duration != time.Minute {
							t.Fatalf("top works = %+v, want work %d with 1m", s.TopWorks, work.ID)
						}
					} else {
						if len(s.TopManga) != 1 || s.TopManga[0].Manga.ID != f.manga || s.TopManga[0].Duration != time.Minute {
							t.Fatalf("top manga = %+v, want manga %d with 1m", s.TopManga, f.manga)
						}
					}
				}
			})
		}
	})

	t.Run("max boundary timestamps with positive and negative offsets", func(t *testing.T) {
		f := newFixture(t)
		maxAt := time.Date(9999, 12, 31, 23, 59, 59, 999e6, time.UTC)
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{f.chapters[0]}, StatePatch{
			Read:   ptr(true),
			ReadAt: maxAt,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.w.ExecContext(ctx,
			`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported, session_id, completed_at, pages)
			 VALUES (?, ?, ?, ?, 0, 'max-boundary', ?, '[{"start":0,"end":5},{"start":5,"end":8}]')`,
			f.alice, f.chapters[0], maxMillis, int64(30_000), maxMillis); err != nil {
			t.Fatal(err)
		}

		for _, offset := range []time.Duration{8 * time.Hour, 14 * time.Hour} {
			s, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 5, Offset: offset})
			if err != nil {
				t.Fatalf("Stats(+%v) error: %v", offset, err)
			}
			if s.Duration != 30*time.Second || s.Sessions != 1 || s.Reading.ReportedSessions != 1 {
				t.Fatalf("reading totals (+%v) = %+v", offset, s)
			}
			if s.ChaptersRead != 1 || s.Reading.Completions != 1 || !s.FirstCompletedAt.Equal(maxAt) {
				t.Fatalf("completion totals (+%v) = chapters:%d completions:%d first:%v", offset, s.ChaptersRead, s.Reading.Completions, s.FirstCompletedAt)
			}
			if s.Reading.SessionsWithPages != 1 || s.Reading.PagesRead != 8 || s.UniquePages != 8 {
				t.Fatalf("page totals (+%v) = %+v unique=%d", offset, s.Reading, s.UniquePages)
			}
			if len(s.Days) != 0 {
				t.Fatalf("days (+%v) = %+v, want empty", offset, s.Days)
			}
		}

		// Negative offset keeps 9999-12-31T23:59:59.999Z within 9999-12-31.
		s, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 5, Offset: -8 * time.Hour})
		if err != nil {
			t.Fatalf("Stats(-8h) error: %v", err)
		}
		if s.ChaptersRead != 1 || s.Reading.Completions != 1 || s.Reading.PagesRead != 8 || s.UniquePages != 8 {
			t.Fatalf("totals (-8h) = %+v", s)
		}
		wantDay := DayStats{
			Date:         "9999-12-31",
			Duration:     30 * time.Second,
			ChaptersRead: 1,
			Reading: ReadingActivity{
				ReportedSessions:  1,
				SessionsWithPages: 1,
				PagesRead:         8,
				Completions:       1,
			},
		}
		if len(s.Days) != 1 || s.Days[0] != wantDay {
			t.Fatalf("days (-8h) = %+v, want [%+v]", s.Days, wantDay)
		}
	})

	t.Run("min boundary timestamps with negative offset", func(t *testing.T) {
		f := newFixture(t)
		// SQLite date() returns NULL before Julian day 0 (-4713-11-24).
		const belowSQLiteMin int64 = -210866803200000 // -4713-11-24T00:00:00Z
		minAt := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)
		if _, err := f.db.w.ExecContext(ctx,
			`INSERT INTO chapter_state (user_id, chapter_id, read, last_read_at, updated_at) VALUES (?, ?, 1, ?, 100)`,
			f.alice, f.chapters[0], belowSQLiteMin); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.w.ExecContext(ctx,
			`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported, session_id, completed_at, pages)
			 VALUES (?, ?, ?, ?, 0, 'min-boundary', ?, '[{"start":0,"end":4}]')`,
			f.alice, f.chapters[0], belowSQLiteMin, int64(45_000), belowSQLiteMin); err != nil {
			t.Fatal(err)
		}

		s, err := f.db.Stats(ctx, f.alice, StatsQuery{Since: time.UnixMilli(belowSQLiteMin).UTC(), Top: 5, Offset: -8 * time.Hour})
		if err != nil {
			t.Fatalf("Stats(min -8h) error: %v", err)
		}
		if s.Duration != 45*time.Second || s.Sessions != 1 || s.ChaptersRead != 1 ||
			s.Reading.Completions != 1 || !s.FirstCompletedAt.Equal(minAt) ||
			s.Reading.SessionsWithPages != 1 || s.Reading.PagesRead != 4 || s.UniquePages != 4 {
			t.Fatalf("min -8h totals = %+v", s)
		}
		if len(s.Days) != 0 {
			t.Fatalf("min -8h days = %+v, want empty", s.Days)
		}
	})
}

func TestReadingDurationsSaturate(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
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
				var gotLib LibraryStats
				if err := db.readTx(ctx, func(tx *sql.Tx) error {
					var err error
					gotLib, err = libraryStats(ctx, tx, uid)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				got := fmt.Sprint(gotLib.Manga, gotLib.Finished, gotLib.Chapters, gotLib.Read, gotLib.Downloaded)
				if want := all(db, refLibrary, uid); got != want {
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
					rankArgs := append(append([]any{}, args[:3]...), 5)
					rankArgs = append(rankArgs, args[4:]...)
					combinedArgs := append(append([]any{}, args...), 5)
					for _, byWork := range []bool{false, true} {
						wantDays := all(db, refDays(scope), args...)
						wantRank := all(db, refRank(scope, byWork), rankArgs...)
						rows, err := db.r.QueryContext(ctx, readingDaysAndRankQuery(scope, byWork, len(combinedArgs)), combinedArgs...)
						if err != nil {
							t.Fatal(err)
						}
						var gotDayRows []string
						var ranked []rankedEntry
						for rows.Next() {
							var kind int
							var d string
							var ms float64
							var a, b int64
							if err := rows.Scan(&kind, &d, &ms, &a, &b); err != nil {
								rows.Close()
								t.Fatal(err)
							}
							if kind == 0 {
								gotDayRows = append(gotDayRows, fmt.Sprint(d, ms, a, b))
							} else {
								ranked = append(ranked, rankedEntry{mangaID: model.MangaID(a), workID: model.WorkID(b), ms: ms})
							}
						}
						rows.Close()
						if err := rows.Err(); err != nil {
							t.Fatal(err)
						}
						if gotDays := strings.Join(gotDayRows, "\n"); gotDays != wantDays {
							t.Errorf("seed %d user %d %+v by work %v: combined days = %s, want %s", seed, uid, q, byWork, gotDays, wantDays)
						}
						var gotStats Stats
						if err := db.readTx(ctx, func(tx *sql.Tx) error {
							return gotStats.hydrateRanked(ctx, tx, ranked, byWork)
						}); err != nil {
							t.Fatal(err)
						}
						var wantTop []WorkTime
						refRows, err := db.r.QueryContext(ctx, refRank(scope, byWork), rankArgs...)
						if err != nil {
							t.Fatal(err)
						}
						for refRows.Next() {
							var wt WorkTime
							var ms float64
							sc := mangaScan{m: &wt.Manga}
							if err := refRows.Scan(append(sc.dest(), &ms, &wt.Work)...); err != nil {
								refRows.Close()
								t.Fatal(err)
							}
							if err := sc.finish(); err != nil {
								refRows.Close()
								t.Fatal(err)
							}
							wt.Duration = millisDuration(ms)
							wantTop = append(wantTop, wt)
						}
						refRows.Close()
						if err := refRows.Err(); err != nil {
							t.Fatal(err)
						}
						if byWork {
							if fmt.Sprint(gotStats.TopWorks) != fmt.Sprint(wantTop) {
								t.Errorf("seed %d user %d %+v by work true: top = %+v, want %+v (raw ref: %s)", seed, uid, q, gotStats.TopWorks, wantTop, wantRank)
							}
						} else {
							var wantManga []MangaTime
							for _, wt := range wantTop {
								wantManga = append(wantManga, wt.MangaTime)
							}
							if fmt.Sprint(gotStats.TopManga) != fmt.Sprint(wantManga) {
								t.Errorf("seed %d user %d %+v by work false: top = %+v, want %+v (raw ref: %s)", seed, uid, q, gotStats.TopManga, wantManga, wantRank)
							}
						}
					}
				}
			}
		})
	}
}

func BenchmarkReadingStats(b *testing.B) {
	ctx := context.Background()
	setup := func(b *testing.B, mangaCount, chaptersPerManga, readPerManga int, withWorks bool) (*DB, model.UserID) {
		b.Helper()
		db, err := Open(ctx, filepath.Join(b.TempDir(), "shiki.db"))
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = db.Close() })
		u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
		if err != nil {
			b.Fatal(err)
		}
		if mangaCount == 0 {
			return db, u.ID
		}
		src, err := db.UpsertSource(ctx, model.Source{Key: "bench-src", Kind: "plugin", Name: "Bench"})
		if err != nil {
			b.Fatal(err)
		}
		base := time.UnixMilli(1_700_000_000_000).UTC()
		mangaIDs := make([]model.MangaID, 0, mangaCount)
		for i := range mangaCount {
			mURL := "/comic/" + strconv.Itoa(i)
			chs := make([]ImportChapter, chaptersPerManga)
			for j := range chaptersPerManga {
				ch := ImportChapter{
					Info: model.ChapterInfo{
						URL:         mURL + "/" + strconv.Itoa(j),
						Name:        strconv.Itoa(j),
						Number:      float64(j),
						SourceOrder: chaptersPerManga - 1 - j,
					},
				}
				if j < readPerManga {
					ch.Read = true
					ch.LastReadAt = base.Add(time.Duration(i*readPerManga+j) * time.Minute)
					ch.ReadDuration = time.Duration(1+j%5) * time.Minute
				}
				chs[j] = ch
			}
			mid, err := db.ImportManga(ctx, u.ID, src, ImportManga{
				Info:      model.MangaInfo{URL: mURL, Title: "M" + strconv.Itoa(i)},
				InLibrary: true,
				Chapters:  chs,
			})
			if err != nil {
				b.Fatal(err)
			}
			mangaIDs = append(mangaIDs, mid)
		}
		if withWorks {
			for i := 0; i+1 < len(mangaIDs); i += 4 {
				if _, _, err := db.SaveWork(ctx, u.ID, 0, 0, mangaIDs[i], []model.MangaID{mangaIDs[i], mangaIDs[i+1]}); err != nil {
					b.Fatal(err)
				}
			}
		}
		return db, u.ID
	}

	b.Run("empty", func(b *testing.B) {
		db, uid := setup(b, 0, 0, 0, false)
		b.ResetTimer()
		for range b.N {
			if _, err := db.Stats(ctx, uid, StatsQuery{Top: 10}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("typical", func(b *testing.B) {
		db, uid := setup(b, 50, 20, 10, true)
		for _, tc := range []struct {
			name string
			q    StatsQuery
		}{
			{"top10", StatsQuery{Top: 10}},
			{"top10-work", StatsQuery{Top: 10, GroupByWork: true}},
			{"top0", StatsQuery{Top: 0}},
		} {
			b.Run(tc.name, func(b *testing.B) {
				b.ResetTimer()
				for range b.N {
					if _, err := db.Stats(ctx, uid, tc.q); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	})

	b.Run("stress", func(b *testing.B) {
		db, uid := setup(b, 500, 100, 50, true)
		for _, tc := range []struct {
			name string
			q    StatsQuery
		}{
			{"top10", StatsQuery{Top: 10}},
			{"top10-work", StatsQuery{Top: 10, GroupByWork: true}},
		} {
			b.Run(tc.name, func(b *testing.B) {
				b.ResetTimer()
				for range b.N {
					if _, err := db.Stats(ctx, uid, tc.q); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	})
}

// benchmarkStatsFixture builds a synthetic library and reading history in a
// single transaction so large scales (500 and 1,500 manga) initialize quickly.
func benchmarkStatsFixture(b *testing.B, mangaCount, chaptersPerManga, eventsPerManga int) (*DB, model.UserID, time.Time) {
	b.Helper()
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(b.TempDir(), "shiki.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	u, err := db.CreateUser(ctx, "bench-user", model.RoleUser, "")
	if err != nil {
		b.Fatal(err)
	}
	endAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if mangaCount == 0 {
		return db, u.ID, endAt
	}
	src, err := db.UpsertSource(ctx, model.Source{Key: "bench-stats-src", Kind: "plugin", Name: "BenchStats"})
	if err != nil {
		b.Fatal(err)
	}
	const spanDays = 90
	startMs := endAt.Add(-spanDays * 24 * time.Hour).UnixMilli()
	spanMs := int64(spanDays * 24 * time.Hour / time.Millisecond)

	err = db.tx(ctx, func(tx *sql.Tx) error {
		insManga, err := tx.PrepareContext(ctx, `INSERT INTO manga (source_id, url, title, status, created_at, fetched_at) VALUES (?, ?, ?, 0, ?, ?)`)
		if err != nil {
			return err
		}
		defer insManga.Close()
		insLib, err := tx.PrepareContext(ctx, `INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insLib.Close()
		insChapter, err := tx.PrepareContext(ctx, `INSERT INTO chapter (manga_id, url, name, number, source_order, uploaded_at, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insChapter.Close()
		insState, err := tx.PrepareContext(ctx, `INSERT INTO chapter_state (user_id, chapter_id, read, last_read_at, updated_at) VALUES (?, ?, 1, ?, ?)`)
		if err != nil {
			return err
		}
		defer insState.Close()
		insEvent, err := tx.PrepareContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES (?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insEvent.Close()
		insWork, err := tx.PrepareContext(ctx, `INSERT INTO work (user_id, revision) VALUES (?, 1)`)
		if err != nil {
			return err
		}
		defer insWork.Close()
		insMember, err := tx.PrepareContext(ctx, `INSERT INTO work_member (user_id, work_id, manga_id, is_primary) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insMember.Close()

		mangaIDs := make([]int64, 0, mangaCount)
		evIdx := int64(0)
		totalEvents := max(int64(mangaCount*eventsPerManga), 1)
		for i := range mangaCount {
			mURL := "/synthetic/manga/" + strconv.Itoa(i)
			res, err := insManga.ExecContext(ctx, src, mURL, "Synthetic "+strconv.Itoa(i), startMs, startMs)
			if err != nil {
				return err
			}
			mid, err := res.LastInsertId()
			if err != nil {
				return err
			}
			mangaIDs = append(mangaIDs, mid)
			if _, err := insLib.ExecContext(ctx, u.ID, mid, startMs); err != nil {
				return err
			}
			firstChapterID := int64(0)
			for j := range chaptersPerManga {
				cres, err := insChapter.ExecContext(ctx, mid, mURL+"/ch/"+strconv.Itoa(j), "Ch "+strconv.Itoa(j), float64(j), chaptersPerManga-1-j, startMs, startMs)
				if err != nil {
					return err
				}
				if j == 0 {
					firstChapterID, err = cres.LastInsertId()
					if err != nil {
						return err
					}
				}
			}
			// Generate eventsPerManga events: 60% imported, 40% local (some overlapping imported chapters).
			importedCount := (eventsPerManga * 3) / 5
			localCount := eventsPerManga - importedCount
			for k := range importedCount {
				cid := firstChapterID + int64(k%chaptersPerManga)
				readAt := startMs + (evIdx*spanMs)/totalEvents
				evIdx++
				durMs := int64(180_000 + (k%5)*60_000)
				if _, err := insEvent.ExecContext(ctx, u.ID, cid, readAt, durMs, 1); err != nil {
					return err
				}
				if _, err := insState.ExecContext(ctx, u.ID, cid, readAt, readAt); err != nil {
					return err
				}
			}
			for k := range localCount {
				// Half overlap imported chapters (earlier read_at), half on distinct chapters.
				chOffset := k
				if k >= localCount/2 && importedCount+k < chaptersPerManga {
					chOffset = importedCount + k
				}
				cid := firstChapterID + int64(chOffset%chaptersPerManga)
				readAt := startMs + (evIdx*spanMs)/totalEvents - 60_000
				evIdx++
				durMs := int64(60_000 + (k%4)*30_000)
				if _, err := insEvent.ExecContext(ctx, u.ID, cid, readAt, durMs, 0); err != nil {
					return err
				}
			}
		}
		for i := 0; i+1 < len(mangaIDs); i += 4 {
			wres, err := insWork.ExecContext(ctx, u.ID)
			if err != nil {
				return err
			}
			wid, err := wres.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := insMember.ExecContext(ctx, u.ID, wid, mangaIDs[i], 1); err != nil {
				return err
			}
			if _, err := insMember.ExecContext(ctx, u.ID, wid, mangaIDs[i+1], 0); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	return db, u.ID, endAt
}

func BenchmarkStats(b *testing.B) {
	ctx := context.Background()
	scales := []struct {
		name             string
		manga            int
		chaptersPerManga int
		eventsPerManga   int
	}{
		{"empty", 0, 0, 0},
		{"tiny-5m-25c-5e", 5, 5, 1},
		{"typical-500m-50kc-25ke", 500, 100, 50},
		{"stress-1500m-150kc-75ke", 1500, 100, 50},
	}
	for _, sc := range scales {
		b.Run(sc.name, func(b *testing.B) {
			db, uid, endAt := benchmarkStatsFixture(b, sc.manga, sc.chaptersPerManga, sc.eventsPerManga)
			since7d := endAt.Add(-7 * 24 * time.Hour)
			cases := []struct {
				name string
				q    StatsQuery
			}{
				{"all-time", StatsQuery{Top: 10}},
				{"7d", StatsQuery{Since: since7d, Top: 10}},
			}
			for _, tc := range cases {
				b.Run("isolated/"+tc.name, func(b *testing.B) {
					since, until := int64(0), int64(1<<62)
					if !tc.q.Since.IsZero() {
						since = readingBound(tc.q.Since)
					}
					if !tc.q.Until.IsZero() {
						until = readingBound(tc.q.Until)
					}
					scope, args := statsChapterScope(tc.q, []any{uid, since, until, tc.q.Offset.Milliseconds()})
					b.ResetTimer()
					for range b.N {
						err := db.readTx(ctx, func(tx *sql.Tx) error {
							var s Stats
							days := map[string]*DayStats{}
							day := func(d string) *DayStats {
								if days[d] == nil {
									days[d] = &DayStats{Date: d}
								}
								return days[d]
							}
							_, err := s.readingDaysAndRank(ctx, tx, uid, tc.q, since, until, scope, args, day)
							return err
						})
						if err != nil {
							b.Fatal(err)
						}
					}
				})
				b.Run("e2e/"+tc.name, func(b *testing.B) {
					b.ResetTimer()
					for range b.N {
						if _, err := db.Stats(ctx, uid, tc.q); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

// referenceStats computes Stats using the baseline counted_read_event SQL
// queries for both all-time and windowed paths so TestStatsEquivalence can
// verify exact reflect.DeepEqual parity.
func referenceStats(t *testing.T, db *DB, uid model.UserID, q StatsQuery) Stats {
	t.Helper()
	ctx := t.Context()
	var s Stats
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		if q.Work != 0 {
			if err := requireOwnedWork(ctx, tx, uid, q.Work); err != nil {
				return err
			}
		}
		if err := tx.QueryRowContext(ctx, referenceLibraryStatsQuery, uid).Scan(
			&s.Library.Manga, &s.Library.Finished, &s.Library.Chapters, &s.Library.Read, &s.Library.Downloaded,
		); err != nil {
			return err
		}
		since, until := int64(0), int64(1<<62)
		if !q.Since.IsZero() {
			since = readingBound(q.Since)
		}
		if !q.Until.IsZero() {
			until = readingBound(q.Until)
		}
		scope, args := statsChapterScope(q, []any{uid, since, until, q.Offset.Milliseconds()})
		days := map[string]*DayStats{}
		day := func(d string) *DayStats {
			if days[d] == nil {
				days[d] = &DayStats{Date: d}
			}
			return days[d]
		}
		var ranked []rankedEntry
		if q.Top <= 0 {
			rows, err := tx.QueryContext(ctx, readingDaysQuery(scope), args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var d sql.NullString
				var ms float64
				var n, reported int
				if err := rows.Scan(&d, &ms, &n, &reported); err != nil {
					rows.Close()
					return err
				}
				dur := millisDuration(ms)
				s.Duration = addDurations(s.Duration, dur)
				s.Sessions += n
				s.Reading.ReportedSessions += reported
				if d.Valid {
					bucket := day(d.String)
					bucket.Duration = dur
					bucket.Reading.ReportedSessions = reported
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		} else {
			byManga := `SELECT c.manga_id, total(e.duration_ms) AS ms FROM ev e JOIN chapter c ON c.id = e.chapter_id GROUP BY c.manga_id`
			daysSQL := `SELECT 0, date((read_at + ?4) / 1000.0, 'unixepoch') AS day,
				total(duration_ms), count(*), count(*) FILTER (WHERE imported = 0)
				FROM ev WHERE imported = 0 OR duration_ms > 0 GROUP BY day`
			queryArgs := append(slices.Clone(args), q.Top)
			topParam := len(queryArgs)
			var sqlStr string
			if !q.GroupByWork {
				sqlStr = fmt.Sprintf(`WITH `+countedEvents(scope)+`, ranked AS (
					`+byManga+` HAVING ms > 0 ORDER BY ms DESC, c.manga_id LIMIT ?%d)
				`+daysSQL+`
				UNION ALL
				SELECT 1, '', ms, manga_id, 0 FROM ranked`, topParam)
			} else {
				sqlStr = fmt.Sprintf(`WITH `+countedEvents(scope)+`, ranked AS (
					SELECT wm.work_id, CASE WHEN wm.work_id IS NULL THEN t.manga_id END AS standalone_id, total(t.ms) AS ms
					FROM (`+byManga+`) t
					LEFT JOIN work_member wm ON wm.user_id = ?1 AND wm.manga_id = t.manga_id
					GROUP BY wm.work_id, standalone_id HAVING total(t.ms) > 0
					ORDER BY ms DESC, wm.work_id, standalone_id LIMIT ?%d)
				`+daysSQL+`
				UNION ALL
				SELECT 1, '', r.ms, coalesce(p.manga_id, r.standalone_id), coalesce(r.work_id, 0)
				FROM ranked r
				LEFT JOIN work_member p ON p.user_id = ?1 AND p.work_id = r.work_id AND p.is_primary = 1
				WHERE coalesce(p.manga_id, r.standalone_id) IS NOT NULL`, topParam)
			}
			rows, err := tx.QueryContext(ctx, sqlStr, queryArgs...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var kind int
				var d sql.NullString
				var ms float64
				var a, b int64
				if err := rows.Scan(&kind, &d, &ms, &a, &b); err != nil {
					rows.Close()
					return err
				}
				if kind == 0 {
					dur := millisDuration(ms)
					s.Duration = addDurations(s.Duration, dur)
					s.Sessions += int(a)
					s.Reading.ReportedSessions += int(b)
					if d.Valid {
						bucket := day(d.String)
						bucket.Duration = dur
						bucket.Reading.ReportedSessions = int(b)
					}
				} else {
					ranked = append(ranked, rankedEntry{
						mangaID: model.MangaID(a),
						workID:  model.WorkID(b),
						ms:      ms,
					})
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT date((last_read_at + ?4) / 1000.0, 'unixepoch') AS day, count(*)
			FROM chapter_state WHERE user_id = ?1 AND last_read_at >= ?2 AND last_read_at < ?3`+scope+` GROUP BY day`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var d sql.NullString
			var n int
			if err := rows.Scan(&d, &n); err != nil {
				rows.Close()
				return err
			}
			s.ChaptersRead += n
			if d.Valid {
				day(d.String).ChaptersRead = n
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT date((completed_at + ?4) / 1000.0, 'unixepoch') AS day, count(*), min(completed_at)
			FROM read_event WHERE user_id = ?1 AND completed_at >= ?2 AND completed_at < ?3`+scope+` GROUP BY day`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var date sql.NullString
			var n int
			var earliest int64
			if err := rows.Scan(&date, &n, &earliest); err != nil {
				rows.Close()
				return err
			}
			s.Reading.Completions += n
			if tm := fromMillis(earliest); s.FirstCompletedAt.IsZero() || tm.Before(s.FirstCompletedAt) {
				s.FirstCompletedAt = tm
			}
			if date.Valid {
				day(date.String).Reading.Completions = n
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if err := s.countReadingPages(ctx, tx, scope, args, day); err != nil {
			return err
		}
		for _, d := range days {
			s.Days = append(s.Days, *d)
		}
		slices.SortFunc(s.Days, func(a, b DayStats) int { return strings.Compare(a.Date, b.Date) })
		if q.Top <= 0 {
			return nil
		}
		return s.hydrateRanked(ctx, tx, ranked, q.GroupByWork)
	})
	if err != nil {
		t.Fatalf("referenceStats(%+v) error: %v", q, err)
	}
	return s
}

func TestStatsEquivalence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	assertEqual := func(t *testing.T, db *DB, uid model.UserID, queries []StatsQuery) {
		t.Helper()
		for i, q := range queries {
			got, err := db.Stats(ctx, uid, q)
			if err != nil {
				t.Fatalf("case %d Stats(%+v) error: %v", i, q, err)
			}
			want := referenceStats(t, db, uid, q)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("case %d Stats(%+v) mismatch:\ngot:  %+v\nwant: %+v", i, q, got, want)
			}
		}
	}

	t.Run("empty", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		u, err := db.CreateUser(ctx, "empty-user", model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		nowAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		assertEqual(t, db, u.ID, []StatsQuery{
			{},
			{Top: 10},
			{Top: 10, GroupByWork: true},
			{Since: nowAt.Add(-7 * 24 * time.Hour), Top: 10},
			{Since: nowAt.Add(-7 * 24 * time.Hour), Top: 10, GroupByWork: true},
		})
	})

	t.Run("mixed-edge-cases", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		u, err := db.CreateUser(ctx, "edge-user", model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		src, err := db.UpsertSource(ctx, model.Source{Key: "edge-src", Kind: "plugin", Name: "Edge"})
		if err != nil {
			t.Fatal(err)
		}
		var mangaIDs []model.MangaID
		var chIDs []model.ChapterID
		for i := range 4 {
			mid, err := db.ImportManga(ctx, u.ID, src, ImportManga{
				Info:      model.MangaInfo{URL: fmt.Sprintf("/edge/%d", i), Title: fmt.Sprintf("Edge %d", i)},
				InLibrary: true,
				Chapters: []ImportChapter{
					{Info: model.ChapterInfo{URL: fmt.Sprintf("/edge/%d/1", i), Name: "1", Number: 1, SourceOrder: 1}},
					{Info: model.ChapterInfo{URL: fmt.Sprintf("/edge/%d/2", i), Name: "2", Number: 2, SourceOrder: 0}},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			mangaIDs = append(mangaIDs, mid)
			chs, err := db.Chapters(ctx, mid)
			if err != nil {
				t.Fatal(err)
			}
			for _, ch := range chs {
				chIDs = append(chIDs, ch.ID)
			}
		}
		// Work where primary manga (mangaIDs[0]) has 0 reading time, while member mangaIDs[1] has reading time.
		work, _, err := db.SaveWork(ctx, u.ID, 0, 0, mangaIDs[0], []model.MangaID{mangaIDs[0], mangaIDs[1]})
		if err != nil {
			t.Fatal(err)
		}

		base := time.Date(2026, 11, 20, 22, 0, 0, 0, time.UTC)
		// 1. Pre-window local session + in-window imported snapshot (partial subtraction).
		// 2. Local duration >= imported duration -> net imported = 0 (must not count as session).
		// 3. Tied duration between work member (mangaIDs[1]) and standalone manga (mangaIDs[2], mangaIDs[3]).
		// 4. Out-of-range timestamp (253402300800000) and maxMillis boundary.
		// 5. Local event with read_at < 0 before an imported event with read_at >= 0.
		if _, err := db.w.ExecContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES
			(?, ?, ?, ?, 0),
			(?, ?, ?, ?, 1),
			(?, ?, ?, ?, 0),
			(?, ?, ?, ?, 1),
			(?, ?, ?, ?, 0),
			(?, ?, ?, ?, 0),
			(?, ?, ?, ?, 1),
			(?, ?, ?, ?, 0),
			(?, ?, ?, ?, 1)`,
			// chIDs[2] (manga 1, in work): local 120s before window, imported 300s inside window -> net 180s; total 300s all-time
			u.ID, chIDs[2], base.Add(-10*24*time.Hour).UnixMilli(), int64(120_000),
			u.ID, chIDs[2], base.UnixMilli(), int64(300_000),
			// chIDs[3] (manga 1, in work): local 100s >= imported 80s -> net 0
			u.ID, chIDs[3], base.Add(-1*time.Hour).UnixMilli(), int64(100_000),
			u.ID, chIDs[3], base.UnixMilli(), int64(80_000),
			// chIDs[4] (manga 2, standalone): 400s -> ties with work (300s + 100s = 400s)
			u.ID, chIDs[4], base.Add(3*time.Hour).UnixMilli(), int64(400_000),
			// chIDs[6] (manga 3, standalone): 400s -> ties with manga 2 and work
			u.ID, chIDs[6], base.Add(3*time.Hour).UnixMilli(), int64(400_000),
			// chIDs[5] (manga 2): out-of-range timestamp
			u.ID, chIDs[5], int64(253402300800000), int64(60_000),
			// chIDs[7] (manga 3): negative read_at local + positive read_at imported
			u.ID, chIDs[7], int64(-10_000), int64(20_000),
			u.ID, chIDs[7], base.Add(4*time.Hour).UnixMilli(), int64(50_000),
		); err != nil {
			t.Fatal(err)
		}

		var queries []StatsQuery
		for _, since := range []time.Time{{}, base.Add(-24 * time.Hour)} {
			for _, until := range []time.Time{{}, base.Add(12 * time.Hour)} {
				for _, offset := range []time.Duration{-8 * time.Hour, 0, 8 * time.Hour} {
					for _, top := range []int{0, 2, 10} {
						for _, byWork := range []bool{false, true} {
							queries = append(queries, StatsQuery{
								Since:       since,
								Until:       until,
								Offset:      offset,
								Top:         top,
								GroupByWork: byWork,
							})
						}
					}
				}
			}
		}
		// Scoped filters (Work, Manga, Chapter) for both all-time and windowed.
		for _, since := range []time.Time{{}, base.Add(-24 * time.Hour)} {
			for _, byWork := range []bool{false, true} {
				queries = append(queries,
					StatsQuery{Since: since, Top: 10, Work: work.ID, GroupByWork: byWork},
					StatsQuery{Since: since, Top: 10, Manga: mangaIDs[1], GroupByWork: byWork},
					StatsQuery{Since: since, Top: 10, Chapter: chIDs[2], GroupByWork: byWork},
				)
			}
		}
		assertEqual(t, db, u.ID, queries)
	})

	t.Run("window-manga-with-zero-net-imported-chapter", func(t *testing.T) {
		t.Parallel()
		db := openTest(t)
		u, err := db.CreateUser(ctx, "zero-net-user", model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		src, err := db.UpsertSource(ctx, model.Source{Key: "zero-net-src", Kind: "plugin", Name: "ZeroNet"})
		if err != nil {
			t.Fatal(err)
		}
		var mangaIDs []model.MangaID
		var chIDs [][]model.ChapterID
		for i := range 3 {
			mid, err := db.ImportManga(ctx, u.ID, src, ImportManga{
				Info:      model.MangaInfo{URL: fmt.Sprintf("/zero-net/%d", i), Title: fmt.Sprintf("ZeroNet %d", i)},
				InLibrary: true,
				Chapters: []ImportChapter{
					{Info: model.ChapterInfo{URL: fmt.Sprintf("/zero-net/%d/1", i), Name: "1", Number: 1, SourceOrder: 1}},
					{Info: model.ChapterInfo{URL: fmt.Sprintf("/zero-net/%d/2", i), Name: "2", Number: 2, SourceOrder: 0}},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			mangaIDs = append(mangaIDs, mid)
			chs, err := db.Chapters(ctx, mid)
			if err != nil {
				t.Fatal(err)
			}
			chIDs = append(chIDs, []model.ChapterID{chs[0].ID, chs[1].ID})
		}

		base := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
		since := base.Add(-24 * time.Hour)
		// Manga 0: ch0 has 3s in-window local; ch1 has pre-window local (10s) >= in-window imported (5s) -> 0 net in window.
		// Manga 1: ch0 has pre-window local (10s) >= in-window imported (5s) -> 0 net in window; ch1 has 4s in-window local.
		// Manga 2: ch0 has 2s in-window local (control manga that would replace a dropped manga when Top=2).
		if _, err := db.w.ExecContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES
			(?, ?, ?, ?, 0),
			(?, ?, ?, ?, 0),
			(?, ?, ?, ?, 1),
			(?, ?, ?, ?, 0),
			(?, ?, ?, ?, 1),
			(?, ?, ?, ?, 0),
			(?, ?, ?, ?, 0)`,
			u.ID, chIDs[0][0], base.UnixMilli(), int64(3_000),
			u.ID, chIDs[0][1], base.Add(-5*24*time.Hour).UnixMilli(), int64(10_000),
			u.ID, chIDs[0][1], base.Add(time.Minute).UnixMilli(), int64(5_000),
			u.ID, chIDs[1][0], base.Add(-5*24*time.Hour).UnixMilli(), int64(10_000),
			u.ID, chIDs[1][0], base.Add(time.Minute).UnixMilli(), int64(5_000),
			u.ID, chIDs[1][1], base.UnixMilli(), int64(4_000),
			u.ID, chIDs[2][0], base.UnixMilli(), int64(2_000),
		); err != nil {
			t.Fatal(err)
		}

		assertEqual(t, db, u.ID, []StatsQuery{
			{Since: since, Top: 2, GroupByWork: false},
			{Since: since, Top: 3, GroupByWork: false},
			{Since: since, Top: 10, GroupByWork: false},
			{Since: since, Top: 3, GroupByWork: true},
			{Until: base.Add(time.Hour), Top: 3, GroupByWork: false},
		})

		got, err := db.Stats(ctx, u.ID, StatsQuery{Since: since, Top: 3, GroupByWork: false})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.TopManga) != 3 ||
			got.TopManga[0].Manga.ID != mangaIDs[1] || got.TopManga[0].Duration != 4*time.Second ||
			got.TopManga[1].Manga.ID != mangaIDs[0] || got.TopManga[1].Duration != 3*time.Second ||
			got.TopManga[2].Manga.ID != mangaIDs[2] || got.TopManga[2].Duration != 2*time.Second {
			t.Fatalf("TopManga = %+v, want [manga %d (4s), manga %d (3s), manga %d (2s)]",
				got.TopManga, mangaIDs[1], mangaIDs[0], mangaIDs[2])
		}
	})
}

// referenceLibraryStatsQuery is the original single-pass libraryStatsQuery kept
// as the ground-truth SQL baseline for equivalence tests.
const referenceLibraryStatsQuery = `SELECT count(*), coalesce(sum(lowest = 1), 0), coalesce(sum(n), 0),
		coalesce(sum(read), 0), coalesce(sum(downloaded), 0)
	FROM (SELECT count(c.id) AS n, sum(coalesce(st.read, 0)) AS read,
			min(coalesce(st.read, 0)) AS lowest,
			sum(EXISTS (SELECT 1 FROM download d WHERE d.chapter_id = c.id AND d.state = 'done')) AS downloaded
		FROM library_entry e
		LEFT JOIN chapter c ON c.manga_id = e.manga_id AND c.missing_since IS NULL
		LEFT JOIN chapter_state st ON st.user_id = e.user_id AND st.chapter_id = c.id
		WHERE e.user_id = ?1 GROUP BY e.manga_id)`

func referenceLibraryStats(t *testing.T, db *DB, uid model.UserID) LibraryStats {
	t.Helper()
	var lib LibraryStats
	err := db.readTx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), referenceLibraryStatsQuery, uid).Scan(
			&lib.Manga, &lib.Finished, &lib.Chapters, &lib.Read, &lib.Downloaded,
		)
	})
	if err != nil {
		t.Fatalf("referenceLibraryStats(%d) error: %v", uid, err)
	}
	return lib
}

func TestLibraryStatsEquivalence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	assertLibEqual := func(t *testing.T, db *DB, uid model.UserID, wantExpected *LibraryStats) {
		t.Helper()
		stats, err := db.Stats(ctx, uid, StatsQuery{})
		if err != nil {
			t.Fatalf("Stats(%d) error: %v", uid, err)
		}
		wantRef := referenceLibraryStats(t, db, uid)
		if !reflect.DeepEqual(stats.Library, wantRef) {
			t.Fatalf("LibraryStats(%d) mismatch vs reference:\ngot:  %+v\nwant: %+v", uid, stats.Library, wantRef)
		}
		if wantExpected != nil && !reflect.DeepEqual(stats.Library, *wantExpected) {
			t.Fatalf("LibraryStats(%d) mismatch vs expected:\ngot:  %+v\nwant: %+v", uid, stats.Library, *wantExpected)
		}
	}

	setupBase := func(t *testing.T) (*DB, model.UserID, model.UserID, model.SourceID) {
		t.Helper()
		db := openTest(t)
		u1, err := db.CreateUser(ctx, "lib-u1", model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		u2, err := db.CreateUser(ctx, "lib-u2", model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		src, err := db.UpsertSource(ctx, model.Source{Key: "lib-edge-src", Kind: "plugin", Name: "LibEdge"})
		if err != nil {
			t.Fatal(err)
		}
		return db, u1.ID, u2.ID, src
	}

	insertDownload := func(t *testing.T, db *DB, cid model.ChapterID, state string, pos int) {
		t.Helper()
		nowMs := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
		if _, err := db.w.ExecContext(ctx,
			`INSERT INTO download (chapter_id, state, position, queued_at) VALUES (?, ?, ?, ?)`,
			cid, state, pos, nowMs,
		); err != nil {
			t.Fatal(err)
		}
	}

	markMissing := func(t *testing.T, db *DB, cid model.ChapterID) {
		t.Helper()
		nowMs := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
		if _, err := db.w.ExecContext(ctx, `UPDATE chapter SET missing_since = ? WHERE id = ?`, nowMs, cid); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("empty-library-with-other-user-data", func(t *testing.T) {
		t.Parallel()
		db, u1, u2, src := setupBase(t)
		mid, err := db.ImportManga(ctx, u2, src, ImportManga{
			Info:      model.MangaInfo{URL: "/other/1", Title: "Other 1"},
			InLibrary: true,
			Chapters: []ImportChapter{
				{Info: model.ChapterInfo{URL: "/other/1/1", Name: "1", Number: 1}, Read: true},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		chs, err := db.Chapters(ctx, mid)
		if err != nil {
			t.Fatal(err)
		}
		insertDownload(t, db, chs[0].ID, "done", 1)

		assertLibEqual(t, db, u1, &LibraryStats{})
		assertLibEqual(t, db, u2, &LibraryStats{Manga: 1, Finished: 1, Chapters: 1, Read: 1, Downloaded: 1})
	})

	t.Run("zero-chapter-manga", func(t *testing.T) {
		t.Parallel()
		db, u1, _, src := setupBase(t)
		if _, err := db.ImportManga(ctx, u1, src, ImportManga{
			Info:      model.MangaInfo{URL: "/zero/1", Title: "Zero 1"},
			InLibrary: true,
		}); err != nil {
			t.Fatal(err)
		}
		assertLibEqual(t, db, u1, &LibraryStats{Manga: 1, Finished: 0, Chapters: 0, Read: 0, Downloaded: 0})
	})

	t.Run("missing-only-manga-read-and-downloaded", func(t *testing.T) {
		t.Parallel()
		db, u1, _, src := setupBase(t)
		mid, err := db.ImportManga(ctx, u1, src, ImportManga{
			Info:      model.MangaInfo{URL: "/missing/1", Title: "Missing 1"},
			InLibrary: true,
			Chapters: []ImportChapter{
				{Info: model.ChapterInfo{URL: "/missing/1/1", Name: "1", Number: 1}, Read: true},
				{Info: model.ChapterInfo{URL: "/missing/1/2", Name: "2", Number: 2}, Read: true},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		chs, err := db.Chapters(ctx, mid)
		if err != nil {
			t.Fatal(err)
		}
		for i, ch := range chs {
			markMissing(t, db, ch.ID)
			insertDownload(t, db, ch.ID, "done", i+1)
		}
		assertLibEqual(t, db, u1, &LibraryStats{Manga: 1, Finished: 0, Chapters: 0, Read: 0, Downloaded: 0})
	})

	t.Run("all-listed-read-plus-unread-missing-is-finished", func(t *testing.T) {
		t.Parallel()
		db, u1, _, src := setupBase(t)
		mid, err := db.ImportManga(ctx, u1, src, ImportManga{
			Info:      model.MangaInfo{URL: "/fin/1", Title: "Fin 1"},
			InLibrary: true,
			Chapters: []ImportChapter{
				{Info: model.ChapterInfo{URL: "/fin/1/1", Name: "1", Number: 1}, Read: true},
				{Info: model.ChapterInfo{URL: "/fin/1/2", Name: "2", Number: 2}, Read: true},
				{Info: model.ChapterInfo{URL: "/fin/1/3", Name: "3", Number: 3}, Read: false},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		chs, err := db.Chapters(ctx, mid)
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range chs {
			if ch.URL == "/fin/1/3" {
				markMissing(t, db, ch.ID)
				insertDownload(t, db, ch.ID, "done", 1)
			}
		}
		assertLibEqual(t, db, u1, &LibraryStats{Manga: 1, Finished: 1, Chapters: 2, Read: 2, Downloaded: 0})
	})

	t.Run("bookmarked-unread-and-non-done-downloads", func(t *testing.T) {
		t.Parallel()
		db, u1, _, src := setupBase(t)
		mid, err := db.ImportManga(ctx, u1, src, ImportManga{
			Info:      model.MangaInfo{URL: "/bm/1", Title: "BM 1"},
			InLibrary: true,
			Chapters: []ImportChapter{
				{Info: model.ChapterInfo{URL: "/bm/1/1", Name: "1", Number: 1}, Bookmarked: true, LastPage: 5},
				{Info: model.ChapterInfo{URL: "/bm/1/2", Name: "2", Number: 2}, Read: false},
				{Info: model.ChapterInfo{URL: "/bm/1/3", Name: "3", Number: 3}, Read: false},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		chs, err := db.Chapters(ctx, mid)
		if err != nil {
			t.Fatal(err)
		}
		insertDownload(t, db, chs[0].ID, "queued", 1)
		insertDownload(t, db, chs[1].ID, "downloading", 2)
		insertDownload(t, db, chs[2].ID, "failed", 3)

		assertLibEqual(t, db, u1, &LibraryStats{Manga: 1, Finished: 0, Chapters: 3, Read: 0, Downloaded: 0})
	})

	t.Run("non-library-read-and-downloaded", func(t *testing.T) {
		t.Parallel()
		db, u1, _, src := setupBase(t)
		// Non-library manga with read and downloaded chapters.
		nonLibID, err := db.ImportManga(ctx, u1, src, ImportManga{
			Info:      model.MangaInfo{URL: "/nonlib/1", Title: "NonLib 1"},
			InLibrary: false,
			Chapters: []ImportChapter{
				{Info: model.ChapterInfo{URL: "/nonlib/1/1", Name: "1", Number: 1}, Read: true},
				{Info: model.ChapterInfo{URL: "/nonlib/1/2", Name: "2", Number: 2}, Read: true},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		nonLibChs, err := db.Chapters(ctx, nonLibID)
		if err != nil {
			t.Fatal(err)
		}
		insertDownload(t, db, nonLibChs[0].ID, "done", 1)
		insertDownload(t, db, nonLibChs[1].ID, "done", 2)

		// Also verify when user has NO library entries vs 1 library entry.
		assertLibEqual(t, db, u1, &LibraryStats{})

		libID, err := db.ImportManga(ctx, u1, src, ImportManga{
			Info:      model.MangaInfo{URL: "/inlib/1", Title: "InLib 1"},
			InLibrary: true,
			Chapters: []ImportChapter{
				{Info: model.ChapterInfo{URL: "/inlib/1/1", Name: "1", Number: 1}, Read: false},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = libID
		assertLibEqual(t, db, u1, &LibraryStats{Manga: 1, Finished: 0, Chapters: 1, Read: 0, Downloaded: 0})
	})

	t.Run("multi-user-isolation-combined", func(t *testing.T) {
		t.Parallel()
		db, u1, u2, src := setupBase(t)
		// Shared manga: in both u1 and u2's library. u1 read all 2, u2 read 1.
		sharedID, err := db.ImportManga(ctx, u1, src, ImportManga{
			Info:      model.MangaInfo{URL: "/multi/shared", Title: "Shared"},
			InLibrary: true,
			Chapters: []ImportChapter{
				{Info: model.ChapterInfo{URL: "/multi/shared/1", Name: "1", Number: 1}, Read: true},
				{Info: model.ChapterInfo{URL: "/multi/shared/2", Name: "2", Number: 2}, Read: true},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AddToLibrary(ctx, u2, sharedID); err != nil {
			t.Fatal(err)
		}
		sharedChs, err := db.Chapters(ctx, sharedID)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.PatchChapterStates(ctx, u2, []model.ChapterID{sharedChs[0].ID}, StatePatch{Read: ptr(true)}); err != nil {
			t.Fatal(err)
		}
		insertDownload(t, db, sharedChs[0].ID, "done", 1)

		// u2-only library manga, read by u2, downloaded.
		u2OnlyID, err := db.ImportManga(ctx, u2, src, ImportManga{
			Info:      model.MangaInfo{URL: "/multi/u2only", Title: "U2Only"},
			InLibrary: true,
			Chapters: []ImportChapter{
				{Info: model.ChapterInfo{URL: "/multi/u2only/1", Name: "1", Number: 1}, Read: true},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		u2OnlyChs, err := db.Chapters(ctx, u2OnlyID)
		if err != nil {
			t.Fatal(err)
		}
		insertDownload(t, db, u2OnlyChs[0].ID, "done", 2)

		assertLibEqual(t, db, u1, &LibraryStats{Manga: 1, Finished: 1, Chapters: 2, Read: 2, Downloaded: 1})
		assertLibEqual(t, db, u2, &LibraryStats{Manga: 2, Finished: 1, Chapters: 3, Read: 2, Downloaded: 2})
	})
}

func benchmarkLibraryStatsFixture(b *testing.B, mangaCount, chaptersPerManga, downloadedPerManga int) (*DB, model.UserID, time.Time) {
	b.Helper()
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(b.TempDir(), "shiki.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	u, err := db.CreateUser(ctx, "bench-lib-user", model.RoleUser, "")
	if err != nil {
		b.Fatal(err)
	}
	endAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if mangaCount == 0 {
		return db, u.ID, endAt
	}
	src, err := db.UpsertSource(ctx, model.Source{Key: "bench-lib-src", Kind: "plugin", Name: "BenchLib"})
	if err != nil {
		b.Fatal(err)
	}
	const spanDays = 90
	startMs := endAt.Add(-spanDays * 24 * time.Hour).UnixMilli()
	spanMs := int64(spanDays * 24 * time.Hour / time.Millisecond)

	err = db.tx(ctx, func(tx *sql.Tx) error {
		insManga, err := tx.PrepareContext(ctx, `INSERT INTO manga (source_id, url, title, status, created_at, fetched_at) VALUES (?, ?, ?, 0, ?, ?)`)
		if err != nil {
			return err
		}
		defer insManga.Close()
		insLib, err := tx.PrepareContext(ctx, `INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insLib.Close()
		insChapter, err := tx.PrepareContext(ctx, `INSERT INTO chapter (manga_id, url, name, number, source_order, uploaded_at, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insChapter.Close()
		insState, err := tx.PrepareContext(ctx, `INSERT INTO chapter_state (user_id, chapter_id, read, last_read_at, updated_at) VALUES (?, ?, 1, ?, ?)`)
		if err != nil {
			return err
		}
		defer insState.Close()
		insDownload, err := tx.PrepareContext(ctx, `INSERT INTO download (chapter_id, state, position, queued_at) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insDownload.Close()
		insEvent, err := tx.PrepareContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES (?, ?, ?, ?, 0)`)
		if err != nil {
			return err
		}
		defer insEvent.Close()

		dlPos := 1
		readPerManga := chaptersPerManga / 2
		for i := range mangaCount {
			mURL := "/benchlib/manga/" + strconv.Itoa(i)
			res, err := insManga.ExecContext(ctx, src, mURL, "BenchLib "+strconv.Itoa(i), startMs, startMs)
			if err != nil {
				return err
			}
			mid, err := res.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := insLib.ExecContext(ctx, u.ID, mid, startMs); err != nil {
				return err
			}
			firstChapterID := int64(0)
			for j := range chaptersPerManga {
				cres, err := insChapter.ExecContext(ctx, mid, mURL+"/ch/"+strconv.Itoa(j), "Ch "+strconv.Itoa(j), float64(j), chaptersPerManga-1-j, startMs, startMs)
				if err != nil {
					return err
				}
				if j == 0 {
					firstChapterID, err = cres.LastInsertId()
					if err != nil {
						return err
					}
				}
			}
			// Mark 50% of chapters read (and every 10th manga fully finished).
			nRead := readPerManga
			if i%10 == 0 {
				nRead = chaptersPerManga
			}
			for j := range nRead {
				cid := firstChapterID + int64(j)
				readAt := startMs + (int64(i*chaptersPerManga+j)*spanMs)/int64(max(mangaCount*chaptersPerManga, 1))
				if _, err := insState.ExecContext(ctx, u.ID, cid, readAt, readAt); err != nil {
					return err
				}
				if j < 5 {
					if _, err := insEvent.ExecContext(ctx, u.ID, cid, readAt, int64(120_000)); err != nil {
						return err
					}
				}
			}
			for j := range min(downloadedPerManga, chaptersPerManga) {
				cid := firstChapterID + int64(j)
				if _, err := insDownload.ExecContext(ctx, cid, "done", dlPos, startMs); err != nil {
					return err
				}
				dlPos++
			}
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	return db, u.ID, endAt
}

func BenchmarkLibraryStats(b *testing.B) {
	ctx := context.Background()
	scales := []struct {
		name               string
		manga              int
		chaptersPerManga   int
		downloadedPerManga int
	}{
		{"empty", 0, 0, 0},
		{"tiny-5m-10c", 5, 10, 2},
		{"typical-100m-100c", 100, 100, 2},
		{"stress-500m-100c", 500, 100, 2},
	}
	for _, sc := range scales {
		b.Run(sc.name, func(b *testing.B) {
			db, uid, endAt := benchmarkLibraryStatsFixture(b, sc.manga, sc.chaptersPerManga, sc.downloadedPerManga)
			since7d := endAt.Add(-7 * 24 * time.Hour)
			b.Run("isolated", func(b *testing.B) {
				b.ResetTimer()
				for range b.N {
					err := db.readTx(ctx, func(tx *sql.Tx) error {
						_, err := libraryStats(ctx, tx, uid)
						return err
					})
					if err != nil {
						b.Fatal(err)
					}
				}
			})
			for _, tc := range []struct {
				name string
				q    StatsQuery
			}{
				{"e2e/all-time", StatsQuery{Top: 10}},
				{"e2e/7d", StatsQuery{Since: since7d, Top: 10}},
			} {
				b.Run(tc.name, func(b *testing.B) {
					b.ResetTimer()
					for range b.N {
						if _, err := db.Stats(ctx, uid, tc.q); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

func TestStatsExcludeSource(t *testing.T) {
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
	localManga := localBooks[0].ID
	localChs, err := f.db.SyncChapters(ctx, localManga, []model.ChapterInfo{{URL: "/local/book/1", Name: "Ch 1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, localManga); err != nil {
		t.Fatal(err)
	}

	readTrue := true
	at := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	if _, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{localChs.IDs[0]}, StatePatch{Read: &readTrue, ReadAt: at}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{f.chapters[0]}, StatePatch{Read: &readTrue, ReadAt: at}); err != nil {
		t.Fatal(err)
	}
	// Mark both local and remote chapter as downloaded.
	if _, err := f.db.w.ExecContext(ctx, `INSERT INTO download (chapter_id, state, position, queued_at) VALUES (?, 'done', 1, 1000), (?, 'done', 2, 1000)`,
		localChs.IDs[0], f.chapters[0]); err != nil {
		t.Fatal(err)
	}

	recordTestReading(t, f.db, f.alice,
		ReadSession{Chapter: f.chapters[0], SessionID: "r1", StartedAt: at, Duration: 4 * time.Minute, EndedAt: at.Add(4 * time.Minute), CompletedAt: at.Add(4 * time.Minute), PageCount: 10, Pages: []PageRange{{0, 6}}},
		ReadSession{Chapter: localChs.IDs[0], SessionID: "l1", StartedAt: at.Add(time.Minute), Duration: 9 * time.Minute, EndedAt: at.Add(10 * time.Minute), CompletedAt: at.Add(10 * time.Minute), PageCount: 10, Pages: []PageRange{{0, 10}}},
	)

	// Mixed work with localManga as primary and f.manga as secondary.
	work, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, localManga, []model.MangaID{localManga, f.manga})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		since time.Time
	}{
		{"all-time", time.Time{}},
		{"windowed", at.Add(-time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := f.db.Stats(ctx, f.alice, StatsQuery{
				Since:         tc.since,
				Top:           10,
				GroupByWork:   true,
				ExcludeSource: localSrc,
			})
			if err != nil {
				t.Fatal(err)
			}
			if st.Library.Manga != 1 || st.Library.Finished != 0 || st.Library.Chapters != 2 || st.Library.Read != 1 || st.Library.Downloaded != 1 {
				t.Fatalf("Library = %+v, want {Manga:1 Finished:0 Chapters:2 Read:1 Downloaded:1}", st.Library)
			}
			if st.Duration != 4*time.Minute || st.Sessions != 1 || st.ChaptersRead != 1 || st.Reading.Completions != 1 || st.Reading.PagesRead != 6 {
				t.Fatalf("reading stats leaked local: dur=%v sessions=%d chRead=%d reading=%+v",
					st.Duration, st.Sessions, st.ChaptersRead, st.Reading)
			}
			if len(st.TopWorks) != 1 || st.TopWorks[0].Work != work.ID || st.TopWorks[0].Manga.ID != f.manga || st.TopWorks[0].Duration != 4*time.Minute {
				t.Fatalf("TopWorks = %+v, want work=%d fallback manga=%d dur=4m", st.TopWorks, work.ID, f.manga)
			}
		})
	}

	// ExcludeSource == 0 retains full local + remote stats and local primary work.
	full, err := f.db.Stats(ctx, f.alice, StatsQuery{Top: 10, GroupByWork: true})
	if err != nil {
		t.Fatal(err)
	}
	if full.Library.Manga != 2 || full.Library.Finished != 1 || full.Library.Downloaded != 2 || full.Duration != 13*time.Minute {
		t.Fatalf("full stats = lib:%+v dur:%v", full.Library, full.Duration)
	}
	if len(full.TopWorks) != 1 || full.TopWorks[0].Manga.ID != localManga {
		t.Fatalf("full TopWorks = %+v, want local primary %d", full.TopWorks, localManga)
	}
}
