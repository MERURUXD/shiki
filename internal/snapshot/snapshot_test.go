package snapshot_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/snapshot"
	"github.com/MERURUXD/shiki/internal/store"
)

type server struct {
	dir string
	db  *store.DB
	src snapshot.Source
}

// newServer lays out a fictional data directory: a database with an
// account and a live session, and one plugin module.
func newServer(t *testing.T) *server {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(filepath.Join(dir, "plugins"), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, filepath.Join(dir, "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	u, err := db.CreateFirstAdmin(ctx, "admin", "fictional-hash")
	if err != nil {
		t.Fatal(err)
	}
	pair := store.TokenPair{Access: []byte("access-digest"), Refresh: []byte("refresh-digest"),
		AccessExpires: time.Now().Add(time.Hour), RefreshExpires: time.Now().Add(24 * time.Hour)}
	if err := db.CreateSession(ctx, u.ID, "fictional-hash", []byte("session"), pair); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugins", "fiction-0123456789abcdef.wasm"), []byte("\x00asm fiction"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveTrackerLogin(ctx, u.ID, model.TrackerLogin{Tracker: model.TrackerAniList, RemoteUser: "1",
		Username: "admin", AccessToken: "tracker-access-secret", RefreshToken: "tracker-refresh-secret"}); err != nil {
		t.Fatal(err)
	}
	return &server{dir: dir, db: db, src: snapshot.Source{DB: db, PluginDir: filepath.Join(dir, "plugins"), Version: "test"}}
}

func TestWriteAndRestore(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	archive := filepath.Join(t.TempDir(), "backup.zip")
	man, err := snapshot.Write(ctx, s.src, archive)
	if err != nil {
		t.Fatal(err)
	}
	if man.Format != snapshot.Format || man.Schema != store.SchemaVersion() || len(man.Plugins) != 1 {
		t.Fatalf("manifest = %+v", man)
	}
	if info, _ := os.Stat(archive); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("archive mode %v", info.Mode())
	}

	// Restore over an existing data directory, which is kept aside.
	target := filepath.Join(t.TempDir(), "restored")
	os.MkdirAll(target, 0o700)
	os.WriteFile(filepath.Join(target, "old.txt"), []byte("old"), 0o600)
	aside, err := snapshot.Restore(ctx, archive, target)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(aside, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("old data directory not kept aside: %v", err)
	}
	// Not even in free pages of the file.
	if raw, _ := os.ReadFile(filepath.Join(target, "shiki.db")); bytes.Contains(raw, []byte("access-digest")) || bytes.Contains(raw, []byte("refresh-digest")) {
		t.Fatal("the restored database holds a session token")
	}
	if raw, _ := os.ReadFile(filepath.Join(target, "shiki.db")); bytes.Contains(raw, []byte("tracker-access-secret")) || bytes.Contains(raw, []byte("tracker-refresh-secret")) {
		t.Fatal("the restored database holds tracker credentials")
	}
	if b, err := os.ReadFile(filepath.Join(target, "plugins", "fiction-0123456789abcdef.wasm")); err != nil || string(b) != "\x00asm fiction" {
		t.Fatalf("plugin module: %q, %v", b, err)
	}
	db, err := store.Open(ctx, filepath.Join(target, "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, hash, err := db.Credentials(ctx, "admin"); err != nil || hash != "fictional-hash" {
		t.Fatalf("account after restore: %q, %v", hash, err)
	}
	if _, err := db.AccessTokenUser(ctx, []byte("access-digest")); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("a session survived the restore: %v", err)
	}
}

