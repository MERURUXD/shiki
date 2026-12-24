package snapshot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestUnpackStopsWhenCanceled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	db := openValidationDB(t, ctx, filepath.Join(dir, dbName))
	archive := filepath.Join(dir, "backup.zip")
	writeValidationArchive(t, ctx, db, archive, validationManifest(t))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	dest := t.TempDir()
	if err := unpack(canceled, archive, dest); !errors.Is(err, context.Canceled) {
		t.Fatalf("unpack with a canceled context = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, dbName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("database was unpacked after cancellation: %v", err)
	}
}

func TestStaleStagingIsRemoved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := openValidationDB(t, ctx, filepath.Join(root, "source.db"))
	archive := filepath.Join(root, "backup.zip")
	writeValidationArchive(t, ctx, db, archive, validationManifest(t))
	data := filepath.Join(root, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(root, ".data"+stagedInfix+"123")
	// Staging of a data directory named "data.restore-1", not of "data".
	other := filepath.Join(root, ".data"+stagedInfix+"1"+stagedInfix+"456")
	leave := func() {
		t.Helper()
		for _, d := range []string{stale, other} {
			if err := os.MkdirAll(filepath.Join(d, pluginsDir), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(step string) {
		t.Helper()
		if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s left the interrupted restore's staging: %v", step, err)
		}
		if _, err := os.Stat(other); err != nil {
			t.Fatalf("%s removed another data directory's staging: %v", step, err)
		}
	}

	leave()
	if err := CheckInterrupted(data); err != nil {
		t.Fatal(err)
	}
	check("CheckInterrupted")

	leave()
	if _, err := Restore(ctx, archive, data); err != nil {
		t.Fatal(err)
	}
	check("Restore")
}

func TestRenamesSyncTheParentDirectory(t *testing.T) {
	var synced []string
	prev := syncDir
	syncDir = func(dir string) error {
		synced = append(synced, dir)
		return nil
	}
	t.Cleanup(func() { syncDir = prev })

	ctx := context.Background()
	root := t.TempDir()
	db := openValidationDB(t, ctx, filepath.Join(root, "source.db"))
	backups := filepath.Join(root, "backups")
	if err := os.Mkdir(backups, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Write(ctx, Source{DB: db}, filepath.Join(backups, "backup.zip")); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(synced, backups) {
		t.Fatalf("Write synced %q, want %q", synced, backups)
	}

	synced = nil
	parent := filepath.Join(root, "parent")
	data, stage := filepath.Join(parent, "data"), filepath.Join(parent, "stage")
	for _, d := range []string{data, stage} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := restoreDirectory(stage, data, os.Rename); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(synced, parent) {
		t.Fatalf("restoreDirectory synced %q, want %q", synced, parent)
	}
}

func TestSafeName(t *testing.T) {
	t.Parallel()
	for _, n := range []string{"fiction-0123456789abcdef.wasm", "a.wasm"} {
		if !safeName(n) {
			t.Errorf("safeName(%q) = false", n)
		}
	}
	bad := []string{"", ".", "..", ".hidden.wasm", "../a.wasm", "a/b.wasm", `a\b.wasm`, "c:a.wasm"}
	if runtime.GOOS == "windows" {
		// Whether a device name with an extension is reserved depends on
		// the Windows version, so only bare ones are listed.
		bad = append(bad, "CON", "nul", "COM1", "CONIN$")
	}
	for _, n := range bad {
		if safeName(n) {
			t.Errorf("safeName(%q) = true", n)
		}
	}
}
