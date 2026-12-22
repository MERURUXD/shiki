package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func shelfResult(t *testing.T, db *DB, uid model.UserID, id int64) ShelfResult {
	t.Helper()
	all, err := db.Shelves(t.Context(), uid)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range all {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("shelf %d missing from %+v", id, all)
	return ShelfResult{}
}

// Overrides put a card on a shelf or keep it off whatever the rules say,
// for the whole work, and clearing them returns the card to the rules.
func TestShelfOverridesBeatRules(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	a := f.manga
	b := addWorkManga(t, f.db, source, "/override/b")
	c := addWorkManga(t, f.db, source, "/override/c")
	for _, id := range []model.MangaID{a, c} {
		if err := f.db.AddToLibrary(ctx, f.alice, id); err != nil {
			t.Fatal(err)
		}
	}
	createTestWork(t, f.db, f.alice, a, a, b)
	cat, err := f.db.CreateCategory(ctx, f.alice, "Rule")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, c, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	shelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Rule", Match: "all", Rules: []ShelfRule{{Field: "category", Op: "is", Number: int64(cat.ID)}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := shelfResult(t, f.db, f.alice, shelf.ID); !slices.Equal(got.Matched, []model.MangaID{c}) {
		t.Fatalf("by rules = %+v", got)
	}
	// b stands for its whole work, whose card is a.
	if err := f.db.SetShelfOverrides(ctx, f.alice, shelf.ID, []model.MangaID{b}, ShelfInclude); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetShelfOverrides(ctx, f.alice, shelf.ID, []model.MangaID{c}, ShelfExclude); err != nil {
		t.Fatal(err)
	}
	got := shelfResult(t, f.db, f.alice, shelf.ID)
	if !slices.Equal(got.Matched, []model.MangaID{a}) || !slices.Equal(got.Included, []model.MangaID{a}) || !slices.Equal(got.Excluded, []model.MangaID{c}) {
		t.Fatalf("with overrides = %+v", got)
	}
	// An exclude held by one member of a work wins over another's include.
	if _, err := f.db.w.ExecContext(ctx, `UPDATE smart_shelf_override SET mode = 'exclude' WHERE user_id = ? AND manga_id = ?`,
		f.alice, b); err != nil {
		t.Fatal(err)
	}
	if got := shelfResult(t, f.db, f.alice, shelf.ID); len(got.Matched) != 0 || len(got.Included) != 0 {
		t.Fatalf("mixed work overrides = %+v", got)
	}
	if err := f.db.SetShelfOverrides(ctx, f.alice, shelf.ID, []model.MangaID{a, c}, ""); err != nil {
		t.Fatal(err)
	}
	if got := shelfResult(t, f.db, f.alice, shelf.ID); !slices.Equal(got.Matched, []model.MangaID{c}) || len(got.Included)+len(got.Excluded) != 0 {
		t.Fatalf("after clearing = %+v", got)
	}
	// A shelf whose category is gone still honours an include.
	if err := f.db.SetShelfOverrides(ctx, f.alice, shelf.ID, []model.MangaID{a}, ShelfInclude); err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, cat.ID); err != nil {
		t.Fatal(err)
	}
	if got := shelfResult(t, f.db, f.alice, shelf.ID); !slices.Equal(got.Matched, []model.MangaID{a}) || !slices.Equal(got.Unknown, []model.MangaID{c}) {
		t.Fatalf("invalid shelf = %+v", got)
	}
	plan, err := f.db.DownloadWork(ctx, f.alice, a, shelf.ID)
	if err != nil || plan.ShelfMatch {
		t.Fatalf("a blocked shelf matched for downloads: %+v, %v", plan.ShelfMatch, err)
	}
}

