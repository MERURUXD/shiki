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

type resolvedLibraryCard struct {
	target WorkLibraryTarget
	work   Work
	dirty  bool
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
	for _, target := range edit.Targets {
		if target.MangaID <= 0 || target.WorkID < 0 || target.Revision < 0 || (target.WorkID == 0) != (target.Revision == 0) {
			return nil, false, model.ErrInvalid
		}
	}
	addIDs, removeIDs, allCatIDs, err := dedupAndCheckEditCategories(edit.Categories, edit.Remove)
	if err != nil {
		return nil, false, err
	}
	if len(edit.Targets) == 0 && len(allCatIDs) == 0 {
		return nil, false, nil
	}

	var changed []model.MangaID
	var metaChanged bool
	err = db.tx(ctx, func(tx *sql.Tx) error {
		if len(allCatIDs) > 0 {
			if err := validateEditCategoriesExist(ctx, tx, uid, allCatIDs); err != nil {
				return err
			}
		}
		if len(edit.Targets) == 0 {
			return nil
		}

		cards, totalMembers, err := resolveWorkLibraryTargets(ctx, tx, uid, edit.Targets)
		if err != nil {
			return err
		}

		allMembers := make([]model.MangaID, 0, totalMembers)
		cardByManga := make(map[model.MangaID]int, totalMembers)
		for i := range cards {
			for _, mid := range cards[i].work.MangaIDs {
				allMembers = append(allMembers, mid)
				cardByManga[mid] = i
			}
		}

		if edit.Action == "remove" {
			if err := batchRemoveFromLibrary(ctx, tx, uid, allMembers, cards, cardByManga); err != nil {
				return err
			}
		} else {
			favIDs, outsideIDs, err := loadAndPrepareLibraryMembers(ctx, tx, uid, edit.Action, allMembers, cards, cardByManga)
			if err != nil {
				return err
			}
			needsDelete := edit.Action == "set" || len(removeIDs) > 0
			needsInsert := len(addIDs) > 0
			if needsDelete || needsInsert {
				presetIDs, err := presetMarkCategoryIDs(ctx, tx, uid)
				if err != nil {
					return err
				}
				if needsDelete {
					delCats := removeIDs
					exclude := false
					if edit.Action == "set" {
						delCats = addIDs
						exclude = true
					}
					mc, err := batchDeleteCategories(ctx, tx, uid, favIDs, outsideIDs, delCats, exclude, cards, cardByManga, presetIDs)
					if err != nil {
						return err
					}
					metaChanged = metaChanged || mc
				}
				if needsInsert {
					mc, err := batchInsertCategories(ctx, tx, uid, favIDs, outsideIDs, addIDs, cards, cardByManga, presetIDs)
					if err != nil {
						return err
					}
					metaChanged = metaChanged || mc
				}
			}
		}

		var dirtyWorkIDs []model.WorkID
		for i := range cards {
			c := &cards[i]
			if !c.dirty {
				continue
			}
			// A stale retry is safe only if it touched nothing. Roll back the whole
			// batch on a divergent edit, including earlier singleton changes.
			if c.work.Revision != c.target.Revision {
				return model.ErrConflict
			}
			if c.work.ID != 0 {
				dirtyWorkIDs = append(dirtyWorkIDs, c.work.ID)
			}
			changed = append(changed, c.work.MangaIDs...)
		}
		if len(dirtyWorkIDs) > 0 {
			if err := finalizeDirtyWorks(ctx, tx, uid, dirtyWorkIDs); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return changed, metaChanged, nil
}

func dedupAndCheckEditCategories(add, remove []model.CategoryID) (addIDs, removeIDs, allIDs []model.CategoryID, err error) {
	if len(add) == 0 && len(remove) == 0 {
		return nil, nil, nil, nil
	}
	seenAdd := make(map[model.CategoryID]struct{}, len(add))
	addIDs = make([]model.CategoryID, 0, len(add))
	for _, id := range add {
		if _, ok := seenAdd[id]; !ok {
			seenAdd[id] = struct{}{}
			addIDs = append(addIDs, id)
		}
	}
	seenRemove := make(map[model.CategoryID]struct{}, len(remove))
	removeIDs = make([]model.CategoryID, 0, len(remove))
	for _, id := range remove {
		if _, conflict := seenAdd[id]; conflict {
			return nil, nil, nil, model.ErrInvalid
		}
		if _, ok := seenRemove[id]; !ok {
			seenRemove[id] = struct{}{}
			removeIDs = append(removeIDs, id)
		}
	}
	allIDs = make([]model.CategoryID, 0, len(addIDs)+len(removeIDs))
	allIDs = append(allIDs, addIDs...)
	allIDs = append(allIDs, removeIDs...)
	return addIDs, removeIDs, allIDs, nil
}

func validateEditCategoriesExist(ctx context.Context, tx *sql.Tx, uid model.UserID, allCatIDs []model.CategoryID) error {
	var count int
	if len(allCatIDs) == 1 {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM category WHERE user_id = ?1 AND id = ?2`, uid, allCatIDs[0]).Scan(&count); err != nil {
			return err
		}
	} else if len(allCatIDs) <= smallInListLimit {
		args := make([]any, 0, 1+len(allCatIDs))
		args = append(args, uid)
		for _, id := range allCatIDs {
			args = append(args, id)
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM category WHERE user_id = ?1 AND id IN (`+sqlNumberedPlaceholders(2, len(allCatIDs))+`)`, args...).Scan(&count); err != nil {
			return err
		}
	} else {
		raw, err := json.Marshal(allCatIDs)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM category WHERE user_id = ?1 AND id IN (SELECT value FROM json_each(?2))`, uid, string(raw)).Scan(&count); err != nil {
			return err
		}
	}
	if count != len(allCatIDs) {
		return model.ErrInvalid
	}
	return nil
}

func resolveWorkLibraryTargets(ctx context.Context, tx *sql.Tx, uid model.UserID, targets []WorkLibraryTarget) ([]resolvedLibraryCard, int, error) {
	if len(targets) == 1 {
		target := targets[0]
		w, err := workForManga(ctx, tx, uid, target.MangaID)
		if errors.Is(err, model.ErrNotFound) {
			w = Work{PrimaryMangaID: target.MangaID, MangaIDs: []model.MangaID{target.MangaID}}
		} else if err != nil {
			return nil, 0, err
		}
		if w.ID != target.WorkID || target.Revision > w.Revision {
			return nil, 0, model.ErrConflict
		}
		return []resolvedLibraryCard{{target: target, work: w}}, len(w.MangaIDs), nil
	}

	uniqueTargets := make([]model.MangaID, 0, len(targets))
	seenTargetID := make(map[model.MangaID]struct{}, len(targets))
	for _, t := range targets {
		if _, ok := seenTargetID[t.MangaID]; !ok {
			seenTargetID[t.MangaID] = struct{}{}
			uniqueTargets = append(uniqueTargets, t.MangaID)
		}
	}
	rawTargets, err := json.Marshal(uniqueTargets)
	if err != nil {
		return nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `WITH matched_works AS (
			SELECT DISTINCT work_id
			FROM work_member
			WHERE user_id = ?1 AND manga_id IN (SELECT value FROM json_each(?2))
		)
		SELECT w.id, w.revision, wm.manga_id, wm.is_primary
		FROM matched_works mw
		JOIN work w ON w.user_id = ?1 AND w.id = mw.work_id
		JOIN work_member wm ON wm.user_id = ?1 AND wm.work_id = w.id
		ORDER BY w.id, wm.manga_id`, uid, string(rawTargets))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	worksByID := make(map[model.WorkID]*Work)
	workByManga := make(map[model.MangaID]*Work)
	for rows.Next() {
		var wid model.WorkID
		var rev int64
		var mid model.MangaID
		var primary bool
		if err := rows.Scan(&wid, &rev, &mid, &primary); err != nil {
			return nil, 0, err
		}
		w := worksByID[wid]
		if w == nil {
			w = &Work{ID: wid, Revision: rev}
			worksByID[wid] = w
		}
		w.MangaIDs = append(w.MangaIDs, mid)
		if primary {
			w.PrimaryMangaID = mid
		}
		workByManga[mid] = w
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	seen := make(map[model.MangaID]WorkLibraryTarget, len(targets))
	cards := make([]resolvedLibraryCard, 0, len(targets))
	totalMembers := 0
	for _, target := range targets {
		if prev, ok := seen[target.MangaID]; ok {
			if prev.WorkID != target.WorkID || prev.Revision != target.Revision {
				return nil, 0, model.ErrConflict
			}
			continue
		}
		var w Work
		if found, ok := workByManga[target.MangaID]; ok {
			w = *found
		} else {
			w = Work{PrimaryMangaID: target.MangaID, MangaIDs: []model.MangaID{target.MangaID}}
		}
		if w.ID != target.WorkID || target.Revision > w.Revision {
			return nil, 0, model.ErrConflict
		}
		for _, mid := range w.MangaIDs {
			seen[mid] = target
		}
		cards = append(cards, resolvedLibraryCard{target: target, work: w})
		totalMembers += len(w.MangaIDs)
	}
	return cards, totalMembers, nil
}

func batchRemoveFromLibrary(ctx context.Context, tx *sql.Tx, uid model.UserID, allMembers []model.MangaID, cards []resolvedLibraryCard, cardByManga map[model.MangaID]int) error {
	var rows *sql.Rows
	var err error
	if len(allMembers) == 1 {
		rows, err = tx.QueryContext(ctx, `DELETE FROM library_entry
			WHERE user_id = ?1 AND manga_id = ?2
			RETURNING manga_id`, uid, allMembers[0])
	} else {
		raw, merr := json.Marshal(allMembers)
		if merr != nil {
			return merr
		}
		rows, err = tx.QueryContext(ctx, `DELETE FROM library_entry
			WHERE user_id = ?1 AND manga_id IN (SELECT value FROM json_each(?2))
			RETURNING manga_id`, uid, string(raw))
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var mid model.MangaID
		if err := rows.Scan(&mid); err != nil {
			return err
		}
		cards[cardByManga[mid]].dirty = true
	}
	return rows.Err()
}

func loadAndPrepareLibraryMembers(ctx context.Context, tx *sql.Tx, uid model.UserID, action string, allMembers []model.MangaID, cards []resolvedLibraryCard, cardByManga map[model.MangaID]int) (favIDs, outsideIDs []model.MangaID, err error) {
	inLib := make(map[model.MangaID]bool, len(allMembers))
	cardHasFav := make([]bool, len(cards))

	var rows *sql.Rows
	if len(allMembers) == 1 {
		rows, err = tx.QueryContext(ctx, `SELECT manga_id FROM library_entry WHERE user_id = ?1 AND manga_id = ?2`, uid, allMembers[0])
	} else {
		var raw []byte
		raw, err = json.Marshal(allMembers)
		if err != nil {
			return nil, nil, err
		}
		rows, err = tx.QueryContext(ctx, `SELECT manga_id FROM library_entry
			WHERE user_id = ?1 AND manga_id IN (SELECT value FROM json_each(?2))`, uid, string(raw))
	}
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var mid model.MangaID
		if err := rows.Scan(&mid); err != nil {
			rows.Close()
			return nil, nil, err
		}
		inLib[mid] = true
		cardHasFav[cardByManga[mid]] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}

	if action == "add" {
		var toAddCards []int
		var toAddPrimaries []model.MangaID
		for i := range cards {
			if !cardHasFav[i] {
				toAddCards = append(toAddCards, i)
				toAddPrimaries = append(toAddPrimaries, cards[i].work.PrimaryMangaID)
			}
		}
		if len(toAddPrimaries) > 0 {
			ts := now()
			if len(toAddPrimaries) == 1 {
				_, err = tx.ExecContext(ctx, `INSERT INTO library_entry(user_id, manga_id, added_at) VALUES (?1, ?2, ?3)`, uid, toAddPrimaries[0], ts)
			} else {
				var raw []byte
				raw, err = json.Marshal(toAddPrimaries)
				if err != nil {
					return nil, nil, err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO library_entry(user_id, manga_id, added_at)
					SELECT ?1, value, ?3 FROM json_each(?2)`, uid, string(raw), ts)
			}
			if isForeignKeyViolation(err) {
				return nil, nil, model.ErrNotFound
			}
			if err != nil {
				return nil, nil, err
			}
			for _, idx := range toAddCards {
				cards[idx].dirty = true
				inLib[cards[idx].work.PrimaryMangaID] = true
			}
		}
	} else {
		for i := range cards {
			if !cardHasFav[i] {
				if cards[i].work.Revision != cards[i].target.Revision {
					return nil, nil, model.ErrConflict
				}
				return nil, nil, model.ErrNotFound
			}
		}
	}

	favIDs = make([]model.MangaID, 0, len(allMembers))
	for _, mid := range allMembers {
		if inLib[mid] {
			favIDs = append(favIDs, mid)
		} else {
			outsideIDs = append(outsideIDs, mid)
		}
	}
	return favIDs, outsideIDs, nil
}

