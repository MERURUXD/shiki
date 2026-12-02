package datadir_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAcquireLongWindowsPath(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{255, 275} {
		if len(dir)+1 >= size {
			t.Fatalf("test parent is too long for a %d-character path: %q", size, dir)
		}
		path := filepath.Join(dir, strings.Repeat("a", size-len(dir)-1))
		lock := acquire(t, path)
		if lock.Path() != path {
			t.Fatalf("Path() = %q, want %q", lock.Path(), path)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		requireInUse(t, path)
	}
}
