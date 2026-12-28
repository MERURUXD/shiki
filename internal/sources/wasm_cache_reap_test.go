package sources_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

func dirFileStats(t *testing.T, root string) (files int, totalBytes int64) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files++
		totalBytes += info.Size()
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return files, totalBytes
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestProbeWasmMemoryAndDiskCacheUnbounded(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dataDir, "shiki.db"))

	wazeroCacheDir := filepath.Join(dataDir, "cache", "wazero")
	pluginDir := filepath.Join(dataDir, "plugins")
	downloadsDir := filepath.Join(dataDir, "downloads")

	const idleTimeout = 80 * time.Millisecond
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:    wazeroCacheDir,
		IdleTimeout: idleTimeout,
		Transport:   fictionSite(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(context.Background()) })

	m, err := sources.New(sources.Config{
		DB:        db,
		Runtime:   rt,
		Dir:       pluginDir,
		Downloads: downloadsDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	// Pre-populate an offline CBZ archive in downloads/ that must never be touched
	// by plugin install/uninstall or wazero cache pruning.
	cbzPath := filepath.Join(downloadsDir, "fiction.cbz")
	if err := os.WriteFile(cbzPath, []byte("PK\x03\x04fictional-offline-cbz-archive-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantCBZSum := sha256File(t, cbzPath)

	// Part 1: 4 rounds of InstallFile + Uninstall must leave both plugins/ and cache/wazero/ empty,
	// while keeping downloads/fiction.cbz intact.
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("probe-disk-%d", i)
		wasm := plugintest.ManifestStub(fmt.Sprintf(`{"abi":1,"id":%q,"version":"1.%d.0","sources":[{"key":%q,"name":"Probe","lang":"zh"}]}`, id, i, id))
		if _, err := m.InstallFile(ctx, wasm); err != nil {
			t.Fatalf("round %d install: %v", i, err)
		}
		if err := m.Uninstall(ctx, id); err != nil {
			t.Fatalf("round %d uninstall: %v", i, err)
		}
	}

	pluginFiles, pluginBytes := dirFileStats(t, pluginDir)
	cacheFiles, cacheBytes := dirFileStats(t, wazeroCacheDir)
	if pluginFiles != 0 || pluginBytes != 0 {
		t.Errorf("plugins/ after 4 install+uninstall rounds = %d files (%d bytes), want 0 files (0 bytes)", pluginFiles, pluginBytes)
	}
	if cacheFiles != 0 || cacheBytes != 0 {
		t.Errorf("cache/wazero/ after 4 install+uninstall rounds = %d files (%d bytes), want 0 files (0 bytes)", cacheFiles, cacheBytes)
	}
	if gotSum := sha256File(t, cbzPath); gotSum != wantCBZSum {
		t.Fatalf("downloads/fiction.cbz checksum changed: got %s, want %s", gotSum, wantCBZSum)
	}

	// Part 2: Load 5 distinct plugins, wait past 6x IdleTimeout, run double GC, and verify
	// raw wasm bytecode is released from heap and calling any plugin reloads it from disk.
	var totalRawBytes int64
	wasms := make([][]byte, 5)
	// First plugin handles both manifest and popular browse; all 5 carry 4 MiB
	// custom sections so totalRawBytes stays ~20 MiB while compiling in
	// milliseconds instead of compiling 5 full Go WASI runtimes.
	browseStub := plugintest.StaticReply([]byte(`{"result":{"abi":1,"id":"fiction","version":"1.0.0","sources":[{"key":"fiction","name":"Fiction","lang":"zh"}],"manga":[{"url":"/m/1","title":"甲"}]}}`))
	pad0 := make([]byte, 4<<20)
	wasms[0] = plugintest.WithCustomSection(browseStub, "shiki-test-pad", pad0)
	totalRawBytes += int64(len(wasms[0]))
	for i := 1; i < len(wasms); i++ {
		id := fmt.Sprintf("probe-mem-%d", i+1)
		stub := plugintest.ManifestStub(fmt.Sprintf(`{"abi":1,"id":%q,"version":"2.%d.0","sources":[{"key":%q,"name":"Probe","lang":"zh"}]}`, id, i+1, id))
		pad := make([]byte, 4<<20)
		pad[0] = byte(i)
		wasms[i] = plugintest.WithCustomSection(stub, "shiki-test-pad", pad)
		totalRawBytes += int64(len(wasms[i]))
	}

	goruntime.GC()
	goruntime.GC()
	var before goruntime.MemStats
	goruntime.ReadMemStats(&before)

	// Let each plugin go idle before the next loads. wazero v1.12.0 leaves a
	// stale pointer to a closed module in its engine's sorted module list, one
	// per module that was open at once at most, and how many distinct modules
	// those pointers keep depends on the addresses the modules were mapped at.
	// With one open at a time that is a single module, so the heap shows what
	// the plugins themselves retain.
	for i, wasm := range wasms {
		if _, err := m.InstallFile(ctx, wasm); err != nil {
			t.Fatalf("install probe-mem-%d: %v", i+1, err)
		}
		time.Sleep(4 * idleTimeout)
	}

	// Wait > 6x IdleTimeout so the reaper drops all idle instances and compiled modules.
	time.Sleep(8 * idleTimeout)
	goruntime.GC()
	goruntime.GC()
	var after goruntime.MemStats
	goruntime.ReadMemStats(&after)
	// Keep the input buffers alive across both heap samples so collecting them
	// cannot offset raw WASM retained by the runtime.
	goruntime.KeepAlive(wasms)

	var netHeapDelta int64
	if after.HeapAlloc > before.HeapAlloc {
		netHeapDelta = int64(after.HeapAlloc - before.HeapAlloc)
	}
	// If Plugin.wasm is still retained for all 5 plugins, netHeapDelta will be >= totalRawBytes (~29 MiB).
	// Once released, netHeapDelta should be well below half of totalRawBytes.
	if maxAllowed := totalRawBytes / 2; netHeapDelta >= maxAllowed {
		t.Errorf("HeapAlloc net delta after idle reap = %d KiB (raw wasm total = %d KiB), want < %d KiB",
			netHeapDelta>>10, totalRawBytes>>10, maxAllowed>>10)
	}

	// Verify a reaped plugin automatically reloads from disk and serves a call normally.
	srcs, err := db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var targetID int64
	for _, s := range srcs {
		if s.Key == "fiction" {
			targetID = int64(s.ID)
			items, _, err := m.Browse(ctx, s.ID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
			if err != nil || len(items) == 0 {
				t.Fatalf("browse after idle reap = %d items, err = %v", len(items), err)
			}
			break
		}
	}
	if targetID == 0 {
		t.Fatal("fiction source not found")
	}
	if gotSum := sha256File(t, cbzPath); gotSum != wantCBZSum {
		t.Fatalf("downloads/fiction.cbz checksum changed after reload: got %s, want %s", gotSum, wantCBZSum)
	}
}

func TestWazeroCachePruneOnUpgradeAndStartup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dataDir, "shiki.db"))

	wazeroCacheDir := filepath.Join(dataDir, "cache", "wazero")
	pluginDir := filepath.Join(dataDir, "plugins")
	downloadsDir := filepath.Join(dataDir, "downloads")

	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:  wazeroCacheDir,
		Transport: fictionSite(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := sources.New(sources.Config{
		DB:        db,
		Runtime:   rt,
		Dir:       pluginDir,
		Downloads: downloadsDir,
	})
	if err != nil {
		rt.Close(context.Background())
		t.Fatal(err)
	}

	cbzPath := filepath.Join(downloadsDir, "fiction.cbz")
	if err := os.WriteFile(cbzPath, []byte("PK\x03\x04offline-cbz-keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantCBZSum := sha256File(t, cbzPath)

	wasmA1 := plugintest.ManifestStub(`{"abi":1,"id":"plug-a","version":"1.0.0","sources":[{"key":"plug-a","name":"A","lang":"zh"}]}`)
	wasmA2 := plugintest.ManifestStub(`{"abi":1,"id":"plug-a","version":"1.1.0","sources":[{"key":"plug-a","name":"A","lang":"zh"}]}`)
	wasmB := plugintest.ManifestStub(`{"abi":1,"id":"plug-b","version":"1.0.0","sources":[{"key":"plug-b","name":"B","lang":"zh"}]}`)

	if _, err := m.InstallFile(ctx, wasmA1); err != nil {
		t.Fatal(err)
	}
	if _, err := m.InstallFile(ctx, wasmB); err != nil {
		t.Fatal(err)
	}
	// Upgrade plug-a: old v1.0.0 cache artifact must be pruned, leaving 2 compiled files + 1 index.json = 3 files.
	if _, err := m.InstallFile(ctx, wasmA2); err != nil {
		t.Fatal(err)
	}
	if files, _ := dirFileStats(t, wazeroCacheDir); files != 3 {
		t.Fatalf("cache/wazero/ files after upgrade = %d, want 3 (2 active compiled artifacts + index.json)", files)
	}

	// Uninstall plug-b: leaves only plug-a v1.1.0 compiled artifact + index.json = 2 files.
	if err := m.Uninstall(ctx, "plug-b"); err != nil {
		t.Fatal(err)
	}
	if files, _ := dirFileStats(t, wazeroCacheDir); files != 2 {
		t.Fatalf("cache/wazero/ files after uninstalling plug-b = %d, want 2 (1 active compiled artifact + index.json)", files)
	}

	m.Close()
	if err := rt.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Plant an orphaned cache file in the active wazero subdir and a stale wazero version subdir.
	entries, err := os.ReadDir(wazeroCacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var activeSubdir string
	for _, e := range entries {
		if e.IsDir() {
			activeSubdir = filepath.Join(wazeroCacheDir, e.Name())
			break
		}
	}
	if activeSubdir == "" {
		t.Fatal("active wazero cache subdir not found")
	}
	orphanFile := filepath.Join(activeSubdir, "deadbeef-orphan-cache-entry")
	if err := os.WriteFile(orphanFile, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleDir := filepath.Join(wazeroCacheDir, "wazero-v0.0.0-old")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "old-entry"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Restart runtime and manager: startup must prune both the orphan file and stale version dir,
	// while keeping plug-a v1.1.0's cache artifact intact.
	rt2, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:  wazeroCacheDir,
		Transport: fictionSite(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt2.Close(context.Background()) })

	m2, err := sources.New(sources.Config{
		DB:      db,
		Runtime: rt2,
		Dir:     pluginDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m2.Close)

	if _, err := os.Stat(orphanFile); !os.IsNotExist(err) {
		t.Fatalf("orphan cache file still exists after startup: %v", err)
	}
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("stale wazero version dir still exists after startup: %v", err)
	}
	if files, _ := dirFileStats(t, wazeroCacheDir); files != 2 {
		t.Fatalf("cache/wazero/ files after startup prune = %d, want 2 (1 active compiled artifact + index.json)", files)
	}
	if gotSum := sha256File(t, cbzPath); gotSum != wantCBZSum {
		t.Fatalf("downloads/fiction.cbz checksum changed after startup prune: got %s, want %s", gotSum, wantCBZSum)
	}
}

// TestIdleRecompileUninstallVsMissingModuleFile verifies that:
//   - a concurrent Uninstall while an idle-reaped plugin is reloading its .wasm
//     converges to the uninstalled-source error instead of a misleading
//     "install the same version again to repair it" message;
//   - an unclosed plugin whose .wasm file is genuinely missing on disk still
//     returns model.ErrUnavailable with the repair hint.
func TestIdleRecompileUninstallVsMissingModuleFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()
	db := storetest.OpenAt(t, filepath.Join(dataDir, "shiki.db"))

	const idleTimeout = 50 * time.Millisecond
	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:    plugintest.CacheDir(t),
		SharedCache: true,
		IdleTimeout: idleTimeout,
		Transport:   fictionSite(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(context.Background()) })

	pluginDir := filepath.Join(dataDir, "plugins")
	m, err := sources.New(sources.Config{
		DB:      db,
		Runtime: rt,
		Dir:     pluginDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	waitReaped := func() {
		// Wait > 6x IdleTimeout so the reaper drops idle instances and compiled module.
		time.Sleep(8 * idleTimeout)
	}

	wasm := plugintest.Fiction(t, nil)

	// 1. Concurrent Uninstall during idle-reaped recompile must not report
	// the misleading repair hint for the removed module file.
	inst1, err := m.InstallFile(ctx, wasm)
	if err != nil {
		t.Fatal(err)
	}
	src := findSourceID(t, ctx, db, "fiction")
	waitReaped()

	loaderEntered := make(chan struct{})
	releaseLoader := make(chan struct{})
	var enterOnce sync.Once
	if err := sources.WrapPluginLoader(ctx, m, "fiction", func() {
		enterOnce.Do(func() { close(loaderEntered) })
		<-releaseLoader
	}); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, _, callErr := m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
		errCh <- callErr
	}()

	<-loaderEntered
	if err := m.Uninstall(ctx, "fiction"); err != nil {
		close(releaseLoader)
		t.Fatalf("uninstall: %v", err)
	}
	oldPath := filepath.Join(pluginDir, plugin.ModuleFilename(inst1.Record.ID, inst1.Record.SHA256))
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		close(releaseLoader)
		t.Fatalf("uninstalled module file %s still exists: %v", oldPath, err)
	}
	close(releaseLoader)

	err = <-errCh
	if !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("browse during concurrent uninstall err = %v, want model.ErrUnavailable", err)
	}
	if strings.Contains(err.Error(), "install the same version again to repair it") {
		t.Fatalf("browse during concurrent uninstall leaked repair hint: %v", err)
	}
	if !strings.Contains(err.Error(), "no installed plugin serves") {
		t.Fatalf("browse during concurrent uninstall err = %v, want uninstalled-source message", err)
	}

	// 2. Unclosed plugin with a genuinely missing .wasm file on disk still
	// surfaces model.ErrUnavailable with the repair hint (not plugin.ErrClosed).
	inst2, err := m.InstallFile(ctx, wasm)
	if err != nil {
		t.Fatal(err)
	}
	waitReaped()

	missingPath := filepath.Join(pluginDir, plugin.ModuleFilename(inst2.Record.ID, inst2.Record.SHA256))
	if err := os.Remove(missingPath); err != nil {
		t.Fatalf("remove module file: %v", err)
	}

	_, _, err = m.Browse(ctx, src, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("browse with missing module file err = %v, want model.ErrUnavailable", err)
	}
	if errors.Is(err, plugin.ErrClosed) {
		t.Fatalf("browse with missing module file misclassified as plugin.ErrClosed: %v", err)
	}
	if !strings.Contains(err.Error(), "install the same version again to repair it") {
		t.Fatalf("browse with missing module file err = %v, want repair hint", err)
	}
}
