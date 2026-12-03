package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// ReadSession is a stretch of reading one chapter, as a client reports it.
type ReadSession struct {
	Chapter   model.ChapterID
	StartedAt time.Time
	Duration  time.Duration
}

// RecordReading stores reading sessions for the user. A session already
// stored, known by chapter and start, keeps the longer duration, so a
// client may resend a session as it grows or after a failed upload.
// Sessions of chapters that no longer exist are skipped and counted: an
// offline client must not be stuck on them.
func (db *DB) RecordReading(ctx context.Context, uid model.UserID, sessions []ReadSession) (skipped int, err error) {
	err = db.tx(ctx, func(tx *sql.Tx) error {
		skipped = 0
		st, err := tx.PrepareContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms)
			SELECT ?1, id, ?3, ?4 FROM chapter WHERE id = ?2
			ON CONFLICT (user_id, chapter_id, read_at) WHERE imported = 0
			DO UPDATE SET duration_ms = max(duration_ms, excluded.duration_ms)`)
		if err != nil {
			return err
		}
		defer st.Close()
		for _, s := range sessions {
			res, err := st.ExecContext(ctx, uid, s.Chapter, s.StartedAt.UnixMilli(), s.Duration.Milliseconds())
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
			}
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				skipped++
			}
		}
		return nil
	})
	return skipped, err
}

// StatsQuery bounds the reading part of Stats. Zero times leave a side
// open. Offset is the user's offset from UTC, which decides where a day
// starts.
type StatsQuery struct {
	Since, Until time.Time
	Offset       time.Duration
	Top          int // how many manga to rank by reading time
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
}

type MangaTime struct {
	Manga    model.Manga
	Duration time.Duration
}

type Stats struct {
	Library LibraryStats
	// Reading within the query's bounds: time from reading sessions,
	// chapters from when they were last read.
	Duration     time.Duration
	Sessions     int
	ChaptersRead int
	Days         []DayStats // oldest first, days with reading only
	TopManga     []MangaTime
}

// Stats sums up the user's library and reading.
func (db *DB) Stats(ctx context.Context, uid model.UserID, q StatsQuery) (Stats, error) {
	var s Stats
	err := db.r.QueryRowContext(ctx, `WITH lib AS (
			SELECT c.manga_id, c.id, coalesce(st.read, 0) AS read,
				EXISTS (SELECT 1 FROM download d WHERE d.chapter_id = c.id AND d.state = 'done') AS downloaded
			FROM library_entry e
			JOIN chapter c ON c.manga_id = e.manga_id AND c.missing_since IS NULL
			LEFT JOIN chapter_state st ON st.user_id = e.user_id AND st.chapter_id = c.id
			WHERE e.user_id = ?1)
		SELECT (SELECT count(*) FROM library_entry WHERE user_id = ?1),
			(SELECT count(*) FROM (SELECT manga_id FROM lib GROUP BY manga_id HAVING min(read) = 1)),
			count(*), coalesce(sum(read), 0), coalesce(sum(downloaded), 0)
		FROM lib`, uid).Scan(&s.Library.Manga, &s.Library.Finished, &s.Library.Chapters, &s.Library.Read, &s.Library.Downloaded)
	if err != nil {
		return s, err
	}

	since, until := int64(0), int64(1<<62)
	if !q.Since.IsZero() {
		since = q.Since.UnixMilli()
	}
	if !q.Until.IsZero() {
		until = q.Until.UnixMilli()
	}
	off := q.Offset.Milliseconds()
	days := map[string]*DayStats{}
	var order []string
	day := func(d string) *DayStats {
		if days[d] == nil {
			days[d] = &DayStats{Date: d}
			order = append(order, d)
		}
		return days[d]
	}
	rows, err := db.r.QueryContext(ctx, `SELECT date((read_at + ?4) / 1000, 'unixepoch') AS day, sum(duration_ms), count(*)
		FROM counted_read_event WHERE user_id = ?1 AND read_at >= ?2 AND read_at < ?3
		AND (imported = 0 OR duration_ms > 0)
		GROUP BY day ORDER BY day`, uid, since, until, off)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var d string
		var ms int64
		var n int
		if err := rows.Scan(&d, &ms, &n); err != nil {
			rows.Close()
			return s, err
		}
		day(d).Duration = time.Duration(ms) * time.Millisecond
		s.Duration += time.Duration(ms) * time.Millisecond
		s.Sessions += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}
	rows, err = db.r.QueryContext(ctx, `SELECT date((last_read_at + ?4) / 1000, 'unixepoch') AS day, count(*)
		FROM chapter_state WHERE user_id = ?1 AND last_read_at >= ?2 AND last_read_at < ?3
		GROUP BY day ORDER BY day`, uid, since, until, off)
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
	for _, d := range order {
		s.Days = append(s.Days, *days[d])
	}
	slices.SortFunc(s.Days, func(a, b DayStats) int { return strings.Compare(a.Date, b.Date) })

	if q.Top <= 0 {
		return s, nil
	}
	rows, err = db.r.QueryContext(ctx, `SELECT `+mangaColumns+`, t.ms FROM (
			SELECT c.manga_id, sum(e.duration_ms) AS ms FROM counted_read_event e JOIN chapter c ON c.id = e.chapter_id
			WHERE e.user_id = ?1 AND e.read_at >= ?2 AND e.read_at < ?3
			GROUP BY c.manga_id HAVING ms > 0 ORDER BY ms DESC, c.manga_id LIMIT ?4) t
		JOIN manga m ON m.id = t.manga_id ORDER BY t.ms DESC, m.id`, uid, since, until, q.Top)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var mt MangaTime
		var ms int64
		sc := mangaScan{m: &mt.Manga}
		if err := rows.Scan(append(sc.dest(), &ms)...); err != nil {
			return s, err
		}
		if err := sc.finish(); err != nil {
			return s, err
		}
		mt.Duration = time.Duration(ms) * time.Millisecond
		s.TopManga = append(s.TopManga, mt)
	}
	return s, rows.Err()
}
