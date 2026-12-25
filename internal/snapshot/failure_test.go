package snapshot_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/snapshot"
	"github.com/MERURUXD/shiki/internal/store"
)

// TestDamagedPluginsAreReported: a backup that cannot be made names every
// damaged plugin, without paths, until a backup succeeds.
func TestDamagedPluginsAreReported(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newServer(t)
	second := store.PluginRecord{ID: "novella", Version: "1.0.0", SHA256: strings.Repeat("ab", 32), Manifest: []byte("{}")}
	if _, err := s.db.InstallPlugin(ctx, second, nil); err != nil {
		t.Fatal(err)
	}
	secondFile := filepath.Join(s.src.PluginDir, plugin.ModuleFilename(second.ID, second.SHA256))
	if err := os.WriteFile(secondFile, []byte("fictional damage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.src.PluginDir, fictionFile)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "backups")
	var logs bytes.Buffer
	m, err := snapshot.New(snapshot.Config{Source: s.src, Dir: dir, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if f := m.LastFailure(); f != nil {
		t.Fatalf("failure before any backup: %+v", f)
	}

	_, err = m.Create(ctx)
	var damaged *snapshot.DamagedPluginsError
	if !errors.As(err, &damaged) || !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("backup with damaged plugins = %v", err)
	}
	want := []string{"fiction", "novella"}
	if got := slices.Sorted(slices.Values(damaged.IDs)); !slices.Equal(got, want) {
		t.Errorf("damaged = %v, want %v", got, want)
	}
	if msg := err.Error(); strings.Contains(msg, ".wasm") || strings.Contains(msg, s.dir) {
		t.Errorf("message names a file: %s", msg)
	}
	if !strings.Contains(logs.String(), fictionFile) || !strings.Contains(logs.String(), filepath.Base(secondFile)) {
		t.Errorf("log does not name the files: %s", logs.String())
	}
	f := m.LastFailure()
	if f == nil || f.Auto || f.At.IsZero() || !slices.Equal(slices.Sorted(slices.Values(f.DamagedPlugins)), want) {
		t.Fatalf("last failure = %+v", f)
	}

	// A backup its caller gave up changes nothing.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.Create(gone); err == nil {
		t.Error("cancelled backup succeeded")
	}
	if m.LastFailure() != f {
		t.Errorf("cancelled backup recorded: %+v", m.LastFailure())
	}

	if err := s.db.UninstallPlugin(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.src.PluginDir, fictionFile), []byte(fictionModule), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(ctx); err != nil {
		t.Fatal(err)
	}
	if f := m.LastFailure(); f != nil {
		t.Errorf("failure outlived a good backup: %+v", f)
	}
}

func TestScheduledFailureIsReported(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	if err := os.Remove(filepath.Join(s.src.PluginDir, fictionFile)); err != nil {
		t.Fatal(err)
	}
	m, err := snapshot.New(snapshot.Config{Source: s.src, Dir: filepath.Join(t.TempDir(), "backups"), Every: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	deadline := time.Now().Add(30 * time.Second)
	for m.LastFailure() == nil {
		if time.Now().After(deadline) {
			t.Fatal("no failure reported")
		}
		time.Sleep(time.Millisecond)
	}
	if f := m.LastFailure(); !f.Auto || !slices.Equal(f.DamagedPlugins, []string{"fiction"}) {
		t.Errorf("last failure = %+v", f)
	}
}
