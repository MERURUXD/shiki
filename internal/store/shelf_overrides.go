package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// Shelf override modes. A card in the library with an include is on the
// shelf and one with an exclude is off it, whatever the rules say.
const (
	ShelfInclude = "include"
	ShelfExclude = "exclude"
)

func shelfSystem(ctx context.Context, tx *sql.Tx, uid model.UserID, id int64) (string, error) {
	var system string
	err := tx.QueryRowContext(ctx, `SELECT coalesce(system_key, '') FROM smart_shelf WHERE user_id = ? AND id = ?`, uid, id).Scan(&system)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: shelf %d", model.ErrNotFound, id)
	}
	return system, err
}

// SetShelfOverrides includes the manga in a smart shelf, excludes them, or
// with an empty mode returns them to the rules. Like category writes it
// applies to every member of their works. Manga that do not exist are
// skipped.
func (db *DB) SetShelfOverrides(ctx context.Context, uid model.UserID, shelf int64, manga []model.MangaID, mode string) error {
	if mode != "" && mode != ShelfInclude && mode != ShelfExclude {
		return fmt.Errorf("%w: shelf override mode %q", model.ErrInvalid, mode)
	}
	if len(manga) == 0 {
		return nil
	}
	return db.tx(ctx, func(tx *sql.Tx) error {
		system, err := shelfSystem(ctx, tx, uid, shelf)
		if err != nil {
			return err
		}
		members, err := expandWorkMembers(ctx, tx, uid, manga)
		if err != nil {
			return err
		}
		list, err := json.Marshal(members)
		if err != nil {
			return err
		}
		if system == "nsfw" {
			value := ""
			switch mode {
			case ShelfInclude:
				value = "1"
			case ShelfExclude:
				value = "0"
			}
			return setShelfNSFW(ctx, tx, uid, string(list), value)
		}
		if mode == "" {
			_, err = tx.ExecContext(ctx, `DELETE FROM smart_shelf_override WHERE user_id = ?1 AND shelf_id = ?2
				AND manga_id IN (SELECT value FROM json_each(?3))`, uid, shelf, string(list))
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO smart_shelf_override (user_id, shelf_id, manga_id, mode, added_at)
			SELECT ?1, ?2, m.value, ?4, ?5 FROM json_each(?3) m WHERE EXISTS (SELECT 1 FROM manga WHERE id = m.value)
			ON CONFLICT (user_id, shelf_id, manga_id) DO UPDATE SET mode = excluded.mode, added_at = excluded.added_at
			WHERE mode <> excluded.mode`, uid, shelf, string(list), mode, now())
		return err
	})
}

// setShelfNSFW writes the NSFW mark the way SetWorkMarks does: on the work
// record for grouped manga, once per work, and on the legacy key otherwise.
// The members are already expanded to whole works.
func setShelfNSFW(ctx context.Context, tx *sql.Tx, uid model.UserID, list, value string) error {
	var ids []model.MangaID
	rows, err := tx.QueryContext(ctx, `SELECT id FROM manga WHERE id IN (SELECT value FROM json_each(?)) ORDER BY id`, list)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id model.MangaID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	workMembers, err := workMemberLists(ctx, tx, uid, ids)
	if err != nil {
		return err
	}
	mangaWork := make(map[model.MangaID]model.WorkID)
	for wid, members := range workMembers {
		for _, mid := range members {
			mangaWork[mid] = wid
		}
	}
	var workIDs []model.WorkID
	seenWork := make(map[model.WorkID]bool)
	var presetMangaIDs []model.MangaID
	var nsfwMangaIDs []model.MangaID
	for _, mid := range ids {
		wid := mangaWork[mid]
		if wid == 0 {
			nsfwMangaIDs = append(nsfwMangaIDs, mid)
			continue
		}
		if !seenWork[wid] {
			seenWork[wid] = true
			workIDs = append(workIDs, wid)
			presetMangaIDs = append(presetMangaIDs, workMembers[wid]...)
		}
	}
	scoped, err := loadScopedWorkMarks(ctx, tx, uid, workIDs, workMembers, presetMangaIDs, nsfwMangaIDs, nil)
	if err != nil {
		return err
	}
	done := map[model.WorkID]bool{}
	for _, mid := range ids {
		wid := mangaWork[mid]
		if wid == 0 {
			if err := scoped.setLegacyWorkMark(ctx, tx, uid, mid, "nsfw", value); err != nil {
				return err
			}
			continue
		}
		if done[wid] {
			continue
		}
		done[wid] = true
		work := Work{ID: wid, MangaIDs: workMembers[wid]}
		values, err := scoped.ensureWorkMarks(ctx, tx, uid, work)
		if err != nil {
			return err
		}
		if current, explicit := values["nsfw"]; explicit && current == value {
			continue
		}
		values["nsfw"] = value
		if err := deleteGlobalMark(ctx, tx, uid, workLinkKey(wid)); err != nil {
			return err
		}
		if err := putWorkMarkValues(ctx, tx, uid, wid, values); err != nil {
			return err
		}
	}
	return nil
}

// loadShelfOverrides gives each card its override per shelf, exclude from
// any member winning over include.
func (q shelfQuery) loadShelfOverrides(ctx context.Context, tx *sql.Tx, uid model.UserID, facts []shelfFacts, byMember map[model.MangaID]int) error {
	rows, err := tx.QueryContext(ctx, q.members+`SELECT manga_id, shelf_id, mode FROM smart_shelf_override
		WHERE user_id = ?1 AND manga_id IN (SELECT mid FROM members)`, q.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var mid model.MangaID
		var shelf int64
		var mode string
		if err := rows.Scan(&mid, &shelf, &mode); err != nil {
			return err
		}
		i, ok := byMember[mid]
		if !ok {
			continue
		}
		f := &facts[i]
		if f.Overrides == nil {
			f.Overrides = map[int64]string{}
		}
		if f.Overrides[shelf] != ShelfExclude {
			f.Overrides[shelf] = mode
		}
	}
	return rows.Err()
}

func (s Shelf) overrideMode(f *shelfFacts) string {
	if s.System != "nsfw" {
		return f.Overrides[s.ID]
	}
	switch f.NSFWMark {
	case "1":
		return ShelfInclude
	case "0":
		return ShelfExclude
	}
	return ""
}

// decide is a card's place on the shelf: its override, else the rules.
func (s Shelf) decide(f *shelfFacts, at time.Time) shelfMatch {
	return s.cardMatch(f, at, s.overrideMode(f), validateShelf(s) == nil)
}

func (s Shelf) cardMatch(f *shelfFacts, at time.Time, mode string, valid bool) shelfMatch {
	switch mode {
	case ShelfInclude:
		return shelfYes
	case ShelfExclude:
		return shelfNo
	}
	if !valid {
		return shelfUnknown
	}
	return s.matches(f, at)
}
