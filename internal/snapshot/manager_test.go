package snapshot_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/snapshot"
)

// TestDeleteWhileDownloading: a backup being downloaded can still be
// deleted, by hand or by the schedule's pruning. It leaves the list at
// once, the download finishes intact, and its file goes once the download
// closes it. Windows refuses to remove a file another handle has open
// unless that handle shares delete access.
func TestDeleteWhileDownloading(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const (
		manual  = "shiki-20260101-000000.000.zip"
		autoOld = "shiki-auto-20260102-000000.000.zip"
		autoNew = "shiki-auto-20260103-000000.000.zip"
	)
	content := map[string][]byte{}
	for _, name := range []string{manual, autoOld, autoNew} {
		content[name] = []byte("archive " + name)
		if err := os.WriteFile(filepath.Join(dir, name), content[name], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := snapshot.New(snapshot.Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	open := map[string]*os.File{}
	for _, name := range []string{manual, autoOld} {
		f, _, err := m.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		open[name] = f
	}

	if err := m.Delete(manual); err != nil {
		t.Errorf("deleting a backup being downloaded: %v", err)
	}
	m.SetSchedule(0, 1) // prunes autoOld, which is being downloaded
	all, err := m.List()
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(all))
	for i, b := range all {
		names[i] = b.Name
	}
	if !slices.Equal(names, []string{autoNew}) {
		t.Errorf("listed while downloads are open: %v", names)
	}
	if err := m.Delete(manual); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("deleting it again: %v", err)
	}

	for name, f := range open {
		got, err := io.ReadAll(f)
		if err != nil || !bytes.Equal(got, content[name]) {
			t.Errorf("download of %s = %q, %v", name, got, err)
		}
		f.Close()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if !slices.Equal(left, []string{autoNew}) {
		t.Errorf("files left once downloads closed: %v", left)
	}
}
