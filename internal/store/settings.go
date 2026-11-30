package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/MERURUXD/shiki/internal/model"
)

// ServerSettings returns the stored server settings, key to JSON value.
func (db *DB) ServerSettings(ctx context.Context) (map[string]string, error) {
	return querySettings(ctx, db.r, `SELECT key, value FROM server_setting`)
}

// ReplaceServerSettings makes values the whole set of stored server
// settings.
func (db *DB) ReplaceServerSettings(ctx context.Context, values map[string]string) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM server_setting`); err != nil {
			return err
		}
		for k, v := range values {
			if _, err := tx.ExecContext(ctx, `INSERT INTO server_setting (key, value) VALUES (?, ?)`, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// UserSettings returns the user's stored settings, key to JSON value.
func (db *DB) UserSettings(ctx context.Context, uid model.UserID) (map[string]string, error) {
	return querySettings(ctx, db.r, `SELECT key, value FROM user_setting WHERE user_id = ?`, uid)
}

// ReplaceUserSettings makes values the whole set of the user's stored
// settings.
func (db *DB) ReplaceUserSettings(ctx context.Context, uid model.UserID, values map[string]string) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, uid).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_setting WHERE user_id = ?`, uid); err != nil {
			return err
		}
		for k, v := range values {
			if _, err := tx.ExecContext(ctx, `INSERT INTO user_setting (user_id, key, value) VALUES (?, ?, ?)`, uid, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

func querySettings(ctx context.Context, q querier, query string, args ...any) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}
