package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func openAt(t *testing.T, path string) *DB {
	t.Helper()
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openTest(t *testing.T) *DB {
	return openAt(t, filepath.Join(t.TempDir(), "shiki.db"))
}

func TestReopenKeepsDataAndAppliesNoMigrationTwice(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shiki.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db = openAt(t, path)
	if _, err := db.User(ctx, u.ID); err != nil {
		t.Fatalf("user lost after reopen: %v", err)
	}
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	var applied int
	if err := db.r.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != len(ms) {
		t.Fatalf("schema_migrations has %d rows, want %d", applied, len(ms))
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shiki.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.w.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (9999, 0)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(ctx, path); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("Open = %v, want ErrSchemaTooNew", err)
	}
}

func TestOpenLeavesInvalidFileUntouched(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shiki.db")
	junk := bytes.Repeat([]byte("this is not an sqlite database\n"), 200)
	if err := os.WriteFile(path, junk, 0o600); err != nil {
		t.Fatal(err)
	}

	if db, err := Open(context.Background(), path); err == nil {
		db.Close()
		t.Fatal("Open succeeded on a non-database file")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, junk) {
		t.Fatal("Open modified a file it could not read")
	}
}

func TestMigrationFilesAreSequential(t *testing.T) {
	if _, err := loadMigrations(); err != nil {
		t.Fatal(err)
	}
}

func TestConnectionPragmas(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	for _, c := range []struct {
		conn interface {
			QueryRowContext(context.Context, string, ...any) *sql.Row
		}
		pragma string
		want   string
	}{
		{db.w, "foreign_keys", "1"},
		{db.w, "journal_mode", "wal"},
		{db.r, "foreign_keys", "1"},
		{db.r, "query_only", "1"},
	} {
		var got string
		if err := c.conn.QueryRowContext(ctx, "PRAGMA "+c.pragma).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("PRAGMA %s = %s, want %s", c.pragma, got, c.want)
		}
	}
	if _, err := db.r.ExecContext(ctx, `DELETE FROM users`); err == nil {
		t.Error("read pool accepted a write")
	}
}

func TestOpenPathWithSpecialCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "漫画 data #1 %41")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Skipf("file system rejects the name: %v", err)
	}
	path := filepath.Join(dir, "shiki.db")
	db := openAt(t, path)
	if _, err := db.EnsureLocalUser(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database not at %s: %v", path, err)
	}
}
