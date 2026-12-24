package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/MERURUXD/shiki/internal/model"
)

type WorkLibraryTarget struct {
	MangaID  model.MangaID
	WorkID   model.WorkID
	Revision int64
}

type WorkLibraryEdit struct {
	Targets            []WorkLibraryTarget
	Action             string
	Categories, Remove []model.CategoryID
}

// EditWorkLibrary resolves the anchors under the same writer lock as the
// edits. No client-supplied member list can widen a write after a regroup.
func (db *DB) EditWorkLibrary(ctx context.Context, uid model.UserID, edit WorkLibraryEdit) ([]model.MangaID, error) {
	changed, _, err := db.EditWorkLibraryWithMeta(ctx, uid, edit)
	return changed, err
}

// EditWorkLibraryWithMeta also reports whether any favorite/later preset
// membership changed.
func (db *DB) EditWorkLibraryWithMeta(ctx context.Context, uid model.UserID, edit WorkLibraryEdit) ([]model.MangaID, bool, error) {
	switch edit.Action {
	case "remove":
		if len(edit.Categories) != 0 {
			return nil, false, model.ErrInvalid
		}
	case "change", "add", "set":
	default:
		return nil, false, model.ErrInvalid
	}
	if edit.Action != "change" && len(edit.Remove) > 0 {
		return nil, false, model.ErrInvalid
	}
	add, _ := json.Marshal(append([]model.CategoryID{}, edit.Categories...))
	remove, _ := json.Marshal(append([]model.CategoryID{}, edit.Remove...))
	var changed []model.MangaID
	var metaChanged bool
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var invalid bool
		err := tx.QueryRowContext(ctx, `WITH added AS (SELECT value FROM json_each(?2)),
			removed AS (SELECT value FROM json_each(?3))
			SELECT EXISTS(SELECT value FROM added INTERSECT SELECT value FROM removed)
			OR EXISTS(SELECT value FROM added UNION SELECT value FROM removed
			EXCEPT SELECT id FROM category WHERE user_id=?1)`, uid, string(add), string(remove)).Scan(&invalid)
		if err != nil {
			return err
		}
		if invalid {
			return model.ErrInvalid
		}
		seen := map[model.MangaID]WorkLibraryTarget{}
		for _, target := range edit.Targets {
			if target.MangaID <= 0 || target.WorkID < 0 || target.Revision < 0 || (target.WorkID == 0) != (target.Revision == 0) {
				return model.ErrInvalid
			}
			if prev, ok := seen[target.MangaID]; ok {
				if prev.WorkID != target.WorkID || prev.Revision != target.Revision {
					return model.ErrConflict
				}
				continue
			}
			w, err := workForManga(ctx, tx, uid, target.MangaID)
			if errors.Is(err, model.ErrNotFound) {
				w = Work{PrimaryMangaID: target.MangaID, MangaIDs: []model.MangaID{target.MangaID}}
			} else if err != nil {
				return err
			}
			if w.ID != target.WorkID || target.Revision > w.Revision {
				return model.ErrConflict
			}
			for _, mid := range w.MangaIDs {
				seen[mid] = target
			}
			dirty, cardMetaChanged, err := editLibraryCard(ctx, tx, uid, w, edit.Action, string(add), string(remove))
			if errors.Is(err, model.ErrNotFound) && w.Revision != target.Revision {
				return model.ErrConflict
			}
			if err != nil {
				return err
			}
			if !dirty {
				continue
			}
			// A stale retry is safe only if it touched nothing. Roll back the whole
			// batch on a divergent edit, including earlier singleton changes.
			if w.Revision != target.Revision {
				return model.ErrConflict
			}
			if w.ID != 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE work SET revision=revision+1 WHERE user_id=? AND id=?`, uid, w.ID); err != nil {
					return err
				}
				if err := deleteGlobalMark(ctx, tx, uid, workLinkKey(w.ID)); err != nil {
					return err
				}
			}
			changed = append(changed, w.MangaIDs...)
			metaChanged = metaChanged || cardMetaChanged
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return changed, metaChanged, nil
}

// Only favorites participate in category policies. Linking an alternate
// must not opt it into scheduled updates or automatic downloads.
func editLibraryCard(ctx context.Context, tx *sql.Tx, uid model.UserID, w Work, action, add, remove string) (bool, bool, error) {
	members, _ := json.Marshal(w.MangaIDs)
	const favorites = `SELECT manga_id FROM library_entry WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?2))`
	dirty := false
	metaChanged := false
	exec := func(query string, args ...any) error {
		res, err := tx.ExecContext(ctx, query, append([]any{uid, string(members)}, args...)...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		dirty = dirty || n > 0
		return err
	}
	switch action {
	case "remove":
		err := exec(`DELETE FROM library_entry WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?2))`)
		return dirty, false, err
	case "add":
		err := exec(`INSERT INTO library_entry(user_id,manga_id,added_at)
				SELECT ?1,?3,?4 WHERE NOT EXISTS (`+favorites+`)`, w.PrimaryMangaID, now())
		if isForeignKeyViolation(err) {
			return false, false, model.ErrNotFound
		}
		if err != nil {
			return false, false, err
		}
	default:
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (`+favorites+`)`, uid, string(members)).Scan(&present); err != nil {
			return false, false, err
		}
		if !present {
			return false, false, model.ErrNotFound
		}
	}
	// Members outside the library stay only in categories that allow them.
	const outside = `SELECT value FROM json_each(?2) WHERE value NOT IN (SELECT manga_id FROM library_entry WHERE user_id=?1)`
	if action == "set" || remove != "[]" {
		filter := "IN"
		cats := remove
		if action == "set" {
			filter = "NOT IN"
			cats = add
		}
		var err error
		if metaChanged, err = hasPresetMembersToDelete(ctx, tx, uid, string(members), cats, action == "set"); err != nil {
			return false, false, err
		}
		if err := exec(`DELETE FROM category_manga WHERE user_id=?1 AND manga_id IN (`+favorites+`)
				AND category_id `+filter+` (SELECT value FROM json_each(?3))`, cats); err != nil {
			return false, false, err
		}
		if err := exec(`DELETE FROM category_external_manga WHERE user_id=?1 AND manga_id IN (`+outside+`)
				AND category_id `+filter+` (SELECT value FROM json_each(?3))`, cats); err != nil {
			return false, false, err
		}
	}
	if add != "[]" {
		if !metaChanged {
			var err error
			if metaChanged, err = willAddPresetMembers(ctx, tx, uid, string(members), add); err != nil {
				return false, false, err
			}
		}
		if err := exec(`INSERT INTO category_manga(user_id,manga_id,category_id,added_at)
			SELECT ?1,f.manga_id,c.value,?4 FROM (`+favorites+`) f CROSS JOIN json_each(?3) c
			WHERE true ON CONFLICT DO NOTHING`, add, now()); err != nil {
			return false, false, err
		}
		if err := exec(`INSERT INTO category_external_manga(user_id,category_id,manga_id,added_at)
			SELECT ?1,c.id,o.value,?4 FROM (`+outside+`) o CROSS JOIN category c
			WHERE c.user_id=?1 AND c.allow_outside_library=1 AND c.id IN (SELECT value FROM json_each(?3))
			ON CONFLICT DO NOTHING`, add, now()); err != nil {
			return false, false, err
		}
	}
	return dirty, metaChanged, nil
}

