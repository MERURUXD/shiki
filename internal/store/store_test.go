package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

var (
	testDBTmplOnce  sync.Once
	testDBTmplBytes []byte
	testDBTmplIDOff int
	testDBTmplErr   error
)

func seedTestDB(t testing.TB, path string) {
	t.Helper()
	testDBTmplOnce.Do(func() {
		dir, err := os.MkdirTemp("", "shiki-store-tmpl-*")
		if err != nil {
			testDBTmplErr = err
			return
		}
		defer os.RemoveAll(dir)
		p := filepath.Join(dir, "shiki.db")
		ctx := context.Background()
		db, err := Open(ctx, p)
		if err != nil {
			testDBTmplErr = err
			return
		}
		id, err := db.InstanceID(ctx)
		if err != nil {
			_ = db.Close()
			testDBTmplErr = err
			return
		}
		if err := db.Close(); err != nil {
			testDBTmplErr = err
			return
		}
		b, err := os.ReadFile(p)
		if err != nil {
			testDBTmplErr = err
			return
		}
		idBytes := []byte(id)
		off := bytes.Index(b, idBytes)
		if off < 0 || bytes.LastIndex(b, idBytes) != off {
			testDBTmplErr = fmt.Errorf("expected unique instance id %q in template database", id)
			return
		}
		testDBTmplBytes = b
		testDBTmplIDOff = off
	})
	if testDBTmplErr != nil {
		t.Fatalf("store test template: %v", testDBTmplErr)
	}
	buf := bytes.Clone(testDBTmplBytes)
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	hex.Encode(buf[testDBTmplIDOff:testDBTmplIDOff+32], raw[:])
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}
}

func openAt(t *testing.T, path string) *DB {
	t.Helper()
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openTest(t testing.TB) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shiki.db")
	seedTestDB(t, path)
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestReopenKeepsDataAndAppliesNoMigrationTwice(t *testing.T) {
	t.Parallel()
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

// TestConcurrentOpenFreshDatabase opens one new database from several
// handles at once, as two processes sharing a data directory would; every
// Open must succeed and each migration must be applied exactly once.
func TestConcurrentOpenFreshDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for round := range 5 {
		t.Run(fmt.Sprintf("round_%d", round), func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "shiki.db")
			const n = 6
			dbs := make([]*DB, n)
			errs := make([]error, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() { dbs[i], errs[i] = Open(ctx, path) })
			}
			wg.Wait()
			for i, db := range dbs {
				if errs[i] != nil {
					t.Errorf("round %d, opener %d: %v", round, i, errs[i])
				}
				if db != nil {
					var applied int
					if err := db.r.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
						t.Error(err)
					} else if applied != len(ms) {
						t.Errorf("round %d: schema_migrations has %d rows, want %d", round, applied, len(ms))
					}
					_ = db.Close()
				}
			}
		})
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

// TestOpenLeavesOtherDatabasesUntouched: a valid SQLite database of some
// other program is refused and not migrated into.
func TestOpenLeavesOtherDatabasesUntouched(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "other.db")
	other, err := sql.Open(driverName, "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(ctx, `CREATE TABLE notes (body TEXT); INSERT INTO notes VALUES ('keep me')`); err != nil {
		t.Fatal(err)
	}
	other.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if db, err := Open(ctx, path); !errors.Is(err, ErrNotShiki) {
		if err == nil {
			db.Close()
		}
		t.Fatalf("Open = %v, want ErrNotShiki", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("Open changed another program's database (%v)", err)
	}
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("Open left a WAL file: %v", err)
	}
}

func TestMigrationFilesAreSequential(t *testing.T) {
	t.Parallel()
	if _, err := loadMigrations(); err != nil {
		t.Fatal(err)
	}
}

