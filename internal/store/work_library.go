package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// WorkLibraryItem represents a work with at least one favorite, or an
// ungrouped favorite with Work.ID zero. The summary is of the primary manga.
type WorkLibraryItem struct {
	Work
	MangaSummary
	AddedAt    time.Time
	Categories []model.CategoryID
}

var libraryWorksQuery = summaryQuery(`cards AS (
		SELECT coalesce(wm.work_id, 0) AS work_id,
			CASE WHEN wm.work_id IS NULL THEN e.manga_id ELSE 0 END AS singleton,
			min(e.added_at) AS added_at
		FROM library_entry e
		LEFT JOIN work_member wm ON wm.user_id = e.user_id AND wm.manga_id = e.manga_id
		WHERE e.user_id = ?1 GROUP BY 1, 2
	)`,
	`SELECT coalesce(p.manga_id, cards.singleton) AS manga_id,
		cards.work_id, coalesce(w.revision, 0) AS revision, cards.added_at, cards.singleton
	FROM cards
	LEFT JOIN work w ON w.user_id = ?1 AND w.id = cards.work_id
	LEFT JOIN work_member p ON p.user_id = ?1 AND p.work_id = cards.work_id AND p.is_primary = 1`,
	`, t.work_id, t.revision, t.added_at`,
	` ORDER BY t.added_at DESC, t.work_id, t.singleton`)

// allCategoryLinksSQL returns a compound SELECT of (manga_id, category_id)
// across both in-library and outside-library category membership tables for
// user ?1, with an optional extra WHERE predicate (such as " AND manga_id = ?2"
// or " AND manga_id IN (SELECT mid FROM members)").
func allCategoryLinksSQL(extraWhere string) string {
	return `SELECT manga_id, category_id FROM category_manga WHERE user_id = ?1` + extraWhere +
		` UNION SELECT manga_id, category_id FROM category_external_manga WHERE user_id = ?1` + extraWhere
}

// LibraryWorks projects the user's favorites into work cards. Read the
// display manga first so summaryQuery only counts chapters once per card.
func (db *DB) LibraryWorks(ctx context.Context, uid model.UserID) ([]WorkLibraryItem, error) {
	var out []WorkLibraryItem
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, libraryWorksQuery, uid)
		if err != nil {
			return err
		}
		defer rows.Close()
		byWork := map[model.WorkID]int{}
		byManga := map[model.MangaID]int{}
		for rows.Next() {
			var it WorkLibraryItem
			var added int64
			if err := scanSummary(rows, &it.MangaSummary, &it.ID, &it.Revision, &added); err != nil {
				return err
			}
			it.PrimaryMangaID, it.AddedAt = it.Manga.ID, fromMillis(added)
			if it.ID == 0 {
				it.MangaIDs = []model.MangaID{it.Manga.ID}
				byManga[it.Manga.ID] = len(out)
			} else {
				byWork[it.ID] = len(out)
			}
			out = append(out, it)
		}
		if err := rows.Err(); err != nil || len(out) == 0 {
			return err
		}

		if len(byWork) != 0 {
			members, err := tx.QueryContext(ctx, `SELECT work_id, manga_id FROM work_member
				WHERE user_id = ?1 AND work_id IN (
					SELECT wm.work_id FROM library_entry e JOIN work_member wm
						ON wm.user_id = e.user_id AND wm.manga_id = e.manga_id
					WHERE e.user_id = ?1
				)
				ORDER BY work_id, manga_id`, uid)
			if err != nil {
				return err
			}
			defer members.Close()
			for members.Next() {
				var id model.WorkID
				var mid model.MangaID
				if err := members.Scan(&id, &mid); err != nil {
					return err
				}
				i := byWork[id]
				byManga[mid] = i
				out[i].MangaIDs = append(out[i].MangaIDs, mid)
			}
			if err := members.Err(); err != nil {
				return err
			}
		}

		links, err := tx.QueryContext(ctx, `SELECT cm.manga_id, cm.category_id
			FROM (`+allCategoryLinksSQL("")+`) cm
			JOIN category c ON c.user_id = ?1 AND c.id = cm.category_id
			ORDER BY c.sort, c.id`, uid)
		if err != nil {
			return err
		}
		defer links.Close()
		for links.Next() {
			var mid model.MangaID
			var cid model.CategoryID
			if err := links.Scan(&mid, &cid); err != nil {
				return err
			}
			i, ok := byManga[mid]
			if !ok {
				continue
			}
			it := &out[i]
			if n := len(it.Categories); n == 0 || it.Categories[n-1] != cid {
				it.Categories = append(it.Categories, cid)
			}
		}
		return links.Err()
	})
	return out, err
}
