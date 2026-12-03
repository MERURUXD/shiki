package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/snapshot"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestWaitForShutdownRestoresSignalHandling(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stopped := false
	err := waitForShutdown(ctx, func() { stopped = true }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Fatal("signal notification was still active when graceful shutdown started")
	}
}

func TestRestoreCommandRestoresDatabaseAndKeepsPreviousDirectory(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	u, err := db.CreateUser(ctx, "reader", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "backup.zip")
	if _, err := snapshot.Write(ctx, snapshot.Source{DB: db, Version: "test"}, archive); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "data")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := "old-data"
	if err := os.WriteFile(filepath.Join(target, marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restore([]string{"-data", target, archive}); err != nil {
		t.Fatal(err)
	}
	previous, err := filepath.Glob(target + ".before-restore-*")
	if err != nil || len(previous) != 1 {
		t.Fatalf("saved directory = %v, %v", previous, err)
	}
	if _, err := os.Stat(filepath.Join(previous[0], marker)); err != nil {
		t.Fatal(err)
	}
	restored, err := store.Open(ctx, filepath.Join(target, "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restored.Close() })
	if got, err := restored.User(ctx, u.ID); err != nil || got.Name != "reader" {
		t.Fatalf("restored user = %+v, %v", got, err)
	}
}
