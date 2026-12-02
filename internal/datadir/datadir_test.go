//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || illumos || windows

package datadir_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/MERURUXD/shiki/internal/datadir"
)

func acquire(t *testing.T, path string) *datadir.Lock {
	t.Helper()
	lock, err := datadir.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	return lock
}

func requireInUse(t *testing.T, path string) {
	t.Helper()
	lock, err := datadir.Acquire(path)
	if lock != nil {
		_ = lock.Close()
	}
	if !errors.Is(err, datadir.ErrInUse) {
		t.Fatalf("Acquire(%q) = %v, want ErrInUse", path, err)
	}
}

func TestAcquire(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "new", "parent")
	path := filepath.Join(parent, "data")
	lock := acquire(t, path)
	if !filepath.IsAbs(lock.Path()) {
		t.Fatalf("Path() = %q, want an absolute path", lock.Path())
	}
	requireInUse(t, path)
	acquire(t, filepath.Join(parent, "other"))
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	acquire(t, path)
	if err := lock.Close(); err != nil {
		t.Fatalf("repeated Close: %v", err)
	}
	requireInUse(t, path)
}

func TestAcquireAcrossProcesses(t *testing.T) {
	const childPath = "SHIKI_TEST_LEASE_PATH"
	if path := os.Getenv(childPath); path != "" {
		requireInUse(t, path)
		return
	}
	lock := acquire(t, filepath.Join(t.TempDir(), "data"))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestAcquireAcrossProcesses$")
	cmd.Env = append(cmd.Environ(), childPath+"="+lock.Path())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child contention check: %v\n%s", err, output)
	}
}

func TestAcquireAcrossDirectoryReplacement(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "data")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	lock := acquire(t, path)
	if err := os.Rename(path, filepath.Join(parent, "old")); err != nil {
		t.Fatal(err)
	}
	requireInUse(t, path)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	requireInUse(t, path)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	acquire(t, path)
}

func TestAcquireCanonicalAliases(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realParent := filepath.Join(parent, "real")
	path := filepath.Join(realParent, "data")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	parentAlias := filepath.Join(parent, "parent-alias")
	symlink(t, realParent, parentAlias)
	targetAlias := filepath.Join(parent, "target-alias")
	symlink(t, path, targetAlias)

	lock := acquire(t, targetAlias)
	if lock.Path() != path {
		t.Fatalf("Path() = %q, want %q", lock.Path(), path)
	}
	requireInUse(t, path)
	requireInUse(t, filepath.Join(parentAlias, "data"))

	missing := filepath.Join(realParent, "new", "missing")
	if got := acquire(t, filepath.Join(parentAlias, "new", "missing")).Path(); got != missing {
		t.Fatalf("Path() = %q, want %q", got, missing)
	}
	requireInUse(t, missing)
}

func TestAcquireRejectsDanglingSymlink(t *testing.T) {
	parent := t.TempDir()
	missing := filepath.Join(parent, "missing")
	// Windows needs the destination to exist initially to create a directory symlink.
	if err := os.Mkdir(missing, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "dangling")
	symlink(t, missing, link)
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, filepath.Join(link, "new", "data")} {
		lock, err := datadir.Acquire(path)
		if lock != nil {
			_ = lock.Close()
		}
		if err == nil {
			t.Fatalf("Acquire(%q) succeeded through a dangling symlink", path)
		}
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling symlink destination should remain missing: %v", err)
	}
}

func TestAcquireRejectsInvalidTarget(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.VolumeName(file) + string(filepath.Separator)
	for _, path := range []string{"", root, file, filepath.Join(file, "data")} {
		lock, err := datadir.Acquire(path)
		if lock != nil {
			_ = lock.Close()
		}
		if err == nil {
			t.Fatalf("Acquire(%q) succeeded with an invalid target", path)
		}
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
}
