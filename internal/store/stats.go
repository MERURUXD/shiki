package store

import (
	"cmp"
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
	Since, Until  time.Time
	Offset        time.Duration
	Top           int // how many entries to rank by reading time
	Work          model.WorkID
	Manga         model.MangaID
	Chapter       model.ChapterID
	GroupByWork   bool
	ExcludeSource model.SourceID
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

// libraryChaptersQuery counts listed (non-missing) chapters per library manga
// by walking the user's library_entry primary key in order.
const libraryChaptersQuery = `SELECT e.manga_id, count(c.id)
	FROM library_entry e
	LEFT JOIN chapter c ON c.manga_id = e.manga_id AND c.missing_since IS NULL
	WHERE e.user_id = ?1
	GROUP BY e.manga_id`

// libraryReadQuery counts read, listed chapters per library manga, driven by
// chapter_state's clustered primary key (user_id, chapter_id) so unread
// chapters are never probed.
const libraryReadQuery = `SELECT c.manga_id, count(*)
	FROM chapter_state st
	CROSS JOIN chapter c ON c.id = st.chapter_id AND c.missing_since IS NULL
	CROSS JOIN library_entry e ON e.user_id = st.user_id AND e.manga_id = c.manga_id
	WHERE st.user_id = ?1 AND st.read = 1
	GROUP BY c.manga_id`

// libraryDownloadedQuery counts downloaded, listed chapters in the user's
// library, driven by the download_queue (state, position) covering index so
// non-downloaded chapters are never probed.
const libraryDownloadedQuery = `SELECT count(*)
	FROM download d
	CROSS JOIN chapter c ON c.id = d.chapter_id AND c.missing_since IS NULL
	CROSS JOIN library_entry e ON e.user_id = ?1 AND e.manga_id = c.manga_id
	WHERE d.state = 'done'`

const libraryChaptersExcludingSourceQuery = `SELECT e.manga_id, count(c.id)
	FROM library_entry e
	JOIN manga m ON m.id = e.manga_id AND m.source_id != ?2
	LEFT JOIN chapter c ON c.manga_id = e.manga_id AND c.missing_since IS NULL
	WHERE e.user_id = ?1
	GROUP BY e.manga_id`

const libraryReadExcludingSourceQuery = `SELECT c.manga_id, count(*)
	FROM chapter_state st
	CROSS JOIN chapter c ON c.id = st.chapter_id AND c.missing_since IS NULL
	CROSS JOIN library_entry e ON e.user_id = st.user_id AND e.manga_id = c.manga_id
	CROSS JOIN manga m ON m.id = c.manga_id AND m.source_id != ?2
	WHERE st.user_id = ?1 AND st.read = 1
	GROUP BY c.manga_id`

const libraryDownloadedExcludingSourceQuery = `SELECT count(*)
	FROM download d
	CROSS JOIN chapter c ON c.id = d.chapter_id AND c.missing_since IS NULL
	CROSS JOIN library_entry e ON e.user_id = ?1 AND e.manga_id = c.manga_id
	CROSS JOIN manga m ON m.id = c.manga_id AND m.source_id != ?2
	WHERE d.state = 'done'`

func libraryStats(ctx context.Context, tx *sql.Tx, uid model.UserID) (LibraryStats, error) {
	return libraryStatsExcludingSource(ctx, tx, uid, 0)
}

func libraryStatsExcludingSource(ctx context.Context, tx *sql.Tx, uid model.UserID, excludeSource model.SourceID) (LibraryStats, error) {
	var lib LibraryStats
	var chaptersByManga map[model.MangaID]int

	chaptersQ, readQ, dlQ := libraryChaptersQuery, libraryReadQuery, libraryDownloadedQuery
	args := []any{uid}
	if excludeSource != 0 {
		chaptersQ, readQ, dlQ = libraryChaptersExcludingSourceQuery, libraryReadExcludingSourceQuery, libraryDownloadedExcludingSourceQuery
		args = append(args, excludeSource)
	}

	rows, err := tx.QueryContext(ctx, chaptersQ, args...)
	if err != nil {
		return lib, err
	}
	for rows.Next() {
		var mid model.MangaID
		var n int
		if err := rows.Scan(&mid, &n); err != nil {
			rows.Close()
			return lib, err
		}
		lib.Manga++
		lib.Chapters += n
		if n > 0 {
			if chaptersByManga == nil {
				chaptersByManga = make(map[model.MangaID]int)
			}
			chaptersByManga[mid] = n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return lib, err
	}
	if lib.Chapters == 0 {
		return lib, nil
	}

	rows, err = tx.QueryContext(ctx, readQ, args...)
	if err != nil {
		return lib, err
	}
	for rows.Next() {
		var mid model.MangaID
		var n int
		if err := rows.Scan(&mid, &n); err != nil {
			rows.Close()
			return lib, err
		}
		lib.Read += n
		if total := chaptersByManga[mid]; total > 0 && n == total {
			lib.Finished++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return lib, err
	}

	if err := tx.QueryRowContext(ctx, dlQ, args...).Scan(&lib.Downloaded); err != nil {
		return lib, err
	}
	return lib, nil
}

func readingStats(ctx context.Context, tx *sql.Tx, uid model.UserID, q StatsQuery) (Stats, error) {
	var s Stats
	if q.Work != 0 {
		if err := requireOwnedWork(ctx, tx, uid, q.Work); err != nil {
			return s, err
		}
	}
	var err error
	s.Library, err = libraryStatsExcludingSource(ctx, tx, uid, q.ExcludeSource)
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
	scope, args := statsChapterScope(q, []any{uid, since, until, q.Offset.Milliseconds()})

	days := map[string]*DayStats{}
	day := func(d string) *DayStats {
		if days[d] == nil {
			days[d] = &DayStats{Date: d}
		}
		return days[d]
	}
	ranked, err := s.readingDaysAndRank(ctx, tx, uid, q, since, until, scope, args, day)
	if err != nil {
		return s, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT date((last_read_at + ?4) / 1000.0, 'unixepoch') AS day, count(*)
		FROM chapter_state WHERE user_id = ?1 AND last_read_at >= ?2 AND last_read_at < ?3`+scope+` GROUP BY day`, args...)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var d sql.NullString
		var n int
		if err := rows.Scan(&d, &n); err != nil {
			rows.Close()
			return s, err
		}
		s.ChaptersRead += n
		if d.Valid {
			day(d.String).ChaptersRead = n
		}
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
		var date sql.NullString
		var n int
		var earliest int64
		if err := rows.Scan(&date, &n, &earliest); err != nil {
			rows.Close()
			return s, err
		}
		s.Reading.Completions += n
		if t := fromMillis(earliest); s.FirstCompletedAt.IsZero() || t.Before(s.FirstCompletedAt) {
			s.FirstCompletedAt = t
		}
		if date.Valid {
			day(date.String).Reading.Completions = n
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
	err = s.hydrateRankedExcludingSource(ctx, tx, ranked, q.GroupByWork, q.ExcludeSource)
	return s, err
}

type rankedEntry struct {
	mangaID model.MangaID
	workID  model.WorkID
	ms      float64
}

func compareRanked(a, b rankedEntry) int {
	return cmp.Or(
		cmp.Compare(b.ms, a.ms),
		cmp.Compare(a.workID, b.workID),
		cmp.Compare(a.mangaID, b.mangaID),
	)
}

func statsChapterScope(q StatsQuery, args []any) (string, []any) {
	scope, args := workChapterScope(q.Work, args)
	if q.Manga != 0 {
		args = append(args, q.Manga)
		scope += fmt.Sprintf(" AND chapter_id IN (SELECT id FROM chapter WHERE manga_id = ?%d)", len(args))
	}
	if q.Chapter != 0 {
		args = append(args, q.Chapter)
		scope += fmt.Sprintf(" AND chapter_id = ?%d", len(args))
	}
	if q.ExcludeSource != 0 {
		args = append(args, q.ExcludeSource)
		scope += fmt.Sprintf(" AND chapter_id NOT IN (SELECT ch.id FROM chapter ch JOIN manga mg ON mg.id = ch.manga_id WHERE mg.source_id = ?%d)", len(args))
	}
	return scope, args
}

func (s *Stats) readingDaysAndRank(
	ctx context.Context,
	tx *sql.Tx,
	uid model.UserID,
	q StatsQuery,
	since, until int64,
	scope string,
	args []any,
	day func(string) *DayStats,
) ([]rankedEntry, error) {
	if q.Since.IsZero() {
		return s.readingDaysAndRankAllTime(ctx, tx, uid, q, since, until, day)
	}
	if q.Top <= 0 {
		rows, err := tx.QueryContext(ctx, readingDaysQuery(scope), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var d sql.NullString
			var ms float64
			var n, reported int
			if err := rows.Scan(&d, &ms, &n, &reported); err != nil {
				rows.Close()
				return nil, err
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
		return nil, rows.Err()
	}
	queryArgs := append(slices.Clone(args), q.Top)
	topParam := len(queryArgs)
	excludeParam := 0
	if q.GroupByWork && q.ExcludeSource != 0 {
		queryArgs = append(queryArgs, q.ExcludeSource)
		excludeParam = len(queryArgs)
	}
	rows, err := tx.QueryContext(ctx, readingDaysAndRankQueryWithExclude(scope, q.GroupByWork, topParam, excludeParam), queryArgs...)
	if err != nil {
		return nil, err
	}
	var ranked []rankedEntry
	for rows.Next() {
		var kind int
		var d sql.NullString
		var ms float64
		var a, b int64
		if err := rows.Scan(&kind, &d, &ms, &a, &b); err != nil {
			rows.Close()
			return nil, err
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
	return ranked, rows.Err()
}

// readingAllTimeQuery walks a user's reading events in (chapter_id, read_at,
// imported) order through the read_event_chapter covering index so local
// sessions at or before an imported snapshot are always seen before that
// snapshot. When hasUntil is true, e.read_at < ?2 is pushed down so Until-only
// queries do not stream trailing events; unbounded queries omit it to keep the
// ordered covering scan over read_event_chapter. When withManga is true, CROSS
// JOIN forces chapter lookup by INTEGER PRIMARY KEY (rowid=?).
func readingAllTimeQuery(scope string, withManga, hasUntil bool) string {
	where := `WHERE e.user_id = ?1`
	if hasUntil {
		where += ` AND e.read_at < ?2`
	}
	if !withManga {
		return `SELECT e.chapter_id, e.read_at, e.imported, e.duration_ms
			FROM read_event e
			` + where + scope + `
			ORDER BY e.chapter_id, e.read_at, e.imported`
	}
	return `SELECT e.chapter_id, e.read_at, e.imported, e.duration_ms, c.manga_id
		FROM read_event e
		CROSS JOIN chapter c ON c.id = e.chapter_id
		` + where + scope + `
		ORDER BY e.chapter_id, e.read_at, e.imported`
}

type readingDayAccum struct {
	ms       float64
	sessions int
	reported int
}

const dayMillis = int64(24 * time.Hour / time.Millisecond)

// sqliteDateDay maps (readAt + offsetMs) to an integer day since 1970-01-01
// UTC, returning ok=false when SQLite's date((read_at + offset)/1000.0,
// 'unixepoch') would return NULL (outside 0000-01-01..9999-12-31).
func sqliteDateDay(readAt, offsetMs int64) (int64, bool) {
	if (offsetMs > 0 && readAt > maxMillis-offsetMs) || (offsetMs <= 0 && readAt-maxMillis > -offsetMs) {
		return 0, false
	}
	shifted := readAt + offsetMs
	if shifted < minMillis {
		return 0, false
	}
	dayKey := shifted / dayMillis
	if shifted < 0 && shifted%dayMillis != 0 {
		dayKey--
	}
	return dayKey, true
}

func (s *Stats) readingDaysAndRankAllTime(
	ctx context.Context,
	tx *sql.Tx,
	uid model.UserID,
	q StatsQuery,
	since, until int64,
	day func(string) *DayStats,
) ([]rankedEntry, error) {
	withManga := q.Top > 0
	hasUntil := !q.Until.IsZero()
	args := []any{uid}
	if hasUntil {
		args = append(args, until)
	}
	scope, args := statsChapterScope(q, args)
	rows, err := tx.QueryContext(ctx, readingAllTimeQuery(scope, withManga, hasUntil), args...)
	if err != nil {
		return nil, err
	}
	offsetMs := q.Offset.Milliseconds()
	dayBuckets := map[int64]readingDayAccum{}
	var nullBucket readingDayAccum
	var mangaMs map[model.MangaID]float64
	if withManga {
		mangaMs = map[model.MangaID]float64{}
	}

	var (
		cid        model.ChapterID
		readAt     int64
		imported   int
		durationMs int64
		mangaID    model.MangaID
		curChapter model.ChapterID
		hasChapter bool
		localTotal float64
	)
	for rows.Next() {
		if withManga {
			err = rows.Scan(&cid, &readAt, &imported, &durationMs, &mangaID)
		} else {
			err = rows.Scan(&cid, &readAt, &imported, &durationMs)
		}
		if err != nil {
			rows.Close()
			return nil, err
		}
		if !hasChapter || cid != curChapter {
			curChapter = cid
			hasChapter = true
			localTotal = 0
		}
		if readAt >= until {
			continue
		}
		var counted float64
		if imported == 0 {
			counted = float64(durationMs)
			localTotal += counted
		} else if extra := float64(durationMs) - localTotal; extra > 0 {
			counted = extra
		}
		if readAt < since {
			continue
		}
		if imported == 0 || counted > 0 {
			if dayKey, ok := sqliteDateDay(readAt, offsetMs); ok {
				acc := dayBuckets[dayKey]
				acc.ms += counted
				acc.sessions++
				if imported == 0 {
					acc.reported++
				}
				dayBuckets[dayKey] = acc
			} else {
				nullBucket.ms += counted
				nullBucket.sessions++
				if imported == 0 {
					nullBucket.reported++
				}
			}
		}
		if withManga && counted > 0 {
			mangaMs[mangaID] += counted
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if nullBucket.sessions > 0 {
		s.Duration = addDurations(s.Duration, millisDuration(nullBucket.ms))
		s.Sessions += nullBucket.sessions
		s.Reading.ReportedSessions += nullBucket.reported
	}
	for dayKey, acc := range dayBuckets {
		dur := millisDuration(acc.ms)
		s.Duration = addDurations(s.Duration, dur)
		s.Sessions += acc.sessions
		s.Reading.ReportedSessions += acc.reported
		dateStr := time.Unix(dayKey*86400, 0).UTC().Format(time.DateOnly)
		bucket := day(dateStr)
		bucket.Duration = dur
		bucket.Reading.ReportedSessions = acc.reported
	}

	if !withManga || len(mangaMs) == 0 {
		return nil, nil
	}
	if !q.GroupByWork {
		ranked := make([]rankedEntry, 0, len(mangaMs))
		for mid, ms := range mangaMs {
			ranked = append(ranked, rankedEntry{mangaID: mid, ms: ms})
		}
		slices.SortFunc(ranked, compareRanked)
		if len(ranked) > q.Top {
			ranked = ranked[:q.Top]
		}
		return ranked, nil
	}

	var wrows *sql.Rows
	if q.ExcludeSource != 0 {
		wrows, err = tx.QueryContext(ctx, `SELECT wm.manga_id, wm.work_id, wm.is_primary
			FROM work_member wm JOIN manga m ON m.id = wm.manga_id
			WHERE wm.user_id = ?1 AND m.source_id != ?2
			ORDER BY wm.work_id, wm.is_primary DESC, wm.manga_id`, uid, q.ExcludeSource)
	} else {
		wrows, err = tx.QueryContext(ctx, `SELECT manga_id, work_id, is_primary FROM work_member WHERE user_id = ?1`, uid)
	}
	if err != nil {
		return nil, err
	}
	mangaWork := map[model.MangaID]model.WorkID{}
	workPrimary := map[model.WorkID]model.MangaID{}
	var (
		wMangaID  model.MangaID
		wWorkID   model.WorkID
		isPrimary int
	)
	for wrows.Next() {
		if err := wrows.Scan(&wMangaID, &wWorkID, &isPrimary); err != nil {
			wrows.Close()
			return nil, err
		}
		if _, ok := mangaMs[wMangaID]; ok {
			mangaWork[wMangaID] = wWorkID
		}
		if isPrimary != 0 {
			workPrimary[wWorkID] = wMangaID
		} else if q.ExcludeSource != 0 && workPrimary[wWorkID] == 0 {
			workPrimary[wWorkID] = wMangaID
		}
	}
	wrows.Close()
	if err := wrows.Err(); err != nil {
		return nil, err
	}

	workMs := map[model.WorkID]float64{}
	ranked := make([]rankedEntry, 0, len(mangaMs))
	for mid, ms := range mangaMs {
		if wid := mangaWork[mid]; wid != 0 {
			workMs[wid] += ms
		} else {
			ranked = append(ranked, rankedEntry{mangaID: mid, ms: ms})
		}
	}
	for wid, ms := range workMs {
		ranked = append(ranked, rankedEntry{workID: wid, ms: ms})
	}
	slices.SortFunc(ranked, compareRanked)
	if len(ranked) > q.Top {
		ranked = ranked[:q.Top]
	}
	out := ranked[:0]
	for _, r := range ranked {
		if r.workID != 0 {
			r.mangaID = workPrimary[r.workID]
			if r.mangaID == 0 {
				continue
			}
		}
		out = append(out, r)
	}
	return out, nil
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
// offset from UTC in milliseconds. Used when StatsQuery.Top <= 0 and Since is set.
func readingDaysQuery(scope string) string {
	return `WITH ` + countedEvents(scope) + `
		SELECT date((read_at + ?4) / 1000.0, 'unixepoch') AS day,
		total(duration_ms), count(*), count(*) FILTER (WHERE imported = 0)
		FROM ev WHERE imported = 0 OR duration_ms > 0 GROUP BY day`
}

// readingDaysAndRankQuery computes both daily totals and the top-N ranked
// manga or work IDs from one materialized ev CTE; ?4 is the offset from UTC
// in milliseconds and ?<topParam> is how many ranked entries to return.
// Pre-aggregating ev by chapter_id before CROSS JOIN chapter ensures SQLite
// looks up chapters by INTEGER PRIMARY KEY rather than scanning chapter_manga_fetched.
func readingDaysAndRankQuery(scope string, groupByWork bool, topParam int) string {
	return readingDaysAndRankQueryWithExclude(scope, groupByWork, topParam, 0)
}

func readingDaysAndRankQueryWithExclude(scope string, groupByWork bool, topParam, excludeSourceParam int) string {
	byManga := `SELECT c.manga_id, total(b.chapter_ms) AS ms
		FROM (SELECT chapter_id, total(duration_ms) AS chapter_ms FROM ev GROUP BY chapter_id) b
		CROSS JOIN chapter c ON c.id = b.chapter_id
		GROUP BY c.manga_id`
	days := `SELECT 0, date((read_at + ?4) / 1000.0, 'unixepoch') AS day,
		total(duration_ms), count(*), count(*) FILTER (WHERE imported = 0)
		FROM ev WHERE imported = 0 OR duration_ms > 0 GROUP BY day`
	if !groupByWork {
		return fmt.Sprintf(`WITH `+countedEvents(scope)+`, ranked AS (
			`+byManga+` HAVING total(b.chapter_ms) > 0 ORDER BY ms DESC, c.manga_id LIMIT ?%d)
		`+days+`
		UNION ALL
		SELECT 1, '', ms, manga_id, 0 FROM ranked`, topParam)
	}
	// Keep work IDs and standalone manga IDs in separate grouping keys.
	// Resolve primary manga only for entries that made the ranking.
	if excludeSourceParam != 0 {
		return fmt.Sprintf(`WITH `+countedEvents(scope)+`, ranked AS (
			SELECT wm.work_id, CASE WHEN wm.work_id IS NULL THEN t.manga_id END AS standalone_id, total(t.ms) AS ms
			FROM (`+byManga+`) t
			LEFT JOIN work_member wm ON wm.user_id = ?1 AND wm.manga_id = t.manga_id
			GROUP BY wm.work_id, standalone_id HAVING total(t.ms) > 0
			ORDER BY ms DESC, wm.work_id, standalone_id LIMIT ?%d)
		`+days+`
		UNION ALL
		SELECT 1, '', ms, rep_id, work_id FROM (
			SELECT r.ms,
				CASE WHEN r.work_id IS NOT NULL THEN (
					SELECT p.manga_id FROM work_member p
					JOIN manga pm ON pm.id = p.manga_id
					WHERE p.user_id = ?1 AND p.work_id = r.work_id AND pm.source_id != ?%d
					ORDER BY p.is_primary DESC, p.manga_id LIMIT 1
				) ELSE r.standalone_id END AS rep_id,
				coalesce(r.work_id, 0) AS work_id
			FROM ranked r
		) WHERE rep_id IS NOT NULL`, topParam, excludeSourceParam)
	}
	return fmt.Sprintf(`WITH `+countedEvents(scope)+`, ranked AS (
		SELECT wm.work_id, CASE WHEN wm.work_id IS NULL THEN t.manga_id END AS standalone_id, total(t.ms) AS ms
		FROM (`+byManga+`) t
		LEFT JOIN work_member wm ON wm.user_id = ?1 AND wm.manga_id = t.manga_id
		GROUP BY wm.work_id, standalone_id HAVING total(t.ms) > 0
		ORDER BY ms DESC, wm.work_id, standalone_id LIMIT ?%d)
	`+days+`
	UNION ALL
	SELECT 1, '', r.ms, coalesce(p.manga_id, r.standalone_id), coalesce(r.work_id, 0)
	FROM ranked r
	LEFT JOIN work_member p ON p.user_id = ?1 AND p.work_id = r.work_id AND p.is_primary = 1
	WHERE coalesce(p.manga_id, r.standalone_id) IS NOT NULL`, topParam)
}

func (s *Stats) hydrateRanked(ctx context.Context, tx *sql.Tx, ranked []rankedEntry, groupByWork bool) error {
	return s.hydrateRankedExcludingSource(ctx, tx, ranked, groupByWork, 0)
}

func (s *Stats) hydrateRankedExcludingSource(ctx context.Context, tx *sql.Tx, ranked []rankedEntry, groupByWork bool, excludeSource model.SourceID) error {
	if len(ranked) == 0 {
		return nil
	}
	slices.SortFunc(ranked, compareRanked)
	ids := make([]model.MangaID, len(ranked))
	for i, r := range ranked {
		ids[i] = r.mangaID
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	query := `SELECT ` + mangaColumns + ` FROM manga m WHERE m.id IN (SELECT value FROM json_each(?))`
	args := []any{string(list)}
	if excludeSource != 0 {
		query += ` AND m.source_id != ?`
		args = append(args, excludeSource)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := make(map[model.MangaID]model.Manga, len(ranked))
	for rows.Next() {
		var m model.Manga
		sc := mangaScan{m: &m}
		if err := rows.Scan(sc.dest()...); err != nil {
			return err
		}
		if err := sc.finish(); err != nil {
			return err
		}
		byID[m.ID] = m
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(byID) == 0 {
		return nil
	}
	if groupByWork {
		s.TopWorks = make([]WorkTime, 0, len(ranked))
		for _, r := range ranked {
			m, ok := byID[r.mangaID]
			if !ok {
				continue
			}
			s.TopWorks = append(s.TopWorks, WorkTime{
				Work:      r.workID,
				MangaTime: MangaTime{Manga: m, Duration: millisDuration(r.ms)},
			})
		}
		return nil
	}
	s.TopManga = make([]MangaTime, 0, len(ranked))
	for _, r := range ranked {
		m, ok := byID[r.mangaID]
		if !ok {
			continue
		}
		s.TopManga = append(s.TopManga, MangaTime{Manga: m, Duration: millisDuration(r.ms)})
	}
	return nil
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
		var date sql.NullString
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
		s.Reading.SessionsWithPages++
		s.Reading.PagesRead += n
		if date.Valid {
			bucket := day(date.String)
			bucket.Reading.SessionsWithPages++
			bucket.Reading.PagesRead += n
		}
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
