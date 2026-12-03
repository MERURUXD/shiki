package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileAtomicReportsDirectorySyncFailureAfterReplace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("directory sync failed")
	err := writeFileAtomic(path, []byte("new"), 0o600, func(parent string) error {
		if parent != dir {
			t.Errorf("sync directory = %q, want %q", parent, dir)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "new" {
			t.Errorf("file at directory sync = %q, want new contents", data)
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("writeFileAtomic error = %v, want %v", err, wantErr)
	}
}

func TestWriteFileAtomicReplacesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture")
	for _, contents := range []string{"old", "new"} {
		if err := WriteFileAtomic(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new" {
		t.Errorf("file after replacement = %q, want new contents", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Errorf("directory after replacement = %v, want only %q", entries, filepath.Base(path))
	}
}