func TestShelfOverridesValidationAndCleanup(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	if err := f.db.AddToLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	shelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Unread", Match: "all", Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 1000}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		uid   model.UserID
		shelf int64
		manga []model.MangaID
		mode  string
		want  error
	}{
		{f.alice, shelf.ID, []model.MangaID{f.manga}, "pin", model.ErrInvalid},
		{f.alice, shelf.ID, nil, ShelfInclude, model.ErrInvalid},
		{f.bob, shelf.ID, []model.MangaID{f.manga}, ShelfInclude, model.ErrNotFound},
		{f.alice, shelf.ID + 1, []model.MangaID{f.manga}, ShelfInclude, model.ErrNotFound},
	} {
		if err := f.db.SetShelfOverrides(ctx, tc.uid, tc.shelf, tc.manga, tc.mode); !errors.Is(err, tc.want) {
			t.Fatalf("%+v = %v", tc, err)
		}
	}
	if err := f.db.SetShelfOverrides(ctx, f.alice, shelf.ID, []model.MangaID{f.manga, 99999}, ShelfInclude); err != nil {
		t.Fatal(err)
	}
	plan, err := f.db.DownloadWork(ctx, f.alice, f.manga, shelf.ID)
	if err != nil || !plan.ShelfMatch {
		t.Fatalf("an included manga did not match for downloads: %+v, %v", plan.ShelfMatch, err)
	}
	if err := f.db.DeleteShelf(ctx, f.alice, shelf.ID, shelf.Revision); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.db.r.QueryRow(`SELECT count(*) FROM smart_shelf_override`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("overrides left after deleting the shelf = %d, %v", n, err)
	}
}

// A plugin takeover folding a manga carries its overrides, an exclude on
// either side winning.
func TestPluginTakeoverMovesShelfOverrides(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	install := func(version string, aliases []int64) {
		t.Helper()
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: version},
			[]PluginSource{{Key: "plugin", Name: "Plugin", MihonIDs: aliases}}); err != nil {
			t.Fatal(err)
		}
	}
	install("1.0.0", nil)
	sources, err := f.db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var native model.SourceID
	for _, s := range sources {
		if s.Key == "plugin" {
			native = s.ID
		}
	}
	to := addWorkManga(t, f.db, native, "/override-takeover")
	_, from, _ := importForeign(t, f, 42, "/override-takeover")
	keep, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Keep", Match: "all", Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 1000}}})
	if err != nil {
		t.Fatal(err)
	}
	drop, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Drop", Match: "all", Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 1000}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []struct {
		shelf int64
		manga model.MangaID
		mode  string
	}{{keep.ID, from, ShelfInclude}, {drop.ID, from, ShelfExclude}, {drop.ID, to, ShelfInclude}} {
		if err := f.db.SetShelfOverrides(ctx, f.alice, o.shelf, []model.MangaID{o.manga}, o.mode); err != nil {
			t.Fatal(err)
		}
	}
	install("1.1.0", []int64{42})
	rows, err := f.db.r.Query(`SELECT shelf_id, manga_id, mode FROM smart_shelf_override WHERE user_id = ? ORDER BY shelf_id`, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var shelf int64
		var manga model.MangaID
		var mode string
		if err := rows.Scan(&shelf, &manga, &mode); err != nil {
			t.Fatal(err)
		}
		if manga != to {
			t.Fatalf("override left on manga %d", manga)
		}
		got = append(got, mode)
	}
	if !slices.Equal(got, []string{ShelfInclude, ShelfExclude}) {
		t.Fatalf("overrides after takeover = %v", got)
	}
}

