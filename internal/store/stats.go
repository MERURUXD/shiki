package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// StatsQuery bounds the reading part of Stats. Zero times leave a side
// open. Offset is the user's offset from UTC, which decides where a day
// starts.
type StatsQuery struct {
	Since, Until time.Time
	Offset       time.Duration
	Top          int // how many entries to rank by reading time
	Work         model.WorkID
	Manga        model.MangaID
	Chapter      model.ChapterID
	GroupByWork  bool
}

type LibraryStats struct {
	Manga, Finished int // finished: every listed chapter read
	Chapters, Read  int
	Downloaded      int
}

type DayStats struct {
	Date         string // YYYY-MM-DD in the user's offset
	Duration     time.Duration
	ChaptersRead int
	Reading      ReadingActivity
}

type ReadingActivity struct {
	ReportedSessions  int
	SessionsWithPages int
	PagesRead         int64
	Completions       int
}

type MangaTime struct {
	Manga    model.Manga
	Duration time.Duration
}

type WorkTime struct {
	Work model.WorkID
	MangaTime
}

type Stats struct {
	Library LibraryStats
	// Reading within the query's bounds: time from reading sessions,
	// chapters from when they were last read.
	Duration         time.Duration
	Sessions         int
	ChaptersRead     int
	Days             []DayStats // oldest first, days with reading only
	TopManga         []MangaTime
	TopWorks         []WorkTime
	Reading          ReadingActivity
	UniquePages      int64
	FirstCompletedAt time.Time
}

// Stats sums up the user's library and reading.
func (db *DB) Stats(ctx context.Context, uid model.UserID, q StatsQuery) (Stats, error) {
	var s Stats
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		s, err = readingStats(ctx, tx, uid, q)
		return err
	})
	return s, err
}

// libraryStatsQuery counts the library in one pass over its chapters, a
// manga at a time. A manga without listed chapters joins one row without a
// chapter, so it counts as a manga but not as finished.
const libraryStatsQuery = `SELECT count(*), coalesce(sum(lowest = 1), 0), coalesce(sum(n), 0),
		coalesce(sum(read), 0), coalesce(sum(downloaded), 0)
	FROM (SELECT count(c.id) AS n, sum(coalesce(st.read, 0)) AS read,
			min(coalesce(st.read, 0)) AS lowest,
			sum(EXISTS (SELECT 1 FROM download d WHERE d.chapter_id = c.id AND d.state = 'done')) AS downloaded
		FROM library_entry e
		LEFT JOIN chapter c ON c.manga_id = e.manga_id AND c.missing_since IS NULL
		LEFT JOIN chapter_state st ON st.user_id = e.user_id AND st.chapter_id = c.id
		WHERE e.user_id = ?1 GROUP BY e.manga_id)`

