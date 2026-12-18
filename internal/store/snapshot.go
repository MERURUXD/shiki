package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
)

// SchemaVersion is the schema version this build migrates databases to.
func SchemaVersion() int {
	ms, err := loadMigrations()
	if err != nil {
		panic(err) // the migrations are embedded; a bad set fails every test
	}
	return len(ms)
}

// plainDSN opens a database file without switching it to WAL, for files
// that are not the live database.
func plainDSN(path string, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	if readOnly {
		q.Add("mode", "ro")
	} else {
		q.Add("_pragma", "secure_delete(1)")
	}
	return "file:" + uriPathEscaper.Replace(filepath.ToSlash(path)) + "?" + q.Encode()
}

// Snapshot writes a consistent copy of the database to path, which must
// not exist. Login sessions and tracker logins are left out, overwritten in
// the file and not merely unlinked, so a restored copy cannot revive a
// revoked session and carries no tracker credentials; users log in to
// their trackers again.
// Password hashes and secret source settings stay: a server restored from
// it must keep its accounts and sources.
func (db *DB) Snapshot(ctx context.Context, path string) error {
	// A connection of its own: on the writer the copy would hold up every
	// write, and the readers are query_only, which refuses VACUUM INTO.
	// Read-only, it copies one read snapshot while writes go on.
	src, err := sql.Open(driverName, plainDSN(db.path, true))
	if err != nil {
		return err
	}
	_, err = src.ExecContext(ctx, `VACUUM INTO ?`, path)
	if err = errors.Join(err, src.Close()); err != nil {
		return fmt.Errorf("store: snapshot: %w", err)
	}
	c, err := sql.Open(driverName, plainDSN(path, false))
	if err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, `DELETE FROM token`)
	if err == nil {
		_, err = c.ExecContext(ctx, `DELETE FROM tracker_login`)
	}
	// Restoring onto another machine must not clone a device or its consent.
	if err == nil {
		_, err = c.ExecContext(ctx, `DELETE FROM syncyomi_removal; DELETE FROM syncyomi`)
	}
	if err == nil {
		_, err = c.ExecContext(ctx, `VACUUM`)
	}
	return errors.Join(err, c.Close())
}

type PluginHash struct {
	ID     string
	SHA256 string
}

type SnapshotMetadata struct {
	Schema  int
	Plugins []PluginHash
}

// ReadSnapshotMetadata reads an offline database without migrating it.
// SQLite checks integrity and foreign keys for supported schemas.
func ReadSnapshotMetadata(ctx context.Context, path string) (SnapshotMetadata, error) {
	var meta SnapshotMetadata
	c, err := sql.Open(driverName, plainDSN(path, true))
	if err != nil {
		return meta, err
	}
	defer c.Close()
	if err := c.QueryRowContext(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&meta.Schema); err != nil {
		return meta, fmt.Errorf("store: %s is not a Shiki database: %w", filepath.Base(path), err)
	}
	if meta.Schema < 1 {
		return meta, errors.New("store: snapshot database has no applied migrations")
	}
	if meta.Schema > SchemaVersion() {
		return meta, nil
	}
	var result string
	if err := c.QueryRowContext(ctx, `PRAGMA quick_check(1)`).Scan(&result); err != nil {
		return meta, fmt.Errorf("store: checking snapshot database: %w", err)
	}
	if result != "ok" {
		return meta, fmt.Errorf("store: snapshot database failed integrity check: %s", result)
	}
	// quick_check does not inspect foreign keys.
	var violation int
	err = c.QueryRowContext(ctx, `SELECT 1 FROM pragma_foreign_key_check LIMIT 1`).Scan(&violation)
	switch {
	case err == nil:
		return meta, errors.New("store: snapshot database has foreign key violations")
	case !errors.Is(err, sql.ErrNoRows):
		return meta, fmt.Errorf("store: checking snapshot database foreign keys: %w", err)
	}
	if meta.Schema < 4 { // The plugin table was added in migration 0004.
		return meta, nil
	}

	rows, err := c.QueryContext(ctx, `SELECT id, sha256 FROM plugin ORDER BY id`)
	if err != nil {
		return meta, err
	}
	defer rows.Close()
	for rows.Next() {
		var p PluginHash
		if err := rows.Scan(&p.ID, &p.SHA256); err != nil {
			return meta, err
		}
		meta.Plugins = append(meta.Plugins, p)
	}
	return meta, rows.Err()
}
