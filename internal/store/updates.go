package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// UpdateEntry is a chapter that appeared in a manga of the user's library.
type UpdateEntry struct {
	Manga   model.Manga
	Chapter model.Chapter
	State   model.ChapterState
}

// UpdateCursor continues Updates after the last entry of a page.
type UpdateCursor struct {
	FetchedAt time.Time
	Chapter   model.ChapterID
}

// updatesQuery selects one row more than a page. The page cannot reach past
// the limit+1 newest manga by their latest update, since each of those has an
// update at least as new as the last of them; only chapters from then on are
// read and sorted. Sorting every update of the library made each page of a
// few thousand manga followed for months take hundreds of milliseconds.
func updatesQuery(uid model.UserID, after UpdateCursor, limit int, excludeSource model.SourceID) (string, []any) {
	args := []any{uid}
	var before string
	if !after.FetchedAt.IsZero() {
		// The bound on fetched_at alone lets the index skip to the cursor.
		before = ` AND c.fetched_at <= ?2 AND (c.fetched_at, c.id) < (?2, ?3)`
		args = append(args, after.FetchedAt.UnixMilli(), after.Chapter)
	}
	var excludeJoin, excludeWhere string
	if excludeSource != 0 {
		args = append(args, excludeSource)
		excludeJoin = ` JOIN manga em ON em.id = e.manga_id`
		excludeWhere = fmt.Sprintf(` AND em.source_id <> ?%d`, len(args))
	}
	return `WITH followed AS MATERIALIZED (
			SELECT e.manga_id, max(e.added_at, (SELECT min(f.fetched_at) FROM chapter f WHERE f.manga_id = e.manga_id)) AS since
			FROM library_entry e` + excludeJoin + ` WHERE e.user_id = ?1` + excludeWhere + `
		), latest AS MATERIALIZED (
			SELECT w.manga_id, w.since, (SELECT c.fetched_at FROM chapter c
				WHERE c.manga_id = w.manga_id AND c.fetched_at > w.since AND c.missing_since IS NULL` + before + `
				ORDER BY c.fetched_at DESC LIMIT 1) AS at
			FROM followed w
		), oldest AS MATERIALIZED (
			SELECT coalesce((SELECT at FROM latest WHERE at IS NOT NULL ORDER BY at DESC LIMIT 1 OFFSET ` + strconv.Itoa(limit) + `),
				-9223372036854775808) AS at
		)
		SELECT ` + mangaColumns + `, ` + chapterColumns + `,
			coalesce(s.read, 0), coalesce(s.bookmarked, 0), coalesce(s.last_page, 0), s.last_read_at, s.updated_at
		FROM latest l
		CROSS JOIN chapter c ON c.manga_id = l.manga_id AND c.fetched_at >= max(l.since + 1, (SELECT at FROM oldest))
		CROSS JOIN manga m ON m.id = l.manga_id
		LEFT JOIN chapter_state s ON s.user_id = ?1 AND s.chapter_id = c.id
		WHERE l.at IS NOT NULL AND l.at >= (SELECT at FROM oldest) AND c.missing_since IS NULL` + before + `
		ORDER BY c.fetched_at DESC, c.id DESC LIMIT ` + strconv.Itoa(limit+1), args
}

// Updates lists, newest first, available chapters first seen after their manga
// joined the user's library. The first chapter batch of a manga is never an
// update, even when the manga was added before its chapters were fetched.
func (db *DB) Updates(ctx context.Context, uid model.UserID, after UpdateCursor, limit int) (entries []UpdateEntry, next UpdateCursor, err error) {
	return db.UpdatesExcludingSource(ctx, uid, after, limit, 0)
}

// UpdatesExcludingSource behaves like Updates while excluding any manga
// belonging to excludeSource when excludeSource is non-zero.
func (db *DB) UpdatesExcludingSource(ctx context.Context, uid model.UserID, after UpdateCursor, limit int, excludeSource model.SourceID) (entries []UpdateEntry, next UpdateCursor, err error) {
	if limit <= 0 {
		return nil, next, fmt.Errorf("%w: limit must be positive", model.ErrInvalid)
	}
	q, args := updatesQuery(uid, after, limit, excludeSource)
	rows, err := db.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, next, err
	}
	defer rows.Close()
	for rows.Next() {
		var e UpdateEntry
		var readAt, updated sql.NullInt64
		ms, cs := mangaScan{m: &e.Manga}, chapterScan{c: &e.Chapter}
		dest := append(append(ms.dest(), cs.dest()...), &e.State.Read, &e.State.Bookmarked, &e.State.LastPage, &readAt, &updated)
		if err := rows.Scan(dest...); err != nil {
			return nil, next, err
		}
		if err := ms.finish(); err != nil {
			return nil, next, err
		}
		cs.finish()
		e.State.ChapterID, e.State.LastReadAt, e.State.UpdatedAt = e.Chapter.ID, fromNullMillis(readAt), fromNullMillis(updated)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, next, err
	}
	if len(entries) > limit {
		entries = entries[:limit]
		last := entries[limit-1].Chapter
		next = UpdateCursor{FetchedAt: last.FetchedAt, Chapter: last.ID}
	}
	return entries, next, nil
}