// Keep the card's library entry, smart shelf overrides, and categories that
// would otherwise leave it. Prefer an existing favorite, which keeps its date,
// falling back to the new primary, which joins the library only when the work
// was already in it.
// Detached editions keep their own entries. Deleting the grouping entirely
// or undoing a link simply exposes the individual entries again.
func preserveWorkLibrary(ctx context.Context, tx *sql.Tx, uid model.UserID, before, after Work) error {
	if !slices.ContainsFunc(before.MangaIDs, func(id model.MangaID) bool { return !slices.Contains(after.MangaIDs, id) }) {
		return nil
	}
	old, _ := json.Marshal(before.MangaIDs)
	next, _ := json.Marshal(after.MangaIDs)
	var inLibrary bool
	var existingKeeper model.MangaID
	err := tx.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM library_entry WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?2))),
			coalesce((SELECT manga_id FROM library_entry WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?3))
				ORDER BY added_at,manga_id LIMIT 1),0)`, uid, string(old), string(next)).Scan(&inLibrary, &existingKeeper)
	if err != nil {
		return err
	}
	keeper := existingKeeper
	if keeper == 0 {
		keeper = after.PrimaryMangaID
	}
	keeperInLibrary := inLibrary || existingKeeper != 0

	// Preserve effective smart shelf overrides regardless of library status,
	// with exclude winning over include as in loadShelfOverrides and MigrateManga.
	if _, err := tx.ExecContext(ctx, `WITH prev AS (
			SELECT shelf_id,
				CASE WHEN max(mode = 'exclude') = 1 THEN 'exclude' ELSE 'include' END AS mode,
				min(added_at) AS added_at
			FROM smart_shelf_override
			WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?2))
			GROUP BY shelf_id
		)
		INSERT INTO smart_shelf_override(user_id,shelf_id,manga_id,mode,added_at)
		SELECT ?1,p.shelf_id,?4,p.mode,p.added_at FROM prev p
		WHERE NOT EXISTS (
			SELECT 1 FROM smart_shelf_override cur
			WHERE cur.user_id=?1 AND cur.shelf_id=p.shelf_id
				AND cur.manga_id IN (SELECT value FROM json_each(?3))
				AND (p.mode='include' OR cur.mode='exclude')
		)
		ON CONFLICT(user_id,shelf_id,manga_id) DO UPDATE SET
			mode=CASE WHEN 'exclude' IN (mode,excluded.mode) THEN 'exclude' ELSE mode END`,
		uid, string(old), string(next), keeper); err != nil {
		return err
	}

	if inLibrary {
		// A keeper that joins the library now must not list its old chapters as
		// updates, and an existing entry keeps its own time.
		if _, err := tx.ExecContext(ctx, `INSERT INTO library_entry(user_id,manga_id,added_at)
				VALUES (?,?,?) ON CONFLICT(user_id,manga_id) DO NOTHING`, uid, keeper, now()); err != nil {
			return err
		}
	}
	if keeperInLibrary {
		_, err = tx.ExecContext(ctx, `INSERT INTO category_manga(user_id,manga_id,category_id,added_at)
				SELECT ?1,?4,category_id,min(added_at) FROM (
					SELECT category_id,added_at FROM category_manga
					WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?2))
					UNION ALL
					SELECT category_id,added_at FROM category_external_manga
					WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?2))
				)
				WHERE category_id NOT IN (
					SELECT category_id FROM category_manga
					WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?3))
					UNION
					SELECT category_id FROM category_external_manga
					WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?3))
				)
				GROUP BY category_id
				ON CONFLICT DO NOTHING`, uid, string(old), string(next), keeper)
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO category_external_manga(user_id,category_id,manga_id,added_at)
			SELECT ?1,category_id,?4,min(added_at) FROM category_external_manga
			WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?2))
			AND category_id NOT IN (
				SELECT category_id FROM category_external_manga
				WHERE user_id=?1 AND manga_id IN (SELECT value FROM json_each(?3))
			)
			GROUP BY category_id
			ON CONFLICT DO NOTHING`, uid, string(old), string(next), keeper)
	return err
}