func scanCategoryMutationRows(rows *sql.Rows, err error, cards []resolvedLibraryCard, cardByManga map[model.MangaID]int, presetIDs map[model.CategoryID]bool) (bool, error) {
	if err != nil {
		return false, err
	}
	defer rows.Close()
	metaChanged := false
	for rows.Next() {
		var mid model.MangaID
		var cid model.CategoryID
		if err := rows.Scan(&mid, &cid); err != nil {
			return false, err
		}
		cards[cardByManga[mid]].dirty = true
		if presetIDs[cid] {
			metaChanged = true
		}
	}
	return metaChanged, rows.Err()
}

// Only favorites participate in category policies. Linking an alternate
// must not opt it into scheduled updates or automatic downloads.
// Members outside the library stay only in categories that allow them.
func batchDeleteCategories(ctx context.Context, tx *sql.Tx, uid model.UserID, favIDs, outsideIDs []model.MangaID, cats []model.CategoryID, exclude bool, cards []resolvedLibraryCard, cardByManga map[model.MangaID]int, presetIDs map[model.CategoryID]bool) (bool, error) {
	catFilter := ""
	var catArg any
	if len(cats) > 0 {
		if len(cats) == 1 {
			if exclude {
				catFilter = ` AND category_id <> ?3`
			} else {
				catFilter = ` AND category_id = ?3`
			}
			catArg = cats[0]
		} else {
			raw, err := json.Marshal(cats)
			if err != nil {
				return false, err
			}
			if exclude {
				catFilter = ` AND category_id NOT IN (SELECT value FROM json_each(?3))`
			} else {
				catFilter = ` AND category_id IN (SELECT value FROM json_each(?3))`
			}
			catArg = string(raw)
		}
	} else if !exclude {
		return false, nil
	}

	delFrom := func(table string, ids []model.MangaID) (bool, error) {
		if len(ids) == 0 {
			return false, nil
		}
		var mangaFilter string
		var mangaArg any
		if len(ids) == 1 {
			mangaFilter = `manga_id = ?2`
			mangaArg = ids[0]
		} else {
			raw, err := json.Marshal(ids)
			if err != nil {
				return false, err
			}
			mangaFilter = `manga_id IN (SELECT value FROM json_each(?2))`
			mangaArg = string(raw)
		}
		query := `DELETE FROM ` + table + ` WHERE user_id = ?1 AND ` + mangaFilter + catFilter + ` RETURNING manga_id, category_id`
		var rows *sql.Rows
		var err error
		if catFilter == "" {
			rows, err = tx.QueryContext(ctx, query, uid, mangaArg)
		} else {
			rows, err = tx.QueryContext(ctx, query, uid, mangaArg, catArg)
		}
		return scanCategoryMutationRows(rows, err, cards, cardByManga, presetIDs)
	}

	mc1, err := delFrom("category_manga", favIDs)
	if err != nil {
		return false, err
	}
	mc2, err := delFrom("category_external_manga", outsideIDs)
	if err != nil {
		return false, err
	}
	return mc1 || mc2, nil
}

