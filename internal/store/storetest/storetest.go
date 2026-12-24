// Package storetest provides fast isolated SQLite databases for tests by
// cloning a freshly migrated database once per test binary.
package storetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/store"
)

var (
	tmplOnce  sync.Once
	tmplBytes []byte
	tmplIDOff int
	tmplErr   error
)

func loadTemplate(t testing.TB) ([]byte, int) {
	t.Helper()
	tmplOnce.Do(func() {
		dir, err := os.MkdirTemp("", "shiki-storetest-tmpl-*")
		if err != nil {
			tmplErr = err
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "shiki.db")
		ctx := context.Background()
		db, err := store.Open(ctx, path)
		if err != nil {
			tmplErr = err
			return
		}
		id, err := db.InstanceID(ctx)
		if err != nil {
			_ = db.Close()
			tmplErr = err
			return
		}
		if err := db.Close(); err != nil {
			tmplErr = err
			return
		}
		b, err := os.ReadFile(path)
		if err != nil {
			tmplErr = err
			return
		}
		idBytes := []byte(id)
		off := bytes.Index(b, idBytes)
		if off < 0 || bytes.LastIndex(b, idBytes) != off {
			tmplErr = fmt.Errorf("expected unique instance id %q in template database", id)
			return
		}
		tmplBytes = b
		tmplIDOff = off
	})
	if tmplErr != nil {
		t.Fatalf("storetest template: %v", tmplErr)
	}
	return tmplBytes, tmplIDOff
}

// SeedFile writes a freshly migrated empty Shiki SQLite database with a fresh
// random instance ID to path. Callers may then open path with store.Open or
// shiki.New without re-running every migration.
func SeedFile(t testing.TB, path string) {
	t.Helper()
	tmpl, off := loadTemplate(t)
	buf := bytes.Clone(tmpl)
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	hex.Encode(buf[off:off+32], raw[:])
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, werr := f.Write(buf)
	cerr := f.Close()
	if werr != nil {
		t.Fatal(werr)
	}
	if cerr != nil {
		t.Fatal(cerr)
	}
}

// OpenAt seeds path with a freshly migrated empty database, opens it via
// store.Open, and registers db.Close on t.Cleanup.
func OpenAt(t testing.TB, path string) *store.DB {
	t.Helper()
	SeedFile(t, path)
	db, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Open creates an isolated migrated database in t.TempDir().
func Open(t testing.TB) *store.DB {
	t.Helper()
	return OpenAt(t, filepath.Join(t.TempDir(), "shiki.db"))
}
