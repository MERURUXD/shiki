package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/MERURUXD/shiki/internal/model"
)

func validMetaKey(k model.MetaKey) error {
	switch {
	case !k.Scope.Valid():
		return fmt.Errorf("%w: meta scope %q", model.ErrInvalid, k.Scope)
	case k.Scope == model.MetaGlobal && strings.HasPrefix(k.Key, WorkMarkPrefix):
		return fmt.Errorf("%w: reserved work mark key", model.ErrInvalid)
	case k.Key == "":
		return fmt.Errorf("%w: empty meta key", model.ErrInvalid)
	case k.Scope == model.MetaCategory && k.Key == presetCategoryKey:
		return fmt.Errorf("%w: reserved preset key", model.ErrInvalid)
	case (k.Scope == model.MetaGlobal) != (k.TargetID == 0):
		return fmt.Errorf("%w: global meta has no target and scoped meta needs one", model.ErrInvalid)
	}
	return nil
}

// SetMeta writes the user's meta entries in one transaction.
func (db *DB) SetMeta(ctx context.Context, uid model.UserID, entries map[model.MetaKey]string) error {
	for k := range entries {
		if err := validMetaKey(k); err != nil {
			return err
		}
	}
	return db.tx(ctx, func(tx *sql.Tx) error {
		var marked []model.CategoryID
		for k, v := range entries {
			if handled, err := writeLegacyPresetMark(ctx, tx, uid, k, v); handled || err != nil {
				if err != nil {
					return err
				}
				continue
			}
			_, err := tx.ExecContext(ctx, upsertMetaSQL, uid, k.Scope, k.TargetID, k.Key, v)
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
			}
			if err != nil {
				return err
			}
			if k.Scope == model.MetaChapter && k.Key == pageBookmarkMetaKey {
				if err := replaceBookmarkPages(ctx, tx, uid, k.TargetID, v); err != nil {
					return err
				}
			}
			if k.Scope == model.MetaCategory && k.Key == shelfCategoryKey {
				marked = append(marked, model.CategoryID(k.TargetID))
			}
		}
		// Promote the lowest marked category, as the migration does, rather
		// than whichever one the map yields first.
		if len(marked) > 0 {
			if err := promoteShelfCategory(ctx, tx, uid, slices.Min(marked)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (db *DB) DeleteMeta(ctx context.Context, uid model.UserID, keys ...model.MetaKey) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		for _, k := range keys {
			if k.Scope == model.MetaGlobal && strings.HasPrefix(k.Key, WorkMarkPrefix) {
				return fmt.Errorf("%w: reserved work mark key", model.ErrInvalid)
			}
			if handled, err := writeLegacyPresetMark(ctx, tx, uid, k, ""); handled || err != nil {
				if err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM user_meta WHERE user_id = ? AND scope = ? AND target_id = ? AND key = ?`,
				uid, k.Scope, k.TargetID, k.Key); err != nil {
				return err
			}
			if k.Scope == model.MetaChapter && k.Key == pageBookmarkMetaKey {
				if err := replaceBookmarkPages(ctx, tx, uid, k.TargetID, ""); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// MetaFilter selects meta entries of one scope. A nil Target matches every
// target; Manga, for chapter meta, matches the chapters of that manga;
// Prefix matches keys that start with it; Keys, when not nil, lists the
// only keys that match.
type MetaFilter struct {
	Scope  model.MetaScope
	Target *int64
	Manga  *model.MangaID
	Prefix string
	Keys   []string
}

// ListMeta lists meta entries. In global meta, legacy favorite and later
// keys and work records show the preset membership they stand for.
func (db *DB) ListMeta(ctx context.Context, uid model.UserID, f MetaFilter) (map[model.MetaKey]string, error) {
	if f.Scope != model.MetaGlobal || !f.mayMatchPresetMarks() {
		return listMeta(ctx, db.r, uid, f)
	}
	var out map[model.MetaKey]string
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		if out, err = listMeta(ctx, tx, uid, f); err != nil {
			return err
		}
		view, err := globalMarks(ctx, tx, uid)
		if err != nil {
			return err
		}
		for k := range out {
			if presetMarkKey(k.Key) {
				delete(out, k)
			}
		}
		for key, value := range view {
			if presetMarkKey(key) && f.matchesGlobal(key) {
				out[model.MetaKey{Scope: model.MetaGlobal, Key: key}] = value
			}
		}
		return nil
	})
	return out, err
}

// mayMatchPresetMarks reports whether the filter can select a legacy
// favorite or later key or a work record, so other reads skip the overlay.
func (f MetaFilter) mayMatchPresetMarks() bool {
	if f.Keys != nil {
		return slices.ContainsFunc(f.Keys, presetMarkKey)
	}
	for _, p := range []string{"sukimi.favorite.", "sukimi.later.", WorkMarkPrefix} {
		if strings.HasPrefix(p, f.Prefix) || strings.HasPrefix(f.Prefix, p) {
			return true
		}
	}
	return false
}

func (f MetaFilter) matchesGlobal(key string) bool {
	return (f.Target == nil || *f.Target == 0) && strings.HasPrefix(key, f.Prefix) &&
		(f.Keys == nil || slices.Contains(f.Keys, key))
}

func listMeta(ctx context.Context, db querier, uid model.UserID, f MetaFilter) (map[model.MetaKey]string, error) {
	if !f.Scope.Valid() {
		return nil, fmt.Errorf("%w: meta scope %q", model.ErrInvalid, f.Scope)
	}
	if f.Manga != nil && f.Scope != model.MetaChapter {
		return nil, fmt.Errorf("%w: only chapter meta is filtered by manga", model.ErrInvalid)
	}
	q := `SELECT target_id, key, value FROM user_meta WHERE user_id = ? AND scope = ? AND substr(key, 1, length(?)) = ?`
	args := []any{uid, f.Scope, f.Prefix, f.Prefix}
	if f.Target != nil {
		q += ` AND target_id = ?`
		args = append(args, *f.Target)
	}
	if f.Manga != nil {
		q += ` AND target_id IN (SELECT id FROM chapter WHERE manga_id = ?)`
		args = append(args, *f.Manga)
	}
	if f.Keys != nil {
		keys, err := json.Marshal(f.Keys)
		if err != nil {
			return nil, err
		}
		q += ` AND key IN (SELECT value FROM json_each(?))`
		args = append(args, string(keys))
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.MetaKey]string{}
	for rows.Next() {
		k := model.MetaKey{Scope: f.Scope}
		var v string
		if err := rows.Scan(&k.TargetID, &k.Key, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}
