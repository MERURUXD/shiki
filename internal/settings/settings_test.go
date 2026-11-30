package settings

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func openDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestServerSettingsStoreOnlyWhatDiffers(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	s, err := Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Server() != DefaultServer() {
		t.Fatalf("fresh settings = %+v", s.Server())
	}
	var applied []Server
	s.OnServerChange(func(c Server) { applied = append(applied, c) })

	got, err := s.UpdateServer(ctx, func(c *Server) { c.DownloadsAtOnce = 5; c.BackupKeep = 7 })
	if err != nil || got.DownloadsAtOnce != 5 {
		t.Fatalf("update = %+v, %v", got, err)
	}
	stored, _ := db.ServerSettings(ctx)
	if len(stored) != 1 || stored["downloadsAtOnce"] != "5" {
		t.Fatalf("stored = %v", stored) // backupKeep 7 is the default
	}
	if len(applied) != 1 || applied[0] != got {
		t.Fatalf("applied = %+v", applied)
	}

	// All or nothing: one bad value refuses the whole change.
	if _, err := s.UpdateServer(ctx, func(c *Server) { c.BackupKeep = 3; c.ImageCacheMiB = 1 }); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("tiny image cache: %v", err)
	}
	if s.Server() != got || len(applied) != 1 {
		t.Fatalf("after a refused change: %+v, applied %d", s.Server(), len(applied))
	}
	// Setting a value back to its default removes it.
	if _, err := s.UpdateServer(ctx, func(c *Server) { c.DownloadsAtOnce = 3 }); err != nil {
		t.Fatal(err)
	}
	if stored, _ := db.ServerSettings(ctx); len(stored) != 0 {
		t.Fatalf("stored = %v", stored)
	}
}

func TestStoredSettingsThatNoLongerFitAreIgnored(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	err := db.ReplaceServerSettings(ctx, map[string]string{
		"backupKeep":      "12",
		"downloadsAtOnce": "500",    // out of range
		"imageCacheMiB":   `"big"`,  // wrong type
		"flareSolverr":    `"http"`, // no such setting
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultServer()
	want.BackupKeep = 12
	if s.Server() != want {
		t.Fatalf("loaded %+v, want %+v", s.Server(), want)
	}
}