func TestConnectionPragmas(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

// TestUpgradeKeepsData builds a database at schema version 1 with data in
// it, then opens it with the current build.
func TestUpgradeKeepsData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shiki.db")
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) < 2 {
		t.Skip("only one migration")
	}
	old, err := sql.Open(driverName, dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	old.SetMaxOpenConns(1)
	for _, q := range []string{
		`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL) STRICT`,
		ms[0].sql,
		`INSERT INTO schema_migrations VALUES (1, 0)`,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'alice', 'user', 0)`,
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'fake', 'plugin', 'Fake')`,
		`INSERT INTO manga (id, source_id, url, title, created_at) VALUES (1, 1, '/m', 'M', 0)`,
		`INSERT INTO chapter (id, manga_id, url, name, fetched_at) VALUES (1, 1, '/c', 'C', 0)`,
		`INSERT INTO chapter_state (user_id, chapter_id, read, last_page, updated_at) VALUES (1, 1, 1, 9, 0)`,
	} {
		if _, err := old.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	db := openAt(t, path)
	states, err := db.ChapterStates(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if s := states[1]; !s.Read || s.LastPage != 9 {
		t.Fatalf("state after upgrade = %+v", s)
	}
	var version int
	if err := db.r.QueryRowContext(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil || version != len(ms) {
		t.Fatalf("version = %d, %v; want %d", version, err, len(ms))
	}
}

// TestUpgradeKeepsTracks opens a database from before track records kept
// their backup entry.
func TestUpgradeKeepsTracks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := upgradeFrom(t, 9,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'alice', 'user', 0)`,
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'fake', 'plugin', 'Fake')`,
		`INSERT INTO manga (id, source_id, url, title, created_at) VALUES (1, 1, '/m', 'M', 0)`,
		`INSERT INTO track (user_id, manga_id, tracker, remote_id, status, last_chapter_read, started_at)
			VALUES (1, 1, 2, 1001, 1, 4.5, 1709337600000)`,
	)
	tracks, err := db.Tracks(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 1 || tracks[0].RemoteID != 1001 || tracks[0].LastChapterRead != 4.5 ||
		tracks[0].StartedAt.UnixMilli() != 1709337600000 {
		t.Fatalf("tracks after upgrade = %+v", tracks)
	}
	exp, err := db.ExportUser(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(exp.Manga) != 1 || len(exp.Manga[0].Tracks) != 1 || exp.Manga[0].Tracks[0].Backup != nil {
		t.Fatalf("export after upgrade = %+v", exp.Manga)
	}
}

func TestUpgradeKeepsCategories(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := upgradeFrom(t, 10,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'alice', 'user', 0)`,
		`INSERT INTO category (id, user_id, name, sort, in_update) VALUES (1, 1, 'Later', 0, 'exclude')`,
	)
	cats, err := db.Categories(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(cats) != 4 || cats[0].InUpdate != model.InclusionExclude || cats[0].InDownload != model.InclusionUnset {
		t.Fatalf("categories after upgrade = %+v", cats)
	}
}

func TestUpgradeKeepsChapterAndBackupHistoryData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := upgradeFrom(t, 17,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'alice', 'user', 0)`,
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'fake', 'plugin', 'Fake')`,
		`INSERT INTO source_alias (source_id, mihon_id) VALUES (1, 42)`,
		`INSERT INTO manga (id, source_id, url, title, created_at) VALUES (1, 1, '/m', 'M', 0)`,
		`INSERT INTO chapter (id, manga_id, url, name, fetched_at) VALUES (1, 1, '/c', 'C', 0)`,
		`INSERT INTO chapter_state (user_id, chapter_id, read, last_read_at, updated_at, residue)
			VALUES (1, 1, 1, 2000, 3000, x'5001')`,
		`INSERT INTO backup_residue (user_id, data, imported_at) VALUES (1, x'5002', 3000)`,
	)
	got, err := db.ExportUser(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Manga) != 1 || len(got.Manga[0].Chapters) != 1 {
		t.Fatalf("exported manga = %+v", got.Manga)
	}
	c := got.Manga[0].Chapters[0]
	if !c.State.Read || c.State.LastReadAt.UnixMilli() != 2000 || !bytes.Equal(c.Residue, []byte{0x50, 1}) ||
		len(c.HistoryResidue) != 0 || len(got.SourceResidue) != 0 || !bytes.Equal(got.BackupResidue, []byte{0x50, 2}) {
		t.Fatalf("export after upgrade: chapter=%+v, backup residue=%x, source residue=%+v", c, got.BackupResidue, got.SourceResidue)
	}
}

func TestUpgradeCombinesMihonReadingSnapshots(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := upgradeFrom(t, 18,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'alice', 'user', 0)`,
		`INSERT INTO source (id, key, kind, name) VALUES (1, 'fake', 'plugin', 'Fake')`,
		`INSERT INTO manga (id, source_id, url, title, created_at) VALUES (1, 1, '/m', 'M', 0)`,
		`INSERT INTO chapter (id, manga_id, url, name, fetched_at) VALUES (1, 1, '/c', 'C', 0)`,
		`INSERT INTO chapter_state (user_id, chapter_id, read, last_read_at, updated_at) VALUES (1, 1, 1, 4000, 4000)`,
		`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported)
			VALUES (1, 1, 2000, 80, 1), (1, 1, 4000, 100, 1), (1, 1, 1000, 40, 1),
			       (1, 1, 3000, 10, 0), (1, 1, 5000, 20, 0)`,
	)
	check := func(want time.Duration) {
		t.Helper()
		s, err := db.Stats(ctx, 1, StatsQuery{Top: 1})
		if err != nil || s.Duration != want {
			t.Fatalf("stats duration = %v, want %v (%v)", s.Duration, want, err)
		}
	}
	check(120 * time.Millisecond)
	var count int
	if err := db.r.QueryRowContext(ctx, `SELECT count(*) FROM read_event WHERE imported = 1`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("imported snapshots after migration = %d, %v", count, err)
	}
	if err := db.PatchChapterStates(ctx, 1, []model.ChapterID{1}, StatePatch{Read: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	stats, err := db.Stats(ctx, 1, StatsQuery{})
	if err != nil || stats.ChaptersRead != 1 {
		t.Fatalf("marking unread erased a past read: %+v, %v", stats, err)
	}
	if n, err := db.ClearHistory(ctx, 1, HistoryClear{Chapters: []model.ChapterID{1}}); err != nil || n != 1 {
		t.Fatalf("clear history = %d, %v", n, err)
	}
	check(0)
}

// upgradeFrom builds a database at the given version holding rows, then
// opens it, which upgrades it to the latest.
func upgradeFrom(t *testing.T, version int, rows ...string) *DB {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shiki.db")
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open(driverName, dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	old.SetMaxOpenConns(1)
	qs := []string{`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL) STRICT`}
	for _, m := range ms[:version] {
		qs = append(qs, m.sql, fmt.Sprintf(`INSERT INTO schema_migrations VALUES (%d, 0)`, m.version))
	}
	for _, q := range append(qs, rows...) {
		if _, err := old.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	return openAt(t, path)
}

// TestSnapshotLetsWritesGoOn: a backup copies one read snapshot without
// taking the write lock, so an open write neither blocks it nor ends up
// in it.
func TestSnapshotLetsWritesGoOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	if _, err := db.CreateUser(ctx, "alice", model.RoleUser, ""); err != nil {
		t.Fatal(err)
	}
	tx, err := db.w.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO users (name, role, created_at) VALUES ('bob', 'user', 0)`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "copy.db")
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.Snapshot(sctx, path); err != nil {
		t.Fatalf("snapshot during a write: %v", err)
	}
	c, err := sql.Open(driverName, plainDSN(path, true))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var names string
	if err := c.QueryRowContext(ctx, `SELECT group_concat(name) FROM users`).Scan(&names); err != nil || names != "alice" {
		t.Fatalf("copied users %q, %v", names, err)
	}
}

// TestUpgradeKeepsUserIDFloor: rebuilding user_id_floor as STRICT keeps
// the highest deleted id and the trigger that raises it.
func TestUpgradeKeepsUserIDFloor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := upgradeFrom(t, 22,
		`INSERT INTO users (id, name, role, created_at) VALUES (1, 'alice', 'user', 0), (7, 'bob', 'user', 0), (3, 'carol', 'user', 0)`,
		`DELETE FROM users WHERE id = 7`,
	)
	u, err := db.CreateUser(ctx, "dave", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if u.ID != 8 {
		t.Fatalf("new user after upgrade = %d, want 8", u.ID)
	}
	if _, err := db.DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if u, err = db.CreateUser(ctx, "erin", model.RoleUser, ""); err != nil || u.ID != 9 {
		t.Fatalf("user after deleting the newest = %d, %v; want 9", u.ID, err)
	}
	var strict bool
	if err := db.r.QueryRowContext(ctx, `SELECT strict FROM pragma_table_list WHERE name = 'user_id_floor'`).Scan(&strict); err != nil || !strict {
		t.Fatalf("user_id_floor strict = %v, %v", strict, err)
	}
}
