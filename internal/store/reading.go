package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// StatePatch changes selected fields of chapter states; nil fields are left
// as they are. A non-zero ReadAt records a read at that time; a read
// older than the stored one keeps the stored time and page.
type StatePatch struct {
	Read       *bool
	Bookmarked *bool
	LastPage   *int
	ReadAt     time.Time
}

// PatchChapterStates applies patch to each chapter's state for the user,
// creating states as needed.
func (db *DB) PatchChapterStates(ctx context.Context, uid model.UserID, chapters []model.ChapterID, p StatePatch) error {
	return db.patchChapterStates(ctx, uid, chapters, p, nil)
}

type MangaUnread struct {
	ID     model.MangaID
	Unread int
}

// PatchChapterStatesAndCount reads the resulting unread counts in the
// write transaction, so a read failure rolls the patch back.
func (db *DB) PatchChapterStatesAndCount(ctx context.Context, uid model.UserID, chapters []model.ChapterID, p StatePatch) ([]MangaUnread, error) {
	var counts []MangaUnread
	err := db.patchChapterStates(ctx, uid, chapters, p, func(tx *sql.Tx) error {
		list, err := json.Marshal(chapters)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT m.id, `+unreadCount+`
			FROM manga m WHERE m.id IN (SELECT manga_id FROM chapter WHERE id IN (SELECT value FROM json_each(?2)))
			ORDER BY m.id`, uid, string(list))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m MangaUnread
			if err := rows.Scan(&m.ID, &m.Unread); err != nil {
				return err
			}
			counts = append(counts, m)
		}
		return rows.Err()
	})
	return counts, err
}

func (db *DB) patchChapterStates(ctx context.Context, uid model.UserID, chapters []model.ChapterID, p StatePatch, after func(*sql.Tx) error) error {
	if p.LastPage != nil && *p.LastPage < 0 {
		return fmt.Errorf("%w: negative page", model.ErrInvalid)
	}
	if len(chapters) == 0 {
		return nil
	}
	set := []string{"updated_at = excluded.updated_at"}
	if p.Read != nil {
		set = append(set, "read = excluded.read")
	}
	if p.Bookmarked != nil {
		set = append(set, "bookmarked = excluded.bookmarked")
	}
	// Devices upload reads late and out of order. A read older than the
	// one stored neither moves the chapter back in history nor rewinds
	// its page; patches without a read time, such as marking unread,
	// apply as they are. SET sees the stored row, before this update.
	switch {
	case p.LastPage != nil && !p.ReadAt.IsZero():
		set = append(set, "last_page = CASE WHEN last_read_at > excluded.last_read_at THEN last_page ELSE excluded.last_page END")
	case p.LastPage != nil:
		set = append(set, "last_page = excluded.last_page")
	}
	if !p.ReadAt.IsZero() {
		set = append(set, "last_read_at = max(coalesce(last_read_at, 0), excluded.last_read_at)")
	}
	q := `INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, max(?7, coalesce((SELECT missing_since + 1 FROM chapter WHERE id = ?2), 0)))
		ON CONFLICT (user_id, chapter_id) DO UPDATE SET ` + strings.Join(set, ", ")
	read, bookmarked, page := deref(p.Read), deref(p.Bookmarked), deref(p.LastPage)
	return db.tx(ctx, func(tx *sql.Tx) error {
		// Taken with the write lock held and kept above missing_since, so a
		// refresh can tell this write from one before the chapter went missing.
		updated := now()
		st, err := tx.PrepareContext(ctx, q)
		if err != nil {
			return err
		}
		defer st.Close()
		for _, c := range chapters {
			_, err := st.ExecContext(ctx, uid, c, read, bookmarked, page, nullMillis(p.ReadAt), updated)
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d or chapter %d", model.ErrNotFound, uid, c)
			}
			if err != nil {
				return err
			}
		}
		if after != nil {
			return after(tx)
		}
		return nil
	})
}

// ChapterStates returns the user's states for a manga's chapters, keyed by
// chapter id. Chapters the user never touched are absent.
func (db *DB) ChapterStates(ctx context.Context, uid model.UserID, manga model.MangaID) (map[model.ChapterID]model.ChapterState, error) {
	return chapterStates(ctx, db.r, uid, manga)
}

func chapterStates(ctx context.Context, q querier, uid model.UserID, manga model.MangaID) (map[model.ChapterID]model.ChapterState, error) {
	rows, err := q.QueryContext(ctx, `SELECT s.chapter_id, s.read, s.bookmarked, s.last_page, s.last_read_at, s.updated_at
		FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id
		WHERE s.user_id = ? AND c.manga_id = ?`, uid, manga)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.ChapterID]model.ChapterState{}
	for rows.Next() {
		var s model.ChapterState
		var readAt sql.NullInt64
		var updated int64
		if err := rows.Scan(&s.ChapterID, &s.Read, &s.Bookmarked, &s.LastPage, &readAt, &updated); err != nil {
			return nil, err
		}
		s.LastReadAt, s.UpdatedAt = fromNullMillis(readAt), fromMillis(updated)
		out[s.ChapterID] = s
	}
	return out, rows.Err()
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
