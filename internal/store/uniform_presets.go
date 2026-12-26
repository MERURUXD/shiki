package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"

	"github.com/MERURUXD/shiki/internal/model"
)

var shelfIconPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func validateShelfIcon(icon string) error {
	if len(icon) > 40 || icon != "" && !shelfIconPattern.MatchString(icon) {
		return fmt.Errorf("%w: invalid shelf icon", model.ErrInvalid)
	}
	return nil
}

func presetDismissed(ctx context.Context, tx *sql.Tx, uid model.UserID, key string) (bool, error) {
	var dismissed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM preset_dismissed WHERE user_id = ? AND preset_key = ?)`, uid, key).Scan(&dismissed)
	return dismissed, err
}

// A zero ID means the user dismissed this preset. Only restore or a keyed
// backup import may clear that decision.
func ensureMarkPreset(ctx context.Context, tx *sql.Tx, uid model.UserID, key string) (model.CategoryID, error) {
	id, ok, err := markPreset(ctx, tx, uid, key)
	if err != nil || ok {
		return id, err
	}
	dismissed, err := presetDismissed(ctx, tx, uid, key)
	if err != nil || dismissed {
		return 0, err
	}
	var base string
	if err := tx.QueryRowContext(ctx, `SELECT name FROM preset_defaults WHERE preset_key = ?`, key).Scan(&base); err != nil {
		return 0, err
	}
	id, err = insertNamedPreset(ctx, tx, uid, key, base, `INSERT INTO category
		(user_id, name, sort, preset_key, icon, shelf_policy, allow_outside_library, in_update, in_download)
		SELECT ?1, ?2, (SELECT coalesce(max(sort), -1) + 1 FROM category WHERE user_id = ?1),
			preset_key, icon, policy, outside, inclusion, inclusion FROM preset_defaults WHERE preset_key = ?3
		ON CONFLICT (user_id, name) DO NOTHING RETURNING id`)
	if err != nil {
		return 0, err
	}
	if key == "discarded" {
		// Older Sukimi clients find their discard shelf by this category meta.
		_, err = tx.ExecContext(ctx, upsertMetaSQL, uid, model.MetaCategory, int64(id), shelfCategoryKey, "1")
		return id, err
	}
	if isPresetMark(key) {
		if err := revalidateInvalidShelves(ctx, tx, uid); err != nil {
			return 0, err
		}
	}
	return id, nil
}

func ensurePresets(ctx context.Context, tx *sql.Tx, uid model.UserID) error {
	for _, key := range []string{"favorite", "later", "discarded"} {
		if _, err := ensureMarkPreset(ctx, tx, uid, key); err != nil {
			return err
		}
	}
	return nil
}

func backfillPresets(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM users ORDER BY id")
	if err != nil {
		return err
	}
	// Read every user before writing, so no cursor stays open across inserts.
	var users []model.UserID
	for rows.Next() {
		var uid model.UserID
		if err := rows.Scan(&uid); err != nil {
			rows.Close()
			return err
		}
		users = append(users, uid)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, uid := range users {
		if err := ensurePresets(ctx, tx, uid); err != nil {
			return fmt.Errorf("user %d: %w", uid, err)
		}
	}
	return nil
}

// RestorePresets recreates missing shelves without changing surviving ones.
func (db *DB) RestorePresets(ctx context.Context, uid model.UserID) ([]model.Category, error) {
	var out []model.Category
	err := db.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM preset_dismissed WHERE user_id = ?", uid); err != nil {
			return err
		}
		if err := ensurePresets(ctx, tx, uid); err != nil {
			return err
		}
		var err error
		out, err = listCategories(ctx, tx, uid)
		return err
	})
	return out, err
}
