package store

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestWorkKeepsLibraryOnDetach(t *testing.T) {
	f := newFixture(t)
	db, ctx, u := f.db, t.Context(), f.alice
	a, b := f.manga, addWorkManga(t, db, f.source, "/b")
	c, err := db.CreateCategory(ctx, u, "Later")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetMangaCategories(ctx, u, a, []model.CategoryID{c.ID}); err != nil {
		t.Fatal(err)
	}
	w := createTestWork(t, db, u, a, a, b)
	before, err := db.LibraryWorks(ctx, u)
	if err != nil || len(before) != 1 {
		t.Fatal(before, err)
	}
	w, _, err = db.SaveWork(ctx, u, w.ID, w.Revision, b, []model.MangaID{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := db.Library(ctx, u); err != nil || len(entries) != 1 || entries[0].MangaID != a {
		t.Fatal(entries, err)
	}
	_, _, err = db.SaveWork(ctx, u, w.ID, w.Revision, b, []model.MangaID{b})
	if err != nil {
		t.Fatal(err)
	}
	cards, err := db.LibraryWorks(ctx, u)
	if err != nil || len(cards) != 2 {
		t.Fatalf("detaching sole favorite lost work or detached card: %+v %v", cards, err)
	}
	for _, card := range cards {
		if !card.AddedAt.Equal(before[0].AddedAt) || !slices.Equal(card.Categories, []model.CategoryID{c.ID}) {
			t.Fatalf("lost time or categories: %+v", card)
		}
	}
}

func TestConcurrentWorkLibraryEdits(t *testing.T) {
	f := newFixture(t)
	ctx, u := t.Context(), f.alice
	b := addWorkManga(t, f.db, f.source, "/b")
	w := createTestWork(t, f.db, u, b, b, f.manga)
	type result struct {
		id  model.CategoryID
		err error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for i, db := range []*DB{f.db, openAt(t, f.db.path)} {
		cat, err := db.CreateCategory(ctx, u, []string{"One", "Two"}[i])
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			_, err := db.EditWorkLibrary(ctx, u, WorkLibraryEdit{Action: "set", Targets: []WorkLibraryTarget{{w.MangaIDs[i], w.ID, w.Revision}}, Categories: []model.CategoryID{cat.ID}})
			results <- result{cat.ID, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || !errors.Is(second.err, model.ErrConflict) {
		t.Fatal(first, second)
	}
	cards, err := f.db.LibraryWorks(ctx, u)
	if err != nil || len(cards) != 1 || cards[0].Revision != 2 || !slices.Equal(cards[0].Categories, []model.CategoryID{first.id}) {
		t.Fatal(cards, err)
	}
}

func TestWorkLibraryMergeUndoAndSourceEdits(t *testing.T) {
	f := newFixture(t)
	db, ctx, u := f.db, t.Context(), f.alice
	a, b, c, d := f.manga, addWorkManga(t, db, f.source, "/b"), addWorkManga(t, db, f.source, "/c"), addWorkManga(t, db, f.source, "/d")
	if err := db.AddToLibrary(ctx, u, c); err != nil {
		t.Fatal(err)
	}
	x, err := db.CreateCategory(ctx, u, "X")
	if err != nil {
		t.Fatal(err)
	}
	y, err := db.CreateCategory(ctx, u, "Y")
	if err != nil {
		t.Fatal(err)
	}
	for mid, cat := range map[model.MangaID]model.CategoryID{a: x.ID, c: y.ID} {
		if err := db.SetMangaCategories(ctx, u, mid, []model.CategoryID{cat}); err != nil {
			t.Fatal(err)
		}
	}
	left, right := createTestWork(t, db, u, b, a, b), createTestWork(t, db, u, c, c, d)
	before, err := db.Library(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := db.MergeWorks(ctx, u, left.ID, 1, right.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	cards, err := db.LibraryWorks(ctx, u)
	if err != nil || len(cards) != 1 || !slices.Equal(cards[0].Categories, []model.CategoryID{x.ID, y.ID}) {
		t.Fatal(cards, err)
	}
	if err := db.UndoWorkLink(ctx, u, merged.ID, merged.Revision); err != nil {
		t.Fatal(err)
	}
	after, err := db.Library(ctx, u)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal(before, after, err)
	}
	merged, err = db.MergeWorks(ctx, u, left.ID, merged.Revision+1, right.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	targets := []WorkLibraryTarget{{b, merged.ID, merged.Revision}, {c, merged.ID, merged.Revision}}
	edit := WorkLibraryEdit{Targets: targets, Action: "change", Categories: []model.CategoryID{y.ID}, Remove: []model.CategoryID{x.ID}}
	changed, err := db.EditWorkLibrary(ctx, u, edit)
	if err != nil || !slices.Equal(changed, merged.MangaIDs) {
		t.Fatal(changed, err)
	}
	if err := db.UndoWorkLink(ctx, u, merged.ID, merged.Revision+1); !errors.Is(err, model.ErrConflict) {
		t.Fatal(err)
	}
	if err := db.RemoveFromLibrary(ctx, u, a); err != nil {
		t.Fatal(err)
	}
	entries, err := db.Library(ctx, u)
	if err != nil || len(entries) != 1 || entries[0].MangaID != c || !slices.Equal(entries[0].Categories, []model.CategoryID{y.ID}) {
		t.Fatal(entries, err)
	}
	targets[0].Revision++
	if _, err := db.EditWorkLibrary(ctx, u, WorkLibraryEdit{Targets: targets[:1], Action: "remove"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.SaveWork(ctx, u, merged.ID, merged.Revision+2, d, []model.MangaID{b, d}); err != nil {
		t.Fatal(err)
	}
	if cards, err := db.LibraryWorks(ctx, u); err != nil || len(cards) != 0 {
		t.Fatal(cards, err)
	}
	if entries, err := db.Library(ctx, f.bob); err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
}
