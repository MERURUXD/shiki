// Package store persists Shiki's data in SQLite.
//
// One writer connection serialises all writes; a separate read-only pool
// serves queries concurrently under WAL. Every per-user function takes the
// owning model.UserID explicitly.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// ErrSchemaTooNew means the database was written by a newer Shiki.
var ErrSchemaTooNew = errors.New("store: database schema is newer than this build")

// ErrNotShiki means the file is a database of some other program.
var ErrNotShiki = errors.New("store: database was not made by Shiki")

type DB struct {
	w    *sql.DB
	r    *sql.DB
	path string
	// Statements on r for hot lookups where preparing a statement each time
	// costs more than running it.
	mangaStmt, mangaByIDsStmt, chapterStmt, downloadStmt    *sql.Stmt
	nextQueuedOneStmt, nextQueuedOneBusyStmt, nextRetryStmt *sql.Stmt
}

// Open opens or creates the database at path and applies pending
// migrations. A file that is not a valid database, or is another
// program's, is left untouched.
func Open(ctx context.Context, path string) (*DB, error) {
	w, err := sql.Open(driverName, dsn(path, false))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetConnMaxIdleTime(0)
	db := &DB{w: w, path: path}
	if err := db.checkOwn(ctx); err != nil {
		w.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if err := db.enableWAL(ctx); err != nil {
		w.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if err := db.migrate(ctx); err != nil {
		w.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	r, err := sql.Open(driverName, dsn(path, true))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(max(4, runtime.GOMAXPROCS(0)))
	db.r = r
	for _, s := range []struct {
		dst **sql.Stmt
		q   string
	}{
		{&db.mangaStmt, mangaByID},
		{&db.mangaByIDsStmt, mangaByIDsQuery},
		{&db.chapterStmt, chapterByID},
		{&db.downloadStmt, downloadByChapter},
		{&db.nextQueuedOneStmt, nextQueuedOneQuery},
		{&db.nextQueuedOneBusyStmt, nextQueuedOneBusyQuery},
		{&db.nextRetryStmt, nextQueuedRetryQuery},
	} {
		if *s.dst, err = r.PrepareContext(ctx, s.q); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: open %s: %w", path, err)
		}
	}
	return db, nil
}

func (db *DB) Close() error {
	var errs []error
	for _, s := range []*sql.Stmt{
		db.mangaStmt, db.mangaByIDsStmt, db.chapterStmt, db.downloadStmt,
		db.nextQueuedOneStmt, db.nextQueuedOneBusyStmt, db.nextRetryStmt,
	} {
		if s != nil {
			errs = append(errs, s.Close())
		}
	}
	return errors.Join(append(errs, db.r.Close(), db.w.Close())...)
}

const busyTimeout = 10 * time.Second

// walSizeLimit is what the WAL file is cut back to when it starts over.
const walSizeLimit = 64 << 20

func dsn(path string, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout.Milliseconds()))
	q.Add("_pragma", "foreign_keys(1)")
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Add("_pragma", "synchronous(NORMAL)")
		// A long read (an export, a backup) keeps checkpoints from getting
		// past it, so the WAL takes every write meanwhile; once it is reused
		// from the start, cut the file back rather than keep the peak.
		q.Add("_pragma", fmt.Sprintf("journal_size_limit(%d)", walSizeLimit))
		// Take the write lock when a transaction begins. A deferred
		// transaction that reads first and then writes cannot wait for
		// another process's writer: SQLite fails the upgrade with BUSY at
		// once instead of honouring busy_timeout. In-process this costs
		// nothing, since there is a single writer connection anyway.
		q.Set("_txlock", "immediate")
	}
	return "file:" + uriPathEscaper.Replace(filepath.ToSlash(path)) + "?" + q.Encode()
}

// SQLite URI filenames percent-decode the path and treat '?' and '#' as
// delimiters, so those characters must be escaped to keep the path exact.
var uriPathEscaper = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

type migration struct {
	version int
	name    string
	sql     string
}