func TestShelvesAndDownloadWorkIncludeExternalMemberCategories(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// m1 (f.manga) is in library; m2 is an outside-library member of the same work;
	// m3 is a standalone outside-library manga.
	m1 := f.manga
	m2 := addWorkManga(t, f.db, f.source, "/ext-shelf/m2")
	m3 := addWorkManga(t, f.db, f.source, "/ext-shelf/m3")

	cats, err := f.db.Categories(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	var favCat model.CategoryID
	for _, c := range cats {
		if c.Preset == "favorite" {
			favCat = c.ID
			break
		}
	}
	if favCat == 0 {
		t.Fatalf("favorite preset category missing from %+v", cats)
	}

	makeExternalCat := func(name string) model.Category {
		t.Helper()
		cat, err := f.db.CreateCategory(ctx, f.alice, name)
		if err != nil {
			t.Fatal(err)
		}
		allow := true
		cat, err = f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{AllowOutsideLibrary: &allow, Revision: &cat.Revision})
		if err != nil {
			t.Fatal(err)
		}
		return cat
	}
	extCat := makeExternalCat("ExternalShelf")
	sharedCat := makeExternalCat("SharedShelf")

	// Assign m2 to favorite preset, extCat, and sharedCat, and m3 to extCat, then remove both from library
	// so their memberships live in category_external_manga; assign m1 to sharedCat in library.
	for _, tc := range []struct {
		mid  model.MangaID
		cats []model.CategoryID
	}{
		{m2, []model.CategoryID{favCat, extCat.ID, sharedCat.ID}},
		{m3, []model.CategoryID{extCat.ID}},
	} {
		if err := f.db.AddToLibrary(ctx, f.alice, tc.mid); err != nil {
			t.Fatal(err)
		}
		if err := f.db.SetMangaCategories(ctx, f.alice, tc.mid, tc.cats); err != nil {
			t.Fatal(err)
		}
		if err := f.db.RemoveFromLibrary(ctx, f.alice, tc.mid); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, m1, []model.CategoryID{sharedCat.ID}); err != nil {
		t.Fatal(err)
	}

	createTestWork(t, f.db, f.alice, m1, m1, m2)

	favRuleShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name: "FavRule", Match: "all",
		Rules: []ShelfRule{{Field: "favorite", Op: "is"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	favCatShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name: "FavCatRule", Match: "all",
		Rules: []ShelfRule{{Field: "category", Op: "is", Number: int64(favCat)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	extCatShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name: "ExtCatRule", Match: "all",
		Rules: []ShelfRule{{Field: "category", Op: "is", Number: int64(extCat.ID)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	wantMatched := []model.MangaID{m1}
	if got := shelfResult(t, f.db, f.alice, favRuleShelf.ID); !slices.Equal(got.Matched, wantMatched) {
		t.Fatalf("favorite-is shelf Matched = %v, want %v", got.Matched, wantMatched)
	}
	if got := shelfResult(t, f.db, f.alice, favCatShelf.ID); !slices.Equal(got.Matched, wantMatched) {
		t.Fatalf("category-is(favorite) shelf Matched = %v, want %v", got.Matched, wantMatched)
	}
	if got := shelfResult(t, f.db, f.alice, extCatShelf.ID); !slices.Equal(got.Matched, wantMatched) {
		t.Fatalf("category-is(extCat) shelf Matched = %v, want %v (m3 must not be included)", got.Matched, wantMatched)
	}

	plan, err := f.db.DownloadWork(ctx, f.alice, m1, extCatShelf.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantCats := []model.CategoryID{favCat, extCat.ID, sharedCat.ID}
	slices.Sort(wantCats)
	if !plan.InLibrary || !plan.Favorite || !plan.ShelfMatch {
		t.Fatalf("DownloadWork flags = {InLibrary:%v Favorite:%v ShelfMatch:%v}, want all true", plan.InLibrary, plan.Favorite, plan.ShelfMatch)
	}
	if !slices.Equal(plan.Categories, wantCats) {
		t.Fatalf("DownloadWork Categories = %v, want %v (deduplicated and sorted by category_id)", plan.Categories, wantCats)
	}

	// Ensure m2 was never implicitly added to library_entry.
	var inLib int
	if err := f.db.r.QueryRowContext(ctx, `SELECT count(*) FROM library_entry WHERE user_id = ? AND manga_id = ?`, f.alice, m2).Scan(&inLib); err != nil || inLib != 0 {
		t.Fatalf("m2 library_entry count = %d, err = %v; want 0", inLib, err)
	}
}
