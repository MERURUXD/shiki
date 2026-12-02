package store

import (
	"context"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// tick lets the millisecond clock move on, so that "after" is strict.
func tick() { time.Sleep(20 * time.Millisecond) }

func updateURLs(t *testing.T, db *DB, uid model.UserID) []string {
	t.Helper()
	es, _, err := db.Updates(context.Background(), uid, UpdateCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Chapter.URL)
	}
	return out
}

func TestUpdates(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if u := updateURLs(t, f.db, f.alice); len(u) != 0 {
		t.Fatalf("chapters fetched before the manga was added: %v", u)
	}
	f.db.RemoveFromLibrary(ctx, f.bob, f.manga)
	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{f.chapters[0]}, StatePatch{Read: ptr(true)})
	before, _ := f.db.Chapter(ctx, f.chapters[1])

	tick()
	// fiction/1 moves to new/1 and fiction/3 is new.
	if _, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/2", Name: "第2话", Number: 2}, {URL: "new/1", Name: "第1话", Number: 1}, {URL: "fiction/3", Name: "第3话", Number: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if u := updateURLs(t, f.db, f.alice); len(u) != 1 || u[0] != "fiction/3" {
		t.Fatalf("updates = %v", u)
	}
	if u := updateURLs(t, f.db, f.bob); len(u) != 0 {
		t.Fatalf("updates outside the library: %v", u)
	}
	if after, _ := f.db.Chapter(ctx, f.chapters[1]); !after.FetchedAt.Equal(before.FetchedAt) {
		t.Fatal("a sync moved the first-seen time of a known chapter")
	}

	// Added to the library before its chapters were ever fetched: the
	// first batch is not news.
	src, _ := f.db.Manga(ctx, f.manga)
	ms, _ := f.db.AddBrowsedManga(ctx, src.SourceID, []model.MangaInfo{{URL: "/comic/other", Title: "Other"}})
	f.db.AddToLibrary(ctx, f.alice, ms[0].ID)
	tick()
	res, _ := f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "other/1", Name: "1", Number: 1}})
	f.db.PatchChapterStates(ctx, f.alice, res.IDs, StatePatch{Read: ptr(true)})
	tick()
	f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "other/1", Name: "1", Number: 1}, {URL: "other/2", Name: "2", Number: 2}})
	if u := updateURLs(t, f.db, f.alice); len(u) != 2 || u[0] != "other/2" || u[1] != "fiction/3" {
		t.Fatalf("updates = %v", u)
	}

	page, next, err := f.db.Updates(ctx, f.alice, UpdateCursor{}, 1)
	if err != nil || len(page) != 1 || next.Chapter != page[0].Chapter.ID || page[0].Manga.Title != "Other" || page[0].State.Read {
		t.Fatalf("page 1 = %+v, %+v, %v", page, next, err)
	}
	page, next, err = f.db.Updates(ctx, f.alice, next, 1)
	if err != nil || len(page) != 1 || page[0].Chapter.URL != "fiction/3" || !next.FetchedAt.IsZero() {
		t.Fatalf("page 2 = %+v, %+v, %v", page, next, err)
	}

	if _, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/2", Name: "第2话", Number: 2}, {URL: "new/1", Name: "第1话", Number: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if u := updateURLs(t, f.db, f.alice); len(u) != 1 || u[0] != "other/2" {
		t.Fatalf("updates after a chapter was withdrawn = %v, want [other/2]", u)
	}
}
