package httpapi

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/snapshot"
)

func TestServerBackupCreateCancelledOnShutdown(t *testing.T) {
	t.Parallel()
	backupDir := filepath.Join(t.TempDir(), "backups")

	var blockMu sync.Mutex
	var blockNext bool
	inPin := make(chan struct{}, 1)
	releasePin := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releasePin) }) }
	t.Cleanup(unblock)

	var mgr *snapshot.Manager
	e := newEnv(t, func(cfg *Config) {
		var err error
		mgr, err = snapshot.New(snapshot.Config{
			Source: snapshot.Source{
				DB:      cfg.DB,
				Version: "test",
				PinPluginFiles: func() func() {
					blockMu.Lock()
					block := blockNext
					blockMu.Unlock()
					if block {
						select {
						case inPin <- struct{}{}:
						default:
						}
						<-releasePin
					}
					return func() {}
				},
			},
			Dir: backupDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(mgr.Close)
		cfg.Backups = mgr
	})
	admin := e.setupAdmin().AccessToken

	// Make a baseline backup first to verify shutdown leaves it intact.
	var baseline api.ServerBackup
	e.want(http.StatusCreated, "POST", "/api/v1/server-backups", admin, nil, &baseline)
	baselineBytes, err := os.ReadFile(filepath.Join(backupDir, baseline.Name))
	if err != nil {
		t.Fatal(err)
	}

	blockMu.Lock()
	blockNext = true
	blockMu.Unlock()

	type result struct {
		status int
		err    api.Error
	}
	done := make(chan result, 1)
	go func() {
		var apiErr api.Error
		status := e.call("POST", "/api/v1/server-backups", admin, nil, &apiErr)
		done <- result{status: status, err: apiErr}
	}()

	select {
	case <-inPin:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server backup to enter PinPluginFiles")
	}

	// Simulate graceful shutdown: CloseStreams closes s.stopping without canceling r.Context().
	e.h.CloseStreams()
	unblock()

	select {
	case res := <-done:
		if res.status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (body=%+v)", res.status, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server backup request to return")
	}

	if logs := e.log.String(); strings.Contains(logs, "request failed") {
		t.Fatalf("unexpected error log on shutdown cancel: %s", logs)
	}
	if f := mgr.LastFailure(); f != nil {
		t.Fatalf("LastFailure = %+v, want nil", f)
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, ent := range entries {
		names = append(names, ent.Name())
	}
	if !slices.Equal(names, []string{baseline.Name}) {
		t.Fatalf("backup dir entries = %v, want [%s]", names, baseline.Name)
	}
	gotBaseline, err := os.ReadFile(filepath.Join(backupDir, baseline.Name))
	if err != nil || !bytes.Equal(gotBaseline, baselineBytes) {
		t.Fatalf("baseline backup corrupted or missing: err=%v", err)
	}
}

func TestServerBackupCreateRejectedAfterShutdown(t *testing.T) {
	t.Parallel()
	backupDir := filepath.Join(t.TempDir(), "backups")

	var pinCalls atomic.Int32
	e := newEnv(t, func(cfg *Config) {
		mgr, err := snapshot.New(snapshot.Config{
			Source: snapshot.Source{
				DB:      cfg.DB,
				Version: "test",
				PinPluginFiles: func() func() {
					pinCalls.Add(1)
					return func() {}
				},
			},
			Dir: backupDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(mgr.Close)
		cfg.Backups = mgr
	})
	admin := e.setupAdmin().AccessToken

	e.h.CloseStreams()

	var apiErr api.Error
	status := e.call("POST", "/api/v1/server-backups", admin, nil, &apiErr)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%+v)", status, apiErr)
	}
	if got := pinCalls.Load(); got != 0 {
		t.Fatalf("PinPluginFiles calls = %d, want 0", got)
	}
	if logs := e.log.String(); strings.Contains(logs, "request failed") {
		t.Fatalf("unexpected error log after shutdown: %s", logs)
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("backup dir entries = %d, want 0", len(entries))
	}
}
