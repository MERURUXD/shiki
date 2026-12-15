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

// UserIDs lists every user, the embedded mode's local user included.
func (db *DB) UserIDs(ctx context.Context) ([]model.UserID, error) {
	return db.userIDs(ctx, `SELECT id FROM users ORDER BY id`)
}

// Followers lists the users who have the manga in their library.
func (db *DB) Followers(ctx context.Context, manga model.MangaID) ([]model.UserID, error) {
	return db.userIDs(ctx, followersQuery, manga)
}

const followersQuery = `SELECT user_id FROM library_entry WHERE manga_id = ? ORDER BY user_id`

// FollowedManga groups changed manga by the users who follow them.
func (db *DB) FollowedManga(ctx context.Context, manga []model.MangaID) (map[model.UserID][]model.MangaID, error) {
	return db.mangaAudience(ctx, manga, followedMangaQuery)
}

const followedMangaQuery = `SELECT user_id, manga_id FROM library_entry
		WHERE manga_id IN (SELECT value FROM json_each(?)) ORDER BY manga_id`

// CatalogMangaAudience includes users with a changed manga in their
// library or in a work, with each manga listed once per user.
func (db *DB) CatalogMangaAudience(ctx context.Context, manga []model.MangaID) (map[model.UserID][]model.MangaID, error) {
	return db.mangaAudience(ctx, manga, catalogMangaAudienceQuery)
}

const catalogMangaAudienceQuery = `WITH changed(id) AS (SELECT value FROM json_each(?))
		SELECT user_id, manga_id FROM library_entry WHERE manga_id IN (SELECT id FROM changed)
		UNION
		SELECT user_id, manga_id FROM work_member WHERE manga_id IN (SELECT id FROM changed)
		ORDER BY manga_id`

func (db *DB) mangaAudience(ctx context.Context, manga []model.MangaID, query string) (map[model.UserID][]model.MangaID, error) {
	list, err := json.Marshal(manga)
	if err != nil {
		return nil, err
	}
	rows, err := db.r.QueryContext(ctx, query, string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.UserID][]model.MangaID{}
	for rows.Next() {
		var u model.UserID
		var m model.MangaID
		if err := rows.Scan(&u, &m); err != nil {
			return nil, err
		}
		out[u] = append(out[u], m)
	}
	return out, rows.Err()
}

func (db *DB) userIDs(ctx context.Context, query string, args ...any) ([]model.UserID, error) {
	rows, err := db.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.UserID
	for rows.Next() {
		var id model.UserID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// TaskRun reports when the named server task last started.
func (db *DB) TaskRun(ctx context.Context, name string) (time.Time, bool, error) {
	var at int64
	err := db.r.QueryRowContext(ctx, `SELECT last_at FROM task_run WHERE name = ?`, name).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return fromMillis(at), true, nil
}

// SetTaskRun records that the named server task started at.
func (db *DB) SetTaskRun(ctx context.Context, name string, at time.Time) error {
	_, err := db.w.ExecContext(ctx, `INSERT INTO task_run (name, last_at) VALUES (?, ?)
		ON CONFLICT DO UPDATE SET last_at = excluded.last_at`, name, at.UnixMilli())
	return err
}

// DeleteTaskRun forgets that the named server task ever ran.
func (db *DB) DeleteTaskRun(ctx context.Context, name string) error {
	_, err := db.w.ExecContext(ctx, `DELETE FROM task_run WHERE name = ?`, name)
	return err
}

// InstanceID names this server's data; see migration 0012.
func (db *DB) InstanceID(ctx context.Context) (string, error) {
	var id string
	err := db.r.QueryRowContext(ctx, `SELECT id FROM instance`).Scan(&id)
	return id, err
}

// SetLibraryUpdated records that the users' libraries were checked for new
// chapters at at; no users means every user.
func (db *DB) SetLibraryUpdated(ctx context.Context, at time.Time, uids ...model.UserID) error {
	if len(uids) == 0 {
		_, err := db.w.ExecContext(ctx, `UPDATE users SET library_updated_at = ?`, at.UnixMilli())
		return err
	}
	list, err := json.Marshal(uids)
	if err != nil {
		return err
	}
	_, err = db.w.ExecContext(ctx, `UPDATE users SET library_updated_at = ? WHERE id IN (SELECT value FROM json_each(?))`,
		at.UnixMilli(), string(list))
	return err
}

// LibraryUpdated reports when the user's library was last checked for new
// chapters; zero if never.
func (db *DB) LibraryUpdated(ctx context.Context, uid model.UserID) (time.Time, error) {
	var at sql.NullInt64
	err := db.r.QueryRowContext(ctx, `SELECT library_updated_at FROM users WHERE id = ?`, uid).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
	}
	return fromNullMillis(at), err
}
