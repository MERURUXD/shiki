package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// ReadSession is a stretch of reading one chapter, as a client reports it.
type ReadSession struct {
	Chapter     model.ChapterID
	StartedAt   time.Time
	Duration    time.Duration
	SessionID   string
	EndedAt     time.Time
	CompletedAt time.Time
	PageCount   int         // zero when unknown
	Pages       []PageRange // nil when unknown
}

// PageRange covers zero-based indexes in [Start, End).
type PageRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

type ReadingQuery struct {
	Since, Until  time.Time
	Work          model.WorkID
	Manga         model.MangaID
	Chapter       model.ChapterID
	Before        ReadingCursor
	Limit         int
	ExcludeSource model.SourceID
}

type ReadingCursor struct {
	StartedAt time.Time
	ID        int64
}

type ReadingEntry struct {
	ReadSession
	Manga  model.MangaID
	Source model.SourceID
}

type readingEvent struct {
	ReadSession
	id               int64
	reportedDuration time.Duration
	legacyDuration   time.Duration
}

const readingEventColumns = `e.id, e.chapter_id, e.read_at, e.duration_ms, e.session_id,
	e.ended_at, e.completed_at, e.page_count, e.pages,
	e.reported_duration_ms, e.legacy_duration_ms`

const matchReportedChapter = `(e.chapter_id = ?3 OR EXISTS (
	SELECT 1 FROM json_each(e.prior_chapters) WHERE value = ?3))`

func (e *readingEvent) scan(row interface{ Scan(...any) error }, extra ...any) error {
	var started, duration int64
	var ended, completed, count, reported, legacy sql.NullInt64
	var sessionID, pages sql.NullString
	dest := []any{&e.id, &e.Chapter, &started, &duration, &sessionID,
		&ended, &completed, &count, &pages, &reported, &legacy}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return err
	}
	e.StartedAt = fromMillis(started)
	e.Duration = time.Duration(duration) * time.Millisecond
	e.SessionID = sessionID.String
	e.EndedAt, e.CompletedAt = fromNullMillis(ended), fromNullMillis(completed)
	e.PageCount = int(count.Int64)
	e.reportedDuration = time.Duration(reported.Int64) * time.Millisecond
	e.legacyDuration = time.Duration(legacy.Int64) * time.Millisecond
	if pages.Valid {
		return json.Unmarshal([]byte(pages.String), &e.Pages)
	}
	return nil
}

// RecordReading merges the user's cumulative reports in one transaction.
// Sessions of removed chapters are skipped unless a stored report can
// be followed to its current chapter.
func (db *DB) RecordReading(ctx context.Context, uid model.UserID, sessions []ReadSession) (skipped int, err error) {
	err = db.tx(ctx, func(tx *sql.Tx) error {
		for _, s := range sessions {
			missing, err := recordReading(ctx, tx, uid, s)
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
			}
			if err != nil {
				return err
			}
			if missing {
				skipped++
			}
		}
		return nil
	})
	return skipped, err
}

