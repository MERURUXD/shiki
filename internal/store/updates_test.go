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
	t.Parallel()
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

func TestUpdatesUnreadURLChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("single-source manga", func(t *testing.T) {
		f := newFixture(t)
		before, err := f.db.Chapter(ctx, f.chapters[0])
		if err != nil {
			t.Fatal(err)
		}

		tick()
		res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
			{URL: "fiction/2", Name: "第2话", Number: 2, SourceOrder: 0},
			{URL: "new/1", Name: "第1话", Number: 1, SourceOrder: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.New) != 0 || res.Transferred != 0 {
			t.Fatalf("unread URL change = %+v, want empty New and Transferred=0", res)
		}
		if u := updateURLs(t, f.db, f.alice); len(u) != 0 {
			t.Fatalf("updates after unread URL change = %v, want empty", u)
		}
		moved, err := f.db.Chapter(ctx, res.IDs[1])
		if err != nil {
			t.Fatal(err)
		}
		if !moved.FetchedAt.Equal(before.FetchedAt) {
			t.Fatalf("moved FetchedAt = %v, want predecessor %v", moved.FetchedAt, before.FetchedAt)
		}
	})

	t.Run("work member source", func(t *testing.T) {
		f := newFixture(t)
		src2, err := f.db.UpsertSource(ctx, model.Source{Key: "fake-mirror", Kind: model.SourcePlugin, Name: "Fake Mirror", Lang: "zh"})
		if err != nil {
			t.Fatal(err)
		}
		ms, err := f.db.AddBrowsedManga(ctx, src2, []model.MangaInfo{{URL: "/comic/fiction-mirror", Title: "Fiction Mirror"}})
		if err != nil {
			t.Fatal(err)
		}
		member := ms[0].ID
		initial, err := f.db.SyncChapters(ctx, member, []model.ChapterInfo{
			{URL: "mirror/1", Name: "第1话", Number: 1, SourceOrder: 1},
			{URL: "mirror/2", Name: "第2话", Number: 2, SourceOrder: 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, member); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, f.manga, []model.MangaID{f.manga, member}); err != nil {
			t.Fatal(err)
		}
		before, err := f.db.Chapter(ctx, initial.IDs[0])
		if err != nil {
			t.Fatal(err)
		}

		tick()
		res, err := f.db.SyncChapters(ctx, member, []model.ChapterInfo{
			{URL: "mirror-v2/1", Name: "第1话", Number: 1, SourceOrder: 1},
			{URL: "mirror/2", Name: "第2话", Number: 2, SourceOrder: 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.New) != 0 || res.Transferred != 0 {
			t.Fatalf("work member unread URL change = %+v, want empty New and Transferred=0", res)
		}
		if u := updateURLs(t, f.db, f.alice); len(u) != 0 {
			t.Fatalf("updates after work member unread URL change = %v, want empty", u)
		}
		moved, err := f.db.Chapter(ctx, res.IDs[0])
		if err != nil {
			t.Fatal(err)
		}
		if !moved.FetchedAt.Equal(before.FetchedAt) {
			t.Fatalf("work member moved FetchedAt = %v, want predecessor %v", moved.FetchedAt, before.FetchedAt)
		}
	})
}
