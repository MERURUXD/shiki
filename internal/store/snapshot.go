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
	if _, err := db.w.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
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
	if err == nil {
		_, err = c.ExecContext(ctx, `VACUUM`)
	}
	return errors.Join(err, c.Close())
}

// FileSchemaVersion reads the schema version of a database file without
// changing it.
func FileSchemaVersion(ctx context.Context, path string) (int, error) {
	c, err := sql.Open(driverName, plainDSN(path, true))
	if err != nil {
		return 0, err
	}
	defer c.Close()
	var v int
	if err := c.QueryRowContext(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, fmt.Errorf("store: %s is not a Shiki database: %w", filepath.Base(path), err)
	}
	return v, nil
}