func recordReading(ctx context.Context, tx *sql.Tx, uid model.UserID, report ReadSession) (bool, error) {
	if report.SessionID == "" {
		return recordLegacyReading(ctx, tx, uid, report)
	}
	started := report.StartedAt.UnixMilli()
	var event readingEvent
	var matchesChapter bool
	err := event.scan(tx.QueryRowContext(ctx, `SELECT `+readingEventColumns+`, `+matchReportedChapter+`
		FROM read_event e WHERE e.user_id = ?1 AND e.session_id = ?2`,
		uid, report.SessionID, report.Chapter), &matchesChapter)
	switch {
	case err == nil:
		if started != event.StartedAt.UnixMilli() || !matchesChapter {
			return false, fmt.Errorf("%w: reading session started at a different time or chapter", model.ErrConflict)
		}
	case errors.Is(err, sql.ErrNoRows):
		var ms int64
		var matches int
		event.Chapter = report.Chapter
		err = tx.QueryRowContext(ctx, `SELECT e.id, e.chapter_id, e.duration_ms, count(*) OVER () FROM read_event e
			WHERE e.user_id = ?1 AND e.read_at = ?2 AND e.imported = 0 AND e.session_id IS NULL AND `+matchReportedChapter+` LIMIT 1`,
			uid, started, report.Chapter).Scan(&event.id, &event.Chapter, &ms, &matches)
		switch {
		case err == nil && matches > 1:
			return false, fmt.Errorf("%w: multiple legacy records match the reading session", model.ErrConflict)
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
		event.StartedAt, event.SessionID = report.StartedAt, report.SessionID
		event.legacyDuration = time.Duration(ms) * time.Millisecond
	default:
		return false, err
	}

	if err := event.merge(report); err != nil {
		return false, err
	}
	var pages any
	if event.Pages != nil {
		raw, err := json.Marshal(event.Pages)
		if err != nil {
			return false, err
		}
		pages = string(raw)
	}
	var count any
	if event.PageCount != 0 {
		count = event.PageCount
	}
	fields := []any{event.SessionID, event.Duration.Milliseconds(), nullMillis(event.EndedAt),
		nullMillis(event.CompletedAt), count, pages, event.reportedDuration.Milliseconds(), event.legacyDuration.Milliseconds()}
	if event.id != 0 {
		_, err := tx.ExecContext(ctx, `UPDATE read_event SET session_id = ?, duration_ms = ?, ended_at = ?,
			completed_at = ?, page_count = ?, pages = ?, reported_duration_ms = ?,
			legacy_duration_ms = nullif(?, 0) WHERE id = ?`, append(fields, event.id)...)
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO read_event
		(session_id, duration_ms, ended_at, completed_at, page_count, pages,
			reported_duration_ms, legacy_duration_ms, user_id, read_at, chapter_id)
		SELECT ?, ?, ?, ?, ?, ?, ?, nullif(?, 0), ?, ?, id FROM chapter WHERE id = ?`, append(fields, uid, started, report.Chapter)...)
	return readingChapterMissing(res, err)
}

func recordLegacyReading(ctx context.Context, tx *sql.Tx, uid model.UserID, report ReadSession) (bool, error) {
	started, duration := report.StartedAt.UnixMilli(), report.Duration.Milliseconds()
	var identified, matches int
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT count(session_id), count(*),
		coalesce(max(id) FILTER (WHERE session_id IS NOT NULL), max(id), 0)
		FROM read_event e WHERE e.user_id = ?1 AND e.read_at = ?2 AND e.imported = 0 AND `+matchReportedChapter,
		uid, started, report.Chapter).Scan(&identified, &matches, &id); err != nil {
		return false, err
	}
	if identified > 1 || (identified == 0 && matches > 1) {
		return false, nil
	}
	if id != 0 {
		_, err := tx.ExecContext(ctx, `UPDATE read_event SET
			duration_ms = max(duration_ms, coalesce(min(?2, ended_at - read_at), ?2)),
			legacy_duration_ms = CASE WHEN session_id IS NOT NULL
				THEN nullif(max(coalesce(legacy_duration_ms, 0), ?2), 0) END
			WHERE id = ?1`, id, duration)
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms)
		SELECT ?, id, ?, ? FROM chapter WHERE id = ?`, uid, started, duration, report.Chapter)
	return readingChapterMissing(res, err)
}

func readingChapterMissing(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 0, err
}

func (e *readingEvent) merge(report ReadSession) error {
	if report.PageCount != 0 && e.PageCount != 0 && report.PageCount != e.PageCount {
		return fmt.Errorf("%w: reading session page count changed", model.ErrConflict)
	}
	e.PageCount = max(e.PageCount, report.PageCount)
	e.Pages = unionPageRanges(e.Pages, report.Pages)
	if e.PageCount != 0 && len(e.Pages) != 0 && e.Pages[len(e.Pages)-1].End > e.PageCount {
		return fmt.Errorf("%w: reading session pages exceed page count", model.ErrConflict)
	}
	if report.EndedAt.After(e.EndedAt) {
		e.EndedAt = report.EndedAt
	}
	if !report.CompletedAt.IsZero() && (e.CompletedAt.IsZero() || report.CompletedAt.Before(e.CompletedAt)) {
		e.CompletedAt = report.CompletedAt
	}
	e.reportedDuration = max(e.reportedDuration, report.Duration)
	if !e.EndedAt.IsZero() {
		if !e.CompletedAt.IsZero() && e.CompletedAt.UnixMilli() > e.EndedAt.UnixMilli() {
			return fmt.Errorf("%w: reading session completion is after its end", model.ErrConflict)
		}
		elapsed := e.EndedAt.UnixMilli() - e.StartedAt.UnixMilli()
		if e.reportedDuration.Milliseconds() > elapsed {
			return fmt.Errorf("%w: reading session duration exceeds its elapsed time", model.ErrConflict)
		}
		// Limit the legacy contribution to the wall-clock interval. Keep
		// the original report so a later end can recover more of it.
		e.Duration = max(e.reportedDuration, time.Duration(min(e.legacyDuration.Milliseconds(), elapsed))*time.Millisecond)
	} else {
		e.Duration = max(e.reportedDuration, e.legacyDuration)
	}
	return nil
}

func unionPageRanges(a, b []PageRange) []PageRange {
	if a == nil && b == nil {
		return nil
	}
	ranges := make([]PageRange, 0, len(a)+len(b))
	ranges = append(ranges, a...)
	ranges = append(ranges, b...)
	slices.SortFunc(ranges, func(a, b PageRange) int { return cmp.Compare(a.Start, b.Start) })
	n := 0
	for _, r := range ranges {
		if n > 0 && r.Start <= ranges[n-1].End {
			ranges[n-1].End = max(ranges[n-1].End, r.End)
		} else {
			ranges[n] = r
			n++
		}
	}
	return ranges[:n]
}

// ReadingSessions lists local reports newest first, with an inclusive
// Since and exclusive Until. A zero cursor means there is no next page.
func (db *DB) ReadingSessions(ctx context.Context, uid model.UserID, q ReadingQuery) ([]ReadingEntry, ReadingCursor, error) {
	if q.Limit <= 0 {
		return nil, ReadingCursor{}, fmt.Errorf("%w: limit must be positive", model.ErrInvalid)
	}
	if q.Work == 0 {
		return readingSessions(ctx, db.r, uid, q)
	}
	var entries []ReadingEntry
	var next ReadingCursor
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		if err := requireOwnedWork(ctx, tx, uid, q.Work); err != nil {
			return err
		}
		var err error
		entries, next, err = readingSessions(ctx, tx, uid, q)
		return err
	})
	return entries, next, err
}

func readingSessions(ctx context.Context, db querier, uid model.UserID, q ReadingQuery) ([]ReadingEntry, ReadingCursor, error) {
	scope, args := workChapterScope(q.Work, []any{uid})
	query := `SELECT ` + readingEventColumns + `, c.manga_id, m.source_id
		FROM read_event e JOIN chapter c ON c.id = e.chapter_id JOIN manga m ON m.id = c.manga_id
		WHERE e.user_id = ?1 AND e.imported = 0` + scope
	if !q.Since.IsZero() {
		query += ` AND e.read_at >= ?`
		args = append(args, readingBound(q.Since))
	}
	if !q.Until.IsZero() {
		query += ` AND e.read_at < ?`
		args = append(args, readingBound(q.Until))
	}
	if q.Manga != 0 {
		query += ` AND c.manga_id = ?`
		args = append(args, q.Manga)
	}
	if q.Chapter != 0 {
		query += ` AND e.chapter_id = ?`
		args = append(args, q.Chapter)
	}
	if q.ExcludeSource != 0 {
		query += ` AND m.source_id != ?`
		args = append(args, q.ExcludeSource)
	}
	if !q.Before.StartedAt.IsZero() {
		query += ` AND (e.read_at, e.id) < (?, ?)`
		args = append(args, q.Before.StartedAt.UnixMilli(), q.Before.ID)
	}
	query += ` ORDER BY e.read_at DESC, e.id DESC LIMIT ?`
	args = append(args, int64(q.Limit)+1)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, ReadingCursor{}, err
	}
	defer rows.Close()
	var entries []ReadingEntry
	var cursor ReadingCursor
	for rows.Next() {
		if len(entries) == q.Limit {
			return entries, cursor, nil
		}
		var e readingEvent
		var entry ReadingEntry
		if err := e.scan(rows, &entry.Manga, &entry.Source); err != nil {
			return nil, ReadingCursor{}, err
		}
		entry.ReadSession = e.ReadSession
		entries = append(entries, entry)
		cursor = ReadingCursor{StartedAt: e.StartedAt, ID: e.id}
	}
	return entries, ReadingCursor{}, rows.Err()
}

// requireOwnedWork runs in the activity query's snapshot, including when
// the caller's filters select no activity.
func requireOwnedWork(ctx context.Context, tx *sql.Tx, uid model.UserID, work model.WorkID) error {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work WHERE user_id = ? AND id = ?)`, uid, work).Scan(&exists)
	if err == nil && !exists {
		return model.ErrNotFound
	}
	return err
}

