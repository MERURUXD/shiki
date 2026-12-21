package store

import (
	"context"
	"database/sql"
	"encoding/json"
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

// SetShelfOverrides includes the manga in a smart shelf, excludes them, or
// with an empty mode returns them to the rules. Like category writes it
// applies to every member of their works. Manga that do not exist are
// skipped.
func (db *DB) SetShelfOverrides(ctx context.Context, uid model.UserID, shelf int64, manga []model.MangaID, mode string) error {
	if mode != "" && mode != ShelfInclude && mode != ShelfExclude {
		return fmt.Errorf("%w: shelf override mode %q", model.ErrInvalid, mode)
	}
	if len(manga) == 0 {
		return fmt.Errorf("%w: no manga to change", model.ErrInvalid)
	}
	return db.tx(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM smart_shelf WHERE user_id = ? AND id = ?)`, uid, shelf).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: shelf %d", model.ErrNotFound, shelf)
		}
		members, err := expandWorkMembers(ctx, tx, uid, manga)
		if err != nil {
			return err
		}
		list, err := json.Marshal(members)
		if err != nil {
			return err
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

// decide is a card's place on the shelf: its override, else the rules.
func (s Shelf) decide(f *shelfFacts, at time.Time) shelfMatch {
	switch f.Overrides[s.ID] {
	case ShelfInclude:
		return shelfYes
	case ShelfExclude:
		return shelfNo
	}
	if validateShelf(s) != nil {
		return shelfUnknown
	}
	return s.matches(f, at)
}
