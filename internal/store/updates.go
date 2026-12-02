package store

import (
	"context"
	"database/sql"
	"fmt"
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

// Updates lists, newest first, available chapters first seen after their manga
// joined the user's library. The first chapter batch of a manga is never an
// update, even when the manga was added before its chapters were fetched.
func (db *DB) Updates(ctx context.Context, uid model.UserID, after UpdateCursor, limit int) (entries []UpdateEntry, next UpdateCursor, err error) {
	if limit <= 0 {
		return nil, next, fmt.Errorf("%w: limit must be positive", model.ErrInvalid)
	}
	q := `SELECT ` + mangaColumns + `, ` + chapterColumns + `,
			coalesce(s.read, 0), coalesce(s.bookmarked, 0), coalesce(s.last_page, 0), s.last_read_at, s.updated_at
		FROM chapter c
		JOIN library_entry e ON e.user_id = ?1 AND e.manga_id = c.manga_id
		JOIN manga m ON m.id = c.manga_id
		LEFT JOIN chapter_state s ON s.user_id = ?1 AND s.chapter_id = c.id
		WHERE c.missing_since IS NULL AND c.fetched_at > e.added_at
			AND c.fetched_at > (SELECT min(f.fetched_at) FROM chapter f WHERE f.manga_id = c.manga_id)`
	args := []any{uid}
	if !after.FetchedAt.IsZero() {
		q += ` AND (c.fetched_at, c.id) < (?2, ?3)`
		args = append(args, after.FetchedAt.UnixMilli(), after.Chapter)
	}
	q += fmt.Sprintf(` ORDER BY c.fetched_at DESC, c.id DESC LIMIT %d`, limit+1)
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