// workChapterScope uses the caller's user ID at ?1 and matches actual
// chapter IDs without mapping reading to the work's primary manga.
func workChapterScope(work model.WorkID, args []any) (string, []any) {
	if work == 0 {
		return "", args
	}
	args = append(args, work)
	return fmt.Sprintf(` AND chapter_id IN (
		SELECT ch.id FROM work_member wm JOIN chapter ch ON ch.manga_id = wm.manga_id
		WHERE wm.user_id = ?1 AND wm.work_id = ?%d)`, len(args)), args
}

// The same integer bound works for >= since and < until. A fractional
// millisecond lies strictly between its floor and ceiling in storage.
func readingBound(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.Nanosecond()%int(time.Millisecond) != 0 {
		ms++
	}
	return ms
}

// moveReadingEvents keeps identified rows in place and reconciles legacy
// collisions after all source chapters for this destination have moved.
func moveReadingEvents(ctx context.Context, tx *sql.Tx, uid *model.UserID, to int64, chapters ...int64) error {
	movedLocal := false
	for _, from := range chapters {
		for _, q := range []string{
			// Imported events are cumulative snapshots for the chapter.
			`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported)
				SELECT user_id, ?2, read_at, duration_ms, 1 FROM read_event
				WHERE chapter_id = ?1 AND imported = 1 AND (?3 IS NULL OR user_id = ?3)
				ON CONFLICT (user_id, chapter_id) WHERE imported = 1 DO UPDATE SET
					read_at = max(read_at, excluded.read_at), duration_ms = max(duration_ms, excluded.duration_ms)`,
			`DELETE FROM read_event WHERE chapter_id = ?1 AND imported = 1 AND (?3 IS NULL OR user_id = ?3)`,
			`UPDATE read_event AS dst SET duration_ms = max(dst.duration_ms, src.duration_ms),
				prior_chapters = (SELECT json_group_array(value) FROM (
					SELECT value FROM json_each(dst.prior_chapters)
					UNION SELECT value FROM json_each(src.prior_chapters)
					UNION SELECT ?1))
				FROM read_event AS src WHERE src.chapter_id = ?1 AND dst.chapter_id = ?2
				AND src.user_id = dst.user_id AND src.read_at = dst.read_at
				AND src.imported = 0 AND src.session_id IS NULL AND dst.imported = 0 AND dst.session_id IS NULL
				AND (?3 IS NULL OR src.user_id = ?3)`,
			`DELETE FROM read_event AS src WHERE chapter_id = ?1 AND imported = 0 AND session_id IS NULL
				AND (?3 IS NULL OR user_id = ?3) AND EXISTS (
					SELECT 1 FROM read_event dst WHERE dst.chapter_id = ?2 AND dst.user_id = src.user_id
					AND dst.read_at = src.read_at AND dst.imported = 0 AND dst.session_id IS NULL)`,
		} {
			if _, err := tx.ExecContext(ctx, q, from, to, uid); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE read_event SET chapter_id = ?2,
			prior_chapters = (SELECT json_group_array(value) FROM (
				SELECT value FROM json_each(prior_chapters) UNION SELECT ?1))
			WHERE chapter_id = ?1 AND imported = 0 AND (?3 IS NULL OR user_id = ?3)`, from, to, uid)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		movedLocal = movedLocal || n != 0
	}
	if !movedLocal {
		return nil
	}
	const soleMatches = `WITH matches AS (
		SELECT l.id AS legacy, min(i.id) AS identified, l.duration_ms AS duration, l.prior_chapters
		FROM read_event l JOIN read_event i
			ON i.user_id = l.user_id AND i.chapter_id = l.chapter_id AND i.read_at = l.read_at
		WHERE l.chapter_id = ?1 AND l.imported = 0 AND l.session_id IS NULL
			AND i.imported = 0 AND i.session_id IS NOT NULL AND (?2 IS NULL OR l.user_id = ?2)
		GROUP BY l.id HAVING count(*) = 1
	) `
	if _, err := tx.ExecContext(ctx, soleMatches+`UPDATE read_event AS e
		SET duration_ms = max(e.duration_ms, coalesce(min(matches.duration, e.ended_at - e.read_at), matches.duration)),
			legacy_duration_ms = nullif(max(coalesce(e.legacy_duration_ms, 0), matches.duration), 0),
			prior_chapters = (SELECT json_group_array(value) FROM (
				SELECT value FROM json_each(e.prior_chapters)
				UNION SELECT value FROM json_each(matches.prior_chapters)))
		FROM matches WHERE e.id = matches.identified`, to, uid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, soleMatches+`DELETE FROM read_event WHERE id IN (SELECT legacy FROM matches)`, to, uid)
	return err
}