func batchInsertCategories(ctx context.Context, tx *sql.Tx, uid model.UserID, favIDs, outsideIDs []model.MangaID, addIDs []model.CategoryID, cards []resolvedLibraryCard, cardByManga map[model.MangaID]int, presetIDs map[model.CategoryID]bool) (bool, error) {
	ts := now()
	var addJSON string
	if len(addIDs) > 1 || len(favIDs) > 1 || len(outsideIDs) > 0 {
		raw, err := json.Marshal(addIDs)
		if err != nil {
			return false, err
		}
		addJSON = string(raw)
	}

	metaChanged := false
	if len(favIDs) > 0 {
		var rows *sql.Rows
		var err error
		if len(favIDs) == 1 && len(addIDs) == 1 {
			rows, err = tx.QueryContext(ctx, `INSERT INTO category_manga(user_id, manga_id, category_id, added_at)
				VALUES (?1, ?2, ?3, ?4)
				ON CONFLICT DO NOTHING
				RETURNING manga_id, category_id`, uid, favIDs[0], addIDs[0], ts)
		} else {
			rawFav, merr := json.Marshal(favIDs)
			if merr != nil {
				return false, merr
			}
			rows, err = tx.QueryContext(ctx, `INSERT INTO category_manga(user_id, manga_id, category_id, added_at)
				SELECT ?1, f.value, c.value, ?4
				FROM json_each(?2) f CROSS JOIN json_each(?3) c
				WHERE true
				ON CONFLICT DO NOTHING
				RETURNING manga_id, category_id`, uid, string(rawFav), addJSON, ts)
		}
		mc, err := scanCategoryMutationRows(rows, err, cards, cardByManga, presetIDs)
		if err != nil {
			return false, err
		}
		metaChanged = metaChanged || mc
	}

	if len(outsideIDs) > 0 {
		rawOut, err := json.Marshal(outsideIDs)
		if err != nil {
			return false, err
		}
		rows, err := tx.QueryContext(ctx, `INSERT INTO category_external_manga(user_id, category_id, manga_id, added_at)
			SELECT ?1, c.id, o.value, ?4
			FROM json_each(?2) o CROSS JOIN category c
			WHERE c.user_id = ?1 AND c.allow_outside_library = 1 AND c.id IN (SELECT value FROM json_each(?3))
			ON CONFLICT DO NOTHING
			RETURNING manga_id, category_id`, uid, string(rawOut), addJSON, ts)
		mc, err := scanCategoryMutationRows(rows, err, cards, cardByManga, presetIDs)
		if err != nil {
			return false, err
		}
		metaChanged = metaChanged || mc
	}
	return metaChanged, nil
}

func finalizeDirtyWorks(ctx context.Context, tx *sql.Tx, uid model.UserID, dirtyWorkIDs []model.WorkID) error {
	if len(dirtyWorkIDs) == 1 {
		wid := dirtyWorkIDs[0]
		if _, err := tx.ExecContext(ctx, `UPDATE work SET revision = revision + 1 WHERE user_id = ? AND id = ?`, uid, wid); err != nil {
			return err
		}
		return deleteGlobalMark(ctx, tx, uid, workLinkKey(wid))
	}
	rawIDs, err := json.Marshal(dirtyWorkIDs)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE work SET revision = revision + 1
		WHERE user_id = ?1 AND id IN (SELECT value FROM json_each(?2))`, uid, string(rawIDs)); err != nil {
		return err
	}
	linkKeys := make([]string, len(dirtyWorkIDs))
	for i, wid := range dirtyWorkIDs {
		linkKeys[i] = workLinkKey(wid)
	}
	rawKeys, err := json.Marshal(linkKeys)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM user_meta
		WHERE user_id = ?1 AND scope = 'global' AND target_id = 0
		  AND key IN (SELECT value FROM json_each(?2))`, uid, string(rawKeys))
	return err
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