func readingStats(ctx context.Context, tx *sql.Tx, uid model.UserID, q StatsQuery) (Stats, error) {
	var s Stats
	if q.Work != 0 {
		if err := requireOwnedWork(ctx, tx, uid, q.Work); err != nil {
			return s, err
		}
	}
	err := tx.QueryRowContext(ctx, libraryStatsQuery, uid).Scan(&s.Library.Manga, &s.Library.Finished, &s.Library.Chapters, &s.Library.Read, &s.Library.Downloaded)
	if err != nil {
		return s, err
	}

	since, until := int64(0), int64(1<<62)
	if !q.Since.IsZero() {
		since = readingBound(q.Since)
	}
	if !q.Until.IsZero() {
		until = readingBound(q.Until)
	}
	scope, args := workChapterScope(q.Work, []any{uid, since, until, q.Offset.Milliseconds()})
	if q.Manga != 0 {
		args = append(args, q.Manga)
		scope += fmt.Sprintf(" AND chapter_id IN (SELECT id FROM chapter WHERE manga_id = ?%d)", len(args))
	}
	if q.Chapter != 0 {
		args = append(args, q.Chapter)
		scope += fmt.Sprintf(" AND chapter_id = ?%d", len(args))
	}

	days := map[string]*DayStats{}
	day := func(d string) *DayStats {
		if days[d] == nil {
			days[d] = &DayStats{Date: d}
		}
		return days[d]
	}
	rows, err := tx.QueryContext(ctx, readingDaysQuery(scope), args...)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var d string
		var ms float64
		var n, reported int
		if err := rows.Scan(&d, &ms, &n, &reported); err != nil {
			rows.Close()
			return s, err
		}
		bucket := day(d)
		bucket.Duration = millisDuration(ms)
		bucket.Reading.ReportedSessions = reported
		s.Duration = addDurations(s.Duration, bucket.Duration)
		s.Sessions += n
		s.Reading.ReportedSessions += reported
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT date((last_read_at + ?4) / 1000.0, 'unixepoch') AS day, count(*)
		FROM chapter_state WHERE user_id = ?1 AND last_read_at >= ?2 AND last_read_at < ?3`+scope+` GROUP BY day`, args...)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var d string
		var n int
		if err := rows.Scan(&d, &n); err != nil {
			rows.Close()
			return s, err
		}
		day(d).ChaptersRead = n
		s.ChaptersRead += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	rows, err = tx.QueryContext(ctx, `SELECT date((completed_at + ?4) / 1000.0, 'unixepoch') AS day, count(*), min(completed_at)
		FROM read_event WHERE user_id = ?1 AND completed_at >= ?2 AND completed_at < ?3`+scope+` GROUP BY day`, args...)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var date string
		var n int
		var earliest int64
		if err := rows.Scan(&date, &n, &earliest); err != nil {
			rows.Close()
			return s, err
		}
		day(date).Reading.Completions = n
		s.Reading.Completions += n
		if t := fromMillis(earliest); s.FirstCompletedAt.IsZero() || t.Before(s.FirstCompletedAt) {
			s.FirstCompletedAt = t
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	if err := s.countReadingPages(ctx, tx, scope, args, day); err != nil {
		return s, err
	}
	for _, d := range days {
		s.Days = append(s.Days, *d)
	}
	slices.SortFunc(s.Days, func(a, b DayStats) int { return strings.Compare(a.Date, b.Date) })

	if q.Top <= 0 {
		return s, nil
	}
	args[3] = q.Top
	err = s.rankReading(ctx, tx, scope, args, q.GroupByWork)
	return s, err
}

// countedEvents defines ev, the period's events with the reading time
// counted_read_event gives them. Materialized, the local sessions taken off
// an imported event are summed once per event rather than once for each
// place a query reads its duration.
func countedEvents(scope string) string {
	return `ev AS MATERIALIZED (SELECT chapter_id, read_at, imported, duration_ms FROM counted_read_event
		WHERE user_id = ?1 AND read_at >= ?2 AND read_at < ?3` + scope + `)`
}

// readingDaysQuery sums the reading time and sessions of each day; ?4 is the
// offset from UTC in milliseconds.
func readingDaysQuery(scope string) string {
	return `WITH ` + countedEvents(scope) + `
		SELECT date((read_at + ?4) / 1000.0, 'unixepoch') AS day,
		total(duration_ms), count(*), count(*) FILTER (WHERE imported = 0)
		FROM ev WHERE imported = 0 OR duration_ms > 0 GROUP BY day`
}

// rankQuery ranks manga, or works and standalone manga, by reading time;
// ?4 is how many to return.
func rankQuery(scope string, groupByWork bool) string {
	byManga := `SELECT c.manga_id, total(e.duration_ms) AS ms FROM ev e JOIN chapter c ON c.id = e.chapter_id
		GROUP BY c.manga_id`
	query := `WITH ` + countedEvents(scope) + `
		SELECT ` + mangaColumns + `, t.ms, 0 FROM (` + byManga + `
		HAVING ms > 0 ORDER BY ms DESC, c.manga_id LIMIT ?4) t
		JOIN manga m ON m.id = t.manga_id ORDER BY t.ms DESC, m.id`
	if groupByWork {
		// Keep work IDs and standalone manga IDs in separate grouping keys.
		// Resolve primary manga only for entries that made the ranking.
		query = `WITH ` + countedEvents(scope) + `, ranked AS (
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
	return query
}

func (s *Stats) rankReading(ctx context.Context, tx *sql.Tx, scope string, args []any, groupByWork bool) error {
	rows, err := tx.QueryContext(ctx, rankQuery(scope, groupByWork), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rank WorkTime
		var ms float64
		sc := mangaScan{m: &rank.Manga}
		if err := rows.Scan(append(sc.dest(), &ms, &rank.Work)...); err != nil {
			return err
		}
		if err := sc.finish(); err != nil {
			return err
		}
		rank.Duration = millisDuration(ms)
		if groupByWork {
			s.TopWorks = append(s.TopWorks, rank)
		} else {
			s.TopManga = append(s.TopManga, rank.MangaTime)
		}
	}
	return rows.Err()
}

// readingPagesQuery lists the period's sessions that recorded pages, one
// chapter at a time.
func readingPagesQuery(scope string) string {
	return `SELECT chapter_id, date((read_at + ?4) / 1000.0, 'unixepoch'), pages
		FROM read_event WHERE user_id = ?1 AND read_at >= ?2 AND read_at < ?3 AND pages IS NOT NULL` + scope + `
		ORDER BY chapter_id`
}

// Count one chapter at a time so Go holds only one session's ranges and
// one chapter's coverage, even for an all-time report.
func (s *Stats) countReadingPages(ctx context.Context, tx *sql.Tx, scope string, args []any, day func(string) *DayStats) error {
	rows, err := tx.QueryContext(ctx, readingPagesQuery(scope), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var chapter model.ChapterID
	var covered []uint64
	for rows.Next() {
		var nextChapter model.ChapterID
		var date string
		var pages []byte
		if err := rows.Scan(&nextChapter, &date, &pages); err != nil {
			return err
		}
		if nextChapter != chapter {
			clear(covered)
			chapter = nextChapter
		}
		var ranges []PageRange
		if err := json.Unmarshal(pages, &ranges); err != nil {
			return fmt.Errorf("decode stored reading pages: %w", err)
		}
		var n int64
		for _, r := range ranges {
			n += int64(r.End - r.Start)
			first, last := r.Start/64, (r.End-1)/64
			if last >= len(covered) {
				covered = append(covered, make([]uint64, last+1-len(covered))...)
			}
			for word := first; word <= last; word++ {
				start, end := max(r.Start-word*64, 0), min(r.End-word*64, 64)
				mask := (^uint64(0) << start) & (^uint64(0) >> (64 - end))
				s.UniquePages += int64(bits.OnesCount64(mask &^ covered[word]))
				covered[word] |= mask
			}
		}
		bucket := day(date)
		bucket.Reading.SessionsWithPages++
		bucket.Reading.PagesRead += n
		s.Reading.SessionsWithPages++
		s.Reading.PagesRead += n
	}
	return rows.Err()
}

// millisDuration converts a total of milliseconds summed in SQL, where
// total() cannot overflow, to a Duration that stops at its limits instead
// of wrapping around.
func millisDuration(ms float64) time.Duration {
	const limit = float64(math.MaxInt64 / int64(time.Millisecond))
	switch {
	case ms > limit:
		return math.MaxInt64
	case ms < -limit:
		return math.MinInt64
	}
	return time.Duration(ms) * time.Millisecond
}

// addDurations adds a duration to a non-negative total, stopping at the largest
// Duration.
func addDurations(a, b time.Duration) time.Duration {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
