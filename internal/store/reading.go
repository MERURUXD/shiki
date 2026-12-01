package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// StatePatch changes selected fields of chapter states; nil fields are left
// as they are. A non-zero ReadAt records a read at that time.
type StatePatch struct {
	Read       *bool
	Bookmarked *bool
	LastPage   *int
	ReadAt     time.Time
}

// PatchChapterStates applies patch to each chapter's state for the user,
// creating states as needed.
func (db *DB) PatchChapterStates(ctx context.Context, uid model.UserID, chapters []model.ChapterID, p StatePatch) error {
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
	if p.LastPage != nil {
		set = append(set, "last_page = excluded.last_page")
	}
	if !p.ReadAt.IsZero() {
		set = append(set, "last_read_at = excluded.last_read_at")
	}
	q := `INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, chapter_id) DO UPDATE SET ` + strings.Join(set, ", ")
	read, bookmarked, page := deref(p.Read), deref(p.Bookmarked), deref(p.LastPage)
	updated := now()
	return db.tx(ctx, func(tx *sql.Tx) error {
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
