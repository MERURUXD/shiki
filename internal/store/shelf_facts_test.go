package store

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func readShelfFacts(t *testing.T, db *DB, uid model.UserID) []shelfFacts {
	t.Helper()
	var facts []shelfFacts
	if err := db.readTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		facts, err = loadShelfFacts(t.Context(), tx, uid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return facts
}

func TestShelfFactsVersions(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	src, err := f.db.UpsertSource(ctx, model.Source{Key: "second", Kind: model.SourcePlugin, Name: "Second", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	b := addWorkManga(t, f.db, src, "/second")
	if err := f.db.UpdateMangaDetails(ctx, b, model.MangaInfo{Title: "Second", Author: "Alice", Genres: []string{"Drama", "History"}}); err != nil {
		t.Fatal(err)
	}
	sync, err := f.db.SyncChapters(ctx, b, []model.ChapterInfo{{URL: "/one", Name: "第1话", Number: 1, SourceOrder: 1}, {URL: "/two", Name: "第2话", Number: 2}})
	if err != nil {
		t.Fatal(err)
	}
	w := createTestWork(t, f.db, f.alice, b, f.manga, b)
	cat, err := f.db.CreateCategory(ctx, f.alice, "Shelf")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: b, WorkID: w.ID, Feature: "favorite", Value: "0"},
		{MangaID: b, WorkID: w.ID, Feature: "later", Value: "10"},
		{MangaID: b, WorkID: w.ID, Feature: "tags", Value: `{"add":["Custom"],"hide":["Drama"]}`},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.EnqueueDownloads(ctx, sync.IDs); err != nil {
		t.Fatal(err)
	}
	id := sync.IDs[0]
	if ok, err := f.db.StartDownload(ctx, id); !ok || err != nil {
		t.Fatalf("start: %v %v", ok, err)
	}
	if ok, err := f.db.FinishDownload(ctx, id, "one.cbz", 3, 10); !ok || err != nil {
		t.Fatalf("finish: %v %v", ok, err)
	}
	card := func(uid model.UserID) shelfFacts {
		t.Helper()
		got := readShelfFacts(t, f.db, uid)
		if len(got) != 1 {
			t.Fatalf("cards: %+v", got)
		}
		return got[0]
	}
	a := card(f.alice)
	if a.Work != w.ID || a.Primary != b ||
		!slices.Equal(a.Members, []model.MangaID{f.manga, b}) ||
		!slices.Equal(a.Sources, []model.SourceID{f.source, src}) ||
		!slices.Equal(a.Categories, append([]model.CategoryID{cat.ID}, markPresetIDs(t, f.db, f.alice)...)) || !a.Favorite || !a.Later ||
		!slices.Contains(a.Authors, "Alice") ||
		!slices.Contains(a.Genres, "Drama") ||
		!slices.Contains(a.Tags, "Custom") ||
		!slices.Contains(a.Tags, "History") ||
		slices.Contains(a.Tags, "Drama") {
		t.Fatalf("work: %+v", a)
	}
	if !a.Complete || a.Total != 2 || a.Unread != 2 ||
		a.DownloadedUnread != 1 ||
		a.Downloaded != 1 || a.Started || a.Updated.IsZero() {
		t.Fatalf("downloaded: %+v", a)
	}
	at := time.Unix(1700000000, 0)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters, StatePatch{Read: ptr(true), ReadAt: at}); err != nil {
		t.Fatal(err)
	}
	a = card(f.alice)
	if !a.Complete || a.Unread != 0 ||
		a.DownloadedUnread != 0 ||
		a.Downloaded != 1 || !a.Started || !a.LastRead.Equal(at) {
		t.Fatalf("read other version: %+v", a)
	}
	bob := card(f.bob)
	if bob.Work != 0 || bob.Primary != f.manga || bob.Unread != 2 || bob.Downloaded != 0 ||
		bob.Started || bob.Favorite || bob.Later || len(bob.Categories) != 0 || len(bob.Tags) != 0 {
		t.Fatalf("other account: %+v", bob)
	}
}

func TestShelfFactsUnknown(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	b := addWorkManga(t, f.db, f.source, "/missing")
	createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
	check := func() {
		t.Helper()
		cards := readShelfFacts(t, f.db, f.alice)
		if len(cards) != 1 || cards[0].Complete {
			t.Fatalf("expected unknown: %+v", cards)
		}
	}
	check()
	if _, err := f.db.SyncChapters(ctx, b, []model.ChapterInfo{{URL: "/10", Name: "第10话", Number: 10}}); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := f.db.SyncChapters(ctx, b, []model.ChapterInfo{{URL: "/1", Name: "第1话", Number: 1}, {URL: "/1b", Name: "第1话", Number: 1}}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestShelfFactsLegacyAndEmpty(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	empty := addWorkManga(t, f.db, f.source, "/empty")
	addWorkManga(t, f.db, f.source, "/outside")
	if err := f.db.AddToLibrary(ctx, f.alice, empty); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", empty)}: "10",
	}); err != nil {
		t.Fatal(err)
	}
	cards := readShelfFacts(t, f.db, f.alice)
	if len(cards) != 2 {
		t.Fatalf("unexpected library: %+v", cards)
	}
	for _, c := range cards {
		if c.Primary == empty {
			if c.Complete || !c.Later || !c.Updated.IsZero() {
				t.Fatalf("empty: %+v", c)
			}
		} else if c.Primary != f.manga || !c.Complete || c.Later || c.Total != 2 {
			t.Fatalf("loaded: %+v", c)
		}
	}
}

// markPresetIDs lists the user's favorite and later presets, in that order.
func markPresetIDs(t *testing.T, db *DB, uid model.UserID) []model.CategoryID {
	t.Helper()
	var ids []model.CategoryID
	for _, feature := range presetMarkFeatures {
		id, ok, err := markPreset(t.Context(), db.r, uid, feature)
		if err != nil || !ok {
			t.Fatalf("%s preset = %v, %v", feature, ok, err)
		}
		ids = append(ids, id)
	}
	return ids
}