var loadMigrations = sync.OnceValues(func() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	var ms []migration
	for _, e := range entries {
		num, _, ok := strings.Cut(e.Name(), "_")
		v, err := strconv.Atoi(num)
		if !ok || err != nil || v <= 0 {
			return nil, fmt.Errorf("bad migration file name %q", e.Name())
		}
		b, err := migrationFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{version: v, name: e.Name(), sql: string(b)})
	}
	slices.SortFunc(ms, func(a, b migration) int { return a.version - b.version })
	for i, m := range ms {
		if m.version != i+1 {
			return nil, fmt.Errorf("migration %s out of sequence", m.name)
		}
	}
	return ms, nil
})

// enableWAL switches the database to WAL, which then sticks to the file.
// checkOwn refuses a database that has tables but none of Shiki's
// migration record. Migrations create that record before anything else.
func (db *DB) checkOwn(ctx context.Context) error {
	var tables, own int
	err := db.w.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE name = 'schema_migrations')
		FROM sqlite_master WHERE type = 'table' AND substr(name, 1, 7) != 'sqlite_'`).Scan(&tables, &own)
	switch {
	case err != nil:
		return err
	case tables > 0 && own == 0:
		return ErrNotShiki
	}
	return nil
}

// The switch needs an exclusive lock and SQLite fails it with BUSY at once
// rather than waiting out busy_timeout, so two processes creating the
// same database together would race; retry for as long as busy_timeout
// would have waited.
func (db *DB) enableWAL(ctx context.Context) error {
	deadline := time.Now().Add(busyTimeout)
	for {
		var mode string
		err := db.w.QueryRowContext(ctx, `PRAGMA journal_mode=WAL`).Scan(&mode)
		switch {
		case err == nil && strings.EqualFold(mode, "wal"):
			return nil
		case err == nil:
			return fmt.Errorf("journal mode is %s, want wal", mode)
		case !isBusy(err) || time.Now().After(deadline):
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (db *DB) migrate(ctx context.Context) error {
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	// Fast path for already-current databases: skip CREATE TABLE IF NOT EXISTS
	// and an immediate write transaction when schema_migrations is already at
	// the latest version.
	var current int
	if err := db.w.QueryRowContext(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&current); err == nil {
		if current == len(ms) {
			return nil
		}
		if current > len(ms) {
			return fmt.Errorf("%w: database at version %d, build knows %d", ErrSchemaTooNew, current, len(ms))
		}
	}
	if _, err := db.w.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		return err
	}
	// Each step reads the version inside its own write transaction, so
	// another process opening the same database at the same time either
	// finds the migration already applied or waits for it.
	for {
		done := false
		var name string
		err := db.tx(ctx, func(tx *sql.Tx) error {
			var current int
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
				return err
			}
			if current > len(ms) {
				return fmt.Errorf("%w: database at version %d, build knows %d", ErrSchemaTooNew, current, len(ms))
			}
			if current == len(ms) {
				done = true
				return nil
			}
			m := ms[current]
			name = m.name
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				return err
			}
			if m.name == "0035_page_bookmarks.sql" {
				if err := backfillPageBookmarks(ctx, tx); err != nil {
					return err
				}
			}
			if m.name == "0039_mark_presets.sql" {
				if err := backfillMarkPresets(ctx, tx); err != nil {
					return err
				}
			}
			if m.name == "0043_uniform_presets.sql" {
				if err := backfillPresets(ctx, tx); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, m.version, now())
			return err
		})
		switch {
		case err != nil && name != "":
			return fmt.Errorf("migration %s: %w", name, err)
		case err != nil:
			return err
		case done:
			return nil
		}
	}
}

// tx runs fn in a write transaction on the single writer connection.
func (db *DB) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

func now() int64 { return time.Now().UnixMilli() }

// Stored times are read clamped to the years 0 to 9999 in UTC, which JSON
// and RFC 3339 can write. An RFC 3339 offset reaches past them, so a read
// time stored before such times were refused, or a chapter date from a
// source, would otherwise fail every answer that carries it.
var (
	minMillis = time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	maxMillis = time.Date(9999, 12, 31, 23, 59, 59, 999e6, time.UTC).UnixMilli()
)

func fromMillis(ms int64) time.Time { return time.UnixMilli(min(max(ms, minMillis), maxMillis)).UTC() }

// nullMillis maps the zero time to NULL.
func nullMillis(t time.Time) sql.NullInt64 {
	if t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UnixMilli(), Valid: true}
}

func fromNullMillis(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return fromMillis(v.Int64)
}
