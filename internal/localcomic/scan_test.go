package localcomic

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func fixturePNG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 3, 4))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func putFixture(t *testing.T, root, name string, data []byte) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func packFixture(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for name, data := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestScanBooks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pic := fixturePNG(t)
	for _, name := range []string{"A2/cover.PNG", "A2/2/10.png", "A2/2/2.png", "A10/1.png"} {
		putFixture(t, root, name, pic)
	}
	putFixture(t, root, "A2/ComicInfo.xml", []byte("<ComicInfo><Series>Moon</Series><Writer>A</Writer><Summary>B</Summary></ComicInfo>"))
	putFixture(t, root, "A2/10.cbz", packFixture(t, map[string][]byte{"dir/10.png": pic, "dir/2.png": pic, "ComicInfo.xml": []byte("<ComicInfo><Title>Home</Title><Number>10.5</Number></ComicInfo>")}))
	putFixture(t, root, "Z.ZIP", packFixture(t, map[string][]byte{"1.png": pic, "cover.png": pic, "ComicInfo.xml": []byte("<ComicInfo><Title>Stars</Title></ComicInfo>")}))
	var done, fail int
	books, n, err := Scan(t.Context(), root, func(d, f int) { done, fail = d, f })
	if err != nil || n != 0 || done != 3 || fail != 0 || len(books) != 3 {
		t.Fatalf("%+v %d %v progress %d %d", books, n, err, done, fail)
	}
	b := books[0]
	if b.Path != "A2" || b.Title != "Moon" || b.Author != "A" || b.Description != "B" || b.Cover.Path != "A2/cover.PNG" || len(b.Chapters) != 2 {
		t.Fatalf("%+v", b)
	}
	c, d := b.Chapters[0], b.Chapters[1]
	if c.Path != "A2/2" || c.Number != 2 || c.Pages[0].Path != "A2/2/2.png" || d.Name != "Home" || d.Number != 10.5 || d.Pages[0] != (Page{"A2/10.cbz", "dir/2.png"}) {
		t.Fatalf("%+v", b.Chapters)
	}
	if books[1].Chapters[0].Path != "A10" || books[1].Cover.Path != "A10/1.png" || books[2].Title != "Stars" || books[2].Cover.Entry != "cover.png" || len(books[2].Chapters[0].Pages) != 1 {
		t.Fatal(books)
	}
	for _, p := range []Page{*b.Cover, c.Pages[0], d.Pages[0], *books[2].Cover} {
		im, err := Read(t.Context(), root, p)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(im.Body)
		im.Close()
		if err != nil || !bytes.Equal(data, pic) || im.ContentType != "image/png" || im.ETag == "" {
			t.Fatal("bad image")
		}
	}
	again, _, err := Scan(t.Context(), root, nil)
	if err != nil || !reflect.DeepEqual(books, again) {
		t.Fatal("unstable rescan")
	}
	putFixture(t, root, "A2/1/1.png", pic)
	again, _, err = Scan(t.Context(), root, nil)
	if err != nil || !reflect.DeepEqual(b.Chapters, again[0].Chapters[1:]) {
		t.Fatal("changed chapter identities")
	}
}

// Finder stores the extended attributes of each file it compresses under
// __MACOSX, in an AppleDouble file that keeps the original's extension.
func TestScanFinderArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pic := fixturePNG(t)
	attrs := append([]byte{0x00, 0x05, 0x16, 0x07, 0x00, 0x02, 0x00, 0x00}, "Mac OS X        "...)
	files := map[string][]byte{
		"Book/1.png": pic, "Book/2.png": pic, "Book/.DS_Store": attrs,
		"Book/ComicInfo.xml":    []byte("\ufeff<?xml version=\"1.0\" encoding=\"utf-8\"?><ComicInfo><Series>Moon</Series></ComicInfo>"),
		"__MACOSX/Book/._1.png": attrs, "__MACOSX/Book/._2.png": attrs, "__MACOSX/Book/._ComicInfo.xml": attrs,
	}
	putFixture(t, root, "Book.zip", packFixture(t, files))
	books, failed, err := Scan(t.Context(), root, nil)
	if err != nil || failed != 0 || len(books) != 1 || books[0].Title != "Moon" {
		t.Fatalf("Scan = %+v, %d failed, %v; want one book and no failures", books, failed, err)
	}
	want := []Page{{"Book.zip", "Book/1.png"}, {"Book.zip", "Book/2.png"}}
	if got := books[0].Chapters[0].Pages; !reflect.DeepEqual(got, want) {
		t.Fatalf("pages = %v, want %v", got, want)
	}

	// Hidden files alone are not a book, and a damaged page still fails one.
	putFixture(t, root, "Book.zip", packFixture(t, map[string][]byte{"__MACOSX/._1.png": attrs}))
	if books, failed, err = Scan(t.Context(), root, nil); err != nil || failed != 1 || len(books) != 0 {
		t.Fatalf("hidden files only: Scan = %+v, %d failed, %v; want one failure", books, failed, err)
	}
	files["Book/2.png"] = pic[:len(pic)-12]
	putFixture(t, root, "Book.zip", packFixture(t, files))
	if _, failed, err = Scan(t.Context(), root, nil); err != nil || failed != 1 {
		t.Fatalf("damaged page: %d failed, %v; want one failure", failed, err)
	}
}

