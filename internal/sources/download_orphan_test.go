package sources

import (
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestMergedDownloadCapAndStartupSweep(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	src, err := db.UpsertSource(ctx, model.Source{Key: "sweep", Kind: model.SourcePlugin, Name: "Sweep"})
	if err != nil {
		t.Fatal(err)
	}
	items, err := db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/book", Title: "Book"}})
	if err != nil {
		t.Fatal(err)
	}
	old := model.ChapterInfo{URL: "/old", Name: "Chapter 1", Number: 1}
	next := old
	next.URL = "/new"
	res, err := db.SyncChapters(ctx, items[0].ID, []model.ChapterInfo{old, next})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueDownloads(ctx, res.IDs); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"old.cbz", "keep.cbz"} {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte("xxxx"), 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := db.StartDownload(ctx, res.IDs[i]); !ok || err != nil {
			t.Fatalf("start %s: %v, %v", name, ok, err)
		}
		if ok, err := db.FinishDownload(ctx, res.IDs[i], name, 1, 4); !ok || err != nil {
			t.Fatalf("finish %s: %v, %v", name, ok, err)
		}
	}
	if res, err := db.SyncChapters(ctx, items[0].ID, []model.ChapterInfo{next}); err != nil || res.Transferred != 1 {
		t.Fatalf("merge = %+v, %v", res, err)
	}

	m := &Manager{cfg: Config{DB: db}, ctx: ctx, log: slog.New(slog.DiscardHandler),
		dl: downloads{dir: dir, unremoved: map[string]int64{}}}
	m.dl.maxBytes.Store(8)
	check := func(want int64, wantFull bool) {
		t.Helper()
		if n, err := db.DownloadedBytes(ctx); err != nil || n != want {
			t.Fatalf("used = %d, %v; want %d", n, err, want)
		}
		if full, err := m.overCap(0); err != nil || full != wantFull {
			t.Fatalf("cap reached = %v, %v; want %v", full, err, wantFull)
		}
		if len(m.dl.unremoved) != 0 {
			t.Fatalf("ledger files also appear in unremoved: %v", m.dl.unremoved)
		}
	}

	check(8, true)
	keep := map[string]bool{"keep.cbz": true}
	sweep := func(remove func(string) error) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.sweepDownloadLeftovers(ctx, entries, keep, remove); err != nil {
			t.Fatal(err)
		}
	}
	sweep(func(name string) error {
		if filepath.Base(name) != "old.cbz" {
			t.Fatalf("attempt to remove retained file: %s", name)
		}
		return fs.ErrPermission
	})
	check(8, true)
	sweep(os.Remove)
	check(4, false)
	sweep(os.Remove)
	check(4, false)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "keep.cbz" {
		t.Fatalf("files after sweep = %v, %v", entries, err)
	}
}
