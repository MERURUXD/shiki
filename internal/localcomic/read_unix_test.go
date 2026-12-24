//go:build unix

package localcomic

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestLocalSpecialFiles(t *testing.T) {
	t.Parallel()
	root, out := t.TempDir(), t.TempDir()
	putFixture(t, out, "1.png", fixturePNG(t))
	putFixture(t, root, "Book/1.png", fixturePNG(t))
	for name, target := range map[string]string{"escape": out, "Book/link.png": filepath.Join(out, "1.png")} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(root, "Book/pipe.png"), 0600); err != nil {
		t.Fatal(err)
	}
	books, n, err := Scan(t.Context(), root, nil)
	if err != nil || n != 3 || len(books) != 1 {
		t.Fatal(books, n, err)
	}
	for _, name := range []string{"escape/1.png", "Book/link.png", "Book/pipe.png"} {
		if _, err := Read(t.Context(), root, Page{Path: name}); err == nil {
			t.Fatal(name)
		}
	}
}

func TestVerifiedDirectorySurvivesPathReplacement(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	dir := filepath.Join(parent, "root")
	putFixture(t, dir, "Book/1.png", fixturePNG(t))
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err = os.Rename(dir, filepath.Join(parent, "original")); err != nil {
		t.Fatal(err)
	}
	putFixture(t, dir, "Book/1.png", []byte("replacement"))
	books, n, err := scanRoot(t.Context(), r, nil)
	if err != nil || n != 0 || len(books) != 1 {
		t.Fatal(books, n, err)
	}
	im, err := readRoot(t.Context(), r, *books[0].Cover)
	if err != nil {
		t.Fatal(err)
	}
	im.Close()
}