func TestScanInvalid(t *testing.T) {
	t.Parallel()
	pic := fixturePNG(t)
	for _, name := range []string{"../out", "/out", "C:/out", "a//b", "a/./b", "a\\b", "bomb", "fake.png", "broken"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			putFixture(t, root, "Good/1.png", pic)
			files := map[string][]byte{"1.png": pic, name: pic}
			if name == "bomb" {
				files[name] = make([]byte, 1<<20)
			}
			if name == "fake.png" {
				files = map[string][]byte{"1.png": pic[:len(pic)-12]}
			}
			data := packFixture(t, files)
			if name == "broken" {
				data = data[:15]
			}
			putFixture(t, root, "secret.cbz", data)
			books, n, err := Scan(t.Context(), root, nil)
			if err != nil || n == 0 || len(books) != 1 || books[0].Title != "Good" {
				t.Fatalf("%v %d %v", books, n, err)
			}
			if _, err := Read(t.Context(), root, Page{"secret.cbz", "1.png"}); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("unsafe read %v", err)
			}
		})
	}
}

func TestReadReplacement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pic := fixturePNG(t)
	putFixture(t, root, "Book/1.png", pic)
	putFixture(t, root, "Book/2.jpg", []byte("fake"))
	putFixture(t, root, "Book/ComicInfo.xml", []byte("<ComicInfo>"))
	books, n, err := Scan(t.Context(), root, nil)
	if err != nil || n != 2 || len(books) != 1 || len(books[0].Chapters[0].Pages) != 1 {
		t.Fatalf("%v %d %v", books, n, err)
	}
	p := *books[0].Cover
	putFixture(t, root, p.Path, []byte("fake"))
	for _, q := range []Page{p, {"../secret.png", ""}, {"/secret.png", ""}, {"Book/1.png", "1.png"}, {"Book/../1.png", ""}} {
		if _, err := Read(t.Context(), root, q); err == nil || strings.Contains(err.Error(), root) || strings.Contains(err.Error(), q.Path) {
			t.Fatalf("unsafe read %v", err)
		}
	}
}

func TestScanUnavailable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if _, _, err := Scan(t.Context(), filepath.Join(root, "secret"), nil); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	putFixture(t, root, "Book/1.png", fixturePNG(t))
	if b, _, err := Scan(ctx, root, func(int, int) { cancel() }); !errors.Is(err, context.Canceled) || b != nil {
		t.Fatal(b, err)
	}
	if _, err := Read(ctx, root, Page{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestArchiveUnsafeHeaders(t *testing.T) {
	t.Parallel()
	pic := fixturePNG(t)
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"1.png", 0600}, {"link", os.ModeSymlink | 0600}, {"pipe", os.ModeNamedPipe | 0600},
	} {
		root := t.TempDir()
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		for _, h := range []struct {
			name string
			mode os.FileMode
		}{{"1.png", 0600}, tc} {
			header := &zip.FileHeader{Name: h.name}
			header.SetMode(h.mode)
			w, err := z.CreateHeader(header)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = w.Write(pic); err != nil {
				t.Fatal(err)
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		putFixture(t, root, "bad.zip", b.Bytes())
		books, n, err := Scan(t.Context(), root, nil)
		if err != nil || n != 1 || len(books) != 0 {
			t.Fatal(tc, books, n, err)
		}
		if _, err := Read(t.Context(), root, Page{"bad.zip", "1.png"}); err == nil {
			t.Fatal(tc)
		}
	}
}

func TestScanLimits(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pic := fixturePNG(t)
	putFixture(t, root, "Book/1.png", pic)
	putFixture(t, root, "Book/ComicInfo.xml", make([]byte, (1<<20)+1))
	f, err := os.Create(filepath.Join(root, "Book/2.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate((32 << 20) + 1); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	books, n, err := Scan(t.Context(), root, nil)
	if err != nil || n != 2 || len(books) != 1 || len(books[0].Chapters[0].Pages) != 1 {
		t.Fatal(books, n, err)
	}
	if _, err := Read(t.Context(), root, Page{Path: "Book/2.png"}); err == nil {
		t.Fatal("oversized page")
	}
}

func TestArchiveReplacedAfterScan(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pic := fixturePNG(t)
	putFixture(t, root, "Book.cbz", packFixture(t, map[string][]byte{"1.png": pic}))
	books, n, err := Scan(t.Context(), root, nil)
	if err != nil || n != 0 || len(books) != 1 {
		t.Fatal(books, n, err)
	}
	page := *books[0].Cover
	putFixture(t, root, "Book.cbz", packFixture(t, map[string][]byte{"1.png": pic, "../escape": pic}))
	if _, err := Read(t.Context(), root, page); err == nil {
		t.Fatal("replacement archive bypassed validation")
	}
}
