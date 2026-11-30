package store

import (
	"context"
	"database/sql"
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
