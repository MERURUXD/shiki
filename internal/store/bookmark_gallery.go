package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

type BookmarkCursor struct {
	At time.Time
	ID int64
}

type BookmarkQuery struct {
	Work          model.WorkID
	Manga         model.MangaID
	Before        BookmarkCursor
	Limit         int
	ExcludeSource model.SourceID
}

type BookmarkEntry struct {
	BookmarkCursor
	Work                           model.WorkID
	Manga                          model.MangaID
	Chapter                        model.ChapterID
	Source                         model.SourceID
	Title, ChapterName, SourceName string
	Page                           int
	Missing, SourceAvailable       bool
}

// PageBookmarks keeps membership and the original edition in one snapshot.
// Unix epoch sorts legacy bookmarks after dated ones, including across pages.
func (db *DB) PageBookmarks(ctx context.Context, uid model.UserID, q BookmarkQuery) ([]BookmarkEntry, BookmarkCursor, error) {
	var entries []BookmarkEntry
	var next BookmarkCursor
	if q.Limit <= 0 {
		return nil, next, fmt.Errorf("%w: limit must be positive", model.ErrInvalid)
	}
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		if q.Work != 0 {
			if err := requireOwnedWork(ctx, tx, uid, q.Work); err != nil {
				return err
			}
		}
		stmt := `SELECT b.id,b.created_at,b.page,c.id,c.name,c.missing_since IS NOT NULL,
 m.id,m.title,s.id,s.name,coalesce(s.plugin_id,'') <> '',coalesce(w.work_id,0)
			FROM page_bookmark b
			JOIN chapter c ON c.id=b.chapter_id
			JOIN manga m ON m.id=c.manga_id
			JOIN source s ON s.id=m.source_id
			LEFT JOIN work_member w ON w.user_id=b.user_id AND w.manga_id=m.id
			WHERE b.user_id=?`
		args := []any{uid}
		if q.Work != 0 {
			stmt += " AND w.work_id=?"
			args = append(args, q.Work)
		}
		if q.Manga != 0 {
			stmt += " AND m.id=?"
			args = append(args, q.Manga)
		}
		if q.ExcludeSource != 0 {
			stmt += " AND m.source_id<>?"
			args = append(args, q.ExcludeSource)
		}
		if q.Before.ID != 0 {
			stmt += " AND (b.created_at,b.id)<(?,?)"
			args = append(args, q.Before.At.UnixMilli(), q.Before.ID)
		}
		stmt += " ORDER BY b.created_at DESC,b.id DESC LIMIT ?"
		rows, err := tx.QueryContext(ctx, stmt, append(args, int64(q.Limit)+1)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(entries) == q.Limit {
				next = entries[len(entries)-1].BookmarkCursor
				break
			}
			var e BookmarkEntry
			var ms int64
			if err := rows.Scan(&e.ID, &ms, &e.Page, &e.Chapter, &e.ChapterName, &e.Missing, &e.Manga, &e.Title, &e.Source, &e.SourceName, &e.SourceAvailable, &e.Work); err != nil {
				return err
			}
			e.At = fromMillis(ms)
			entries = append(entries, e)
		}
		return rows.Err()
	})
	return entries, next, err
}