func rewrite(t *testing.T, archive string, edit func(name string, b []byte) (string, []byte)) string {
	t.Helper()
	zr, err := zip.OpenReader(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	out := filepath.Join(t.TempDir(), "edited.zip")
	f, _ := os.Create(out)
	zw := zip.NewWriter(f)
	for _, zf := range zr.File {
		rc, _ := zf.Open()
		var buf bytes.Buffer
		buf.ReadFrom(rc)
		rc.Close()
		name, b := edit(zf.Name, buf.Bytes())
		w, _ := zw.Create(name)
		w.Write(b)
	}
	zw.Close()
	f.Close()
	return out
}

func TestRestoreRefusesBadArchives(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	archive := filepath.Join(t.TempDir(), "backup.zip")
	if _, err := snapshot.Write(ctx, s.src, archive); err != nil {
		t.Fatal(err)
	}
	newer := rewrite(t, archive, func(n string, b []byte) (string, []byte) {
		if n == "manifest.json" {
			b = bytes.Replace(b, []byte(`"format": 1`), []byte(`"format": 2`), 1)
		}
		return n, b
	})
	escape := rewrite(t, archive, func(n string, b []byte) (string, []byte) {
		if filepath.Ext(n) == ".wasm" {
			n = "../evil.wasm"
		}
		return n, b
	})
	target := filepath.Join(t.TempDir(), "data")
	os.MkdirAll(target, 0o700)
	os.WriteFile(filepath.Join(target, "keep.txt"), []byte("keep"), 0o600)
	if _, err := snapshot.Restore(ctx, newer, target); !errors.Is(err, snapshot.ErrNewer) {
		t.Fatalf("newer format: %v", err)
	}
	if _, err := snapshot.Restore(ctx, escape, target); err == nil {
		t.Fatal("restored an archive with a path outside the data directory")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(target), "evil.wasm")); err == nil {
		t.Fatal("a file escaped the archive")
	}
	if b, err := os.ReadFile(filepath.Join(target, "keep.txt")); err != nil || string(b) != "keep" {
		t.Fatal("a refused restore touched the data directory")
	}
	entries, _ := os.ReadDir(filepath.Dir(target))
	if len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestScheduleKeepsTheNewest(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	dir := filepath.Join(t.TempDir(), "backups")
	m, err := snapshot.New(snapshot.Config{Source: s.src, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	manual, err := m.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("mine"), 0o600)
	m.Close()

	m, err = snapshot.New(snapshot.Config{Source: s.src, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	m.SetSchedule(30*time.Millisecond, 2) // switched on while running
	deadline := time.Now().Add(10 * time.Second)
	for {
		all, _ := m.List()
		auto := 0
		for _, b := range all {
			if b.Auto {
				auto++
			}
		}
		if auto == 2 && len(all) == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("backups = %+v", all)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // a few more rounds
	m.Close()
	all, _ := m.List()
	if len(all) != 3 || all[len(all)-1].Name != manual.Name {
		t.Fatalf("after pruning: %+v", all)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Fatal("pruning removed a file that is not a backup")
	}
	// Keeping fewer removes the surplus at once, even with the schedule off.
	m.SetSchedule(0, 1)
	if all, _ := m.List(); len(all) != 2 || !all[0].Auto || all[1].Name != manual.Name {
		t.Fatalf("after keeping one: %+v", all)
	}
	if err := m.Delete("../shiki.db"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("delete outside the backups: %v", err)
	}
	f, b, err := m.Open(manual.Name)
	if err != nil || b.Size == 0 {
		t.Fatalf("open = %+v, %v", b, err)
	}
	f.Close()
}

// TestRestoreFromInsideTheDataDirectory: scheduled backups live in the
// data directory, and restoring one of them must work.
func TestRestoreFromInsideTheDataDirectory(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	m, err := snapshot.New(snapshot.Config{Source: s.src, Dir: filepath.Join(s.dir, "backups")})
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Create(ctx)
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	s.db.Close() // the server is stopped
	aside, err := snapshot.Restore(ctx, filepath.Join(s.dir, "backups", b.Name), s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(aside, "backups", b.Name)); err != nil {
		t.Fatalf("the archive did not move aside with the old data: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "shiki.db")); err != nil {
		t.Fatal(err)
	}
}
