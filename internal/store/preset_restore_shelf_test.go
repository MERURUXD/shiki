package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func mustPresetCategory(t *testing.T, db *DB, uid model.UserID, key string) model.Category {
	t.Helper()
	for _, c := range mustCategories(t, db, uid) {
		if c.Preset == key {
			return c
		}
	}
	t.Fatalf("preset category %q not found", key)
	return model.Category{}
}

func TestRestorePresetsRevalidatesInvalidShelves(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	m2 := addWorkManga(t, f.db, f.source, "/fictional-preset-restore-2")
	if err := f.db.AddToLibrary(ctx, f.alice, m2); err != nil {
		t.Fatal(err)
	}

	favIs, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Fictional Fav Is",
		Match: "all",
		Rules: []ShelfRule{{Field: "favorite", Op: "is"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	laterIsNot, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Fictional Later IsNot",
		Match: "all",
		Rules: []ShelfRule{{Field: "later", Op: "isNot"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Fictional Unrelated",
		Match: "all",
		Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 0}},
	})
	if err != nil {
		t.Fatal(err)
	}

	favCat := mustPresetCategory(t, f.db, f.alice, "favorite")
	laterCat := mustPresetCategory(t, f.db, f.alice, "later")
	if err := f.db.DeleteCategory(ctx, f.alice, favCat.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, laterCat.ID); err != nil {
		t.Fatal(err)
	}

	blockedFav := shelfResult(t, f.db, f.alice, favIs.ID)
	blockedLater := shelfResult(t, f.db, f.alice, laterIsNot.ID)
	if !blockedFav.InvalidCategory || blockedFav.BackgroundBlock() != "missingCategory" || blockedFav.Revision != favIs.Revision+1 {
		t.Fatalf("blocked fav shelf = %+v, want invalid and rev %d", blockedFav, favIs.Revision+1)
	}
	if !blockedLater.InvalidCategory || blockedLater.BackgroundBlock() != "missingCategory" || blockedLater.Revision != laterIsNot.Revision+1 {
		t.Fatalf("blocked later shelf = %+v, want invalid and rev %d", blockedLater, laterIsNot.Revision+1)
	}

	if _, err := f.db.RestorePresets(ctx, f.alice); err != nil {
		t.Fatal(err)
	}

	// Re-add f.manga to restored favorite category so favIs has a non-empty match.
	restoredFavCat := mustPresetCategory(t, f.db, f.alice, "favorite")
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{restoredFavCat.ID}); err != nil {
		t.Fatal(err)
	}

	gotFav := shelfResult(t, f.db, f.alice, favIs.ID)
	gotLater := shelfResult(t, f.db, f.alice, laterIsNot.ID)
	gotUnrelated := shelfResult(t, f.db, f.alice, unrelated.ID)

	if gotFav.InvalidCategory || gotFav.BackgroundBlock() != "" || gotFav.Revision != blockedFav.Revision+1 {
		t.Fatalf("restored fav shelf = %+v, want valid and rev %d", gotFav, blockedFav.Revision+1)
	}
	if gotLater.InvalidCategory || gotLater.BackgroundBlock() != "" || gotLater.Revision != blockedLater.Revision+1 {
		t.Fatalf("restored later shelf = %+v, want valid and rev %d", gotLater, blockedLater.Revision+1)
	}
	if gotUnrelated.Revision != unrelated.Revision {
		t.Fatalf("unrelated shelf revision changed: got %d, want %d", gotUnrelated.Revision, unrelated.Revision)
	}

	// List results must match live preview results for both positive and negative rules.
	for _, res := range []ShelfResult{gotFav, gotLater} {
		preview, err := f.db.PreviewShelf(ctx, f.alice, res.ID, res.Match, res.Rules)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.Matched, preview.Matched) || !slices.Equal(res.Unknown, preview.Unknown) {
			t.Fatalf("shelf %q list/preview mismatch: list=(matched=%v, unknown=%v) preview=(matched=%v, unknown=%v)",
				res.Name, res.Matched, res.Unknown, preview.Matched, preview.Unknown)
		}
		if len(res.Matched) == 0 || len(res.Unknown) != 0 {
			t.Fatalf("shelf %q unexpected matches: matched=%v unknown=%v", res.Name, res.Matched, res.Unknown)
		}
	}

	// Repeated RestorePresets must be idempotent and not bump revision again.
	if _, err := f.db.RestorePresets(ctx, f.alice); err != nil {
		t.Fatal(err)
	}
	if after := shelfResult(t, f.db, f.alice, favIs.ID); after.Revision != gotFav.Revision {
		t.Fatalf("repeated restore bumped fav revision: got %d, want %d", after.Revision, gotFav.Revision)
	}
	if after := shelfResult(t, f.db, f.alice, laterIsNot.ID); after.Revision != gotLater.Revision {
		t.Fatalf("repeated restore bumped later revision: got %d, want %d", after.Revision, gotLater.Revision)
	}

	// Deleting and restoring discarded must not alter smart shelf revisions.
	discardedCat := mustPresetCategory(t, f.db, f.alice, "discarded")
	if err := f.db.DeleteCategory(ctx, f.alice, discardedCat.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.RestorePresets(ctx, f.alice); err != nil {
		t.Fatal(err)
	}
	if after := shelfResult(t, f.db, f.alice, favIs.ID); after.Revision != gotFav.Revision {
		t.Fatalf("discarded restore bumped fav revision: got %d, want %d", after.Revision, gotFav.Revision)
	}

	// Optimistic locking: saving with pre-restore revision fails with ErrConflict; refreshed revision succeeds.
	stale := blockedFav.Shelf
	stale.Name = "Stale Update"
	if _, err := f.db.SaveShelf(ctx, f.alice, stale); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("save with stale pre-restore revision: %v, want ErrConflict", err)
	}
	fresh := gotFav.Shelf
	fresh.Name = "Fresh Update"
	saved, err := f.db.SaveShelf(ctx, f.alice, fresh)
	if err != nil {
		t.Fatalf("save with refreshed revision: %v", err)
	}
	if saved.Revision != gotFav.Revision+1 {
		t.Fatalf("saved revision = %d, want %d", saved.Revision, gotFav.Revision+1)
	}
}

func TestRestorePresetsPreservesMixedMissingDependency(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	custom, err := f.db.CreateCategory(ctx, f.alice, "Fictional Custom Cat")
	if err != nil {
		t.Fatal(err)
	}
	// Keep a higher-ID category so SQLite does not recycle custom.ID when restoring favorite.
	if _, err := f.db.CreateCategory(ctx, f.alice, "Fictional Surviving Cat"); err != nil {
		t.Fatal(err)
	}
	s, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Fictional Mixed Shelf",
		Match: "all",
		Rules: []ShelfRule{
			{Field: "favorite", Op: "is"},
			{Field: "category", Op: "is", Number: int64(custom.ID)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	favCat := mustPresetCategory(t, f.db, f.alice, "favorite")
	if err := f.db.DeleteCategory(ctx, f.alice, favCat.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, custom.ID); err != nil {
		t.Fatal(err)
	}
	blocked := shelfResult(t, f.db, f.alice, s.ID)
	if !blocked.InvalidCategory || blocked.Revision != s.Revision+1 {
		t.Fatalf("mixed shelf after deletes = %+v, want invalid and rev %d", blocked, s.Revision+1)
	}

	if _, err := f.db.RestorePresets(ctx, f.alice); err != nil {
		t.Fatal(err)
	}
	after := shelfResult(t, f.db, f.alice, s.ID)
	if !after.InvalidCategory || after.BackgroundBlock() != "missingCategory" || after.Revision != blocked.Revision {
		t.Fatalf("mixed shelf after preset restore = %+v, want still invalid and rev %d", after, blocked.Revision)
	}
}

func TestRestorePresetsDoesNotRebindCategoryRuleOnIDReuse(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	custom, err := f.db.CreateCategory(ctx, f.alice, "Fictional Recycled Custom Cat")
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Fictional Category Only Shelf",
		Match: "all",
		Rules: []ShelfRule{
			{Field: "category", Op: "is", Number: int64(custom.ID)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	favCat := mustPresetCategory(t, f.db, f.alice, "favorite")
	if err := f.db.DeleteCategory(ctx, f.alice, favCat.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, custom.ID); err != nil {
		t.Fatal(err)
	}
	blocked := shelfResult(t, f.db, f.alice, s.ID)
	if !blocked.InvalidCategory || blocked.BackgroundBlock() != "missingCategory" || blocked.Revision != s.Revision+1 {
		t.Fatalf("category shelf after deletes = %+v, want invalid and rev %d", blocked, s.Revision+1)
	}

	if _, err := f.db.RestorePresets(ctx, f.alice); err != nil {
		t.Fatal(err)
	}
	if restoredFav := mustPresetCategory(t, f.db, f.alice, "favorite"); restoredFav.ID != custom.ID {
		t.Fatalf("expected restored favorite to reuse custom ID %d, got %d", custom.ID, restoredFav.ID)
	}

	after := shelfResult(t, f.db, f.alice, s.ID)
	if !after.InvalidCategory || after.BackgroundBlock() != "missingCategory" || after.Revision != blocked.Revision {
		t.Fatalf("category shelf after preset restore with ID reuse = %+v, want still invalid and rev %d", after, blocked.Revision)
	}
}

func TestRestorePresetsDoesNotRebindMixedFavoriteAndCategoryOnIDReuse(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	custom, err := f.db.CreateCategory(ctx, f.alice, "Fictional Recycled Mixed Cat")
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Fictional Mixed Recycled Shelf",
		Match: "all",
		Rules: []ShelfRule{
			{Field: "favorite", Op: "is"},
			{Field: "category", Op: "is", Number: int64(custom.ID)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	favCat := mustPresetCategory(t, f.db, f.alice, "favorite")
	if err := f.db.DeleteCategory(ctx, f.alice, favCat.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, custom.ID); err != nil {
		t.Fatal(err)
	}
	blocked := shelfResult(t, f.db, f.alice, s.ID)
	if !blocked.InvalidCategory || blocked.BackgroundBlock() != "missingCategory" || blocked.Revision != s.Revision+1 {
		t.Fatalf("mixed shelf after deletes = %+v, want invalid and rev %d", blocked, s.Revision+1)
	}

	if _, err := f.db.RestorePresets(ctx, f.alice); err != nil {
		t.Fatal(err)
	}
	if restoredFav := mustPresetCategory(t, f.db, f.alice, "favorite"); restoredFav.ID != custom.ID {
		t.Fatalf("expected restored favorite to reuse custom ID %d, got %d", custom.ID, restoredFav.ID)
	}

	after := shelfResult(t, f.db, f.alice, s.ID)
	if !after.InvalidCategory || after.BackgroundBlock() != "missingCategory" || after.Revision != blocked.Revision {
		t.Fatalf("mixed shelf after preset restore with ID reuse = %+v, want still invalid and rev %d", after, blocked.Revision)
	}
}

func TestImportCategoriesPartialAndFullPresetRestore(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	backup, err := f.db.ExportUser(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	var favExport, laterExport ExportCategory
	for _, c := range backup.Categories {
		switch c.Preset {
		case "favorite":
			favExport = c
		case "later":
			laterExport = c
		}
	}

	favOnly, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Fictional Fav Only",
		Match: "all",
		Rules: []ShelfRule{{Field: "favorite", Op: "is"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	both, err := f.db.SaveShelf(ctx, f.alice, Shelf{
		Name:  "Fictional Both Presets",
		Match: "all",
		Rules: []ShelfRule{
			{Field: "favorite", Op: "is"},
			{Field: "later", Op: "isNot"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := f.db.DeleteCategory(ctx, f.alice, favExport.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, laterExport.ID); err != nil {
		t.Fatal(err)
	}

	blockedFavOnly := shelfResult(t, f.db, f.alice, favOnly.ID)
	blockedBoth := shelfResult(t, f.db, f.alice, both.ID)
	if !blockedFavOnly.InvalidCategory || !blockedBoth.InvalidCategory {
		t.Fatalf("expected both shelves invalid: favOnly=%+v both=%+v", blockedFavOnly, blockedBoth)
	}

	// Partial restore: import only favorite.
	if _, err := f.db.ImportCategories(ctx, f.alice, []ImportCategory{{Name: favExport.Name, Meta: favExport.Meta}}, false, 1<<20, nil); err != nil {
		t.Fatal(err)
	}
	afterFavFavOnly := shelfResult(t, f.db, f.alice, favOnly.ID)
	afterFavBoth := shelfResult(t, f.db, f.alice, both.ID)
	if afterFavFavOnly.InvalidCategory || afterFavFavOnly.Revision != blockedFavOnly.Revision+1 {
		t.Fatalf("favOnly after favorite import = %+v, want valid and rev %d", afterFavFavOnly, blockedFavOnly.Revision+1)
	}
	if !afterFavBoth.InvalidCategory || afterFavBoth.Revision != blockedBoth.Revision {
		t.Fatalf("both after partial import = %+v, want still invalid and rev %d", afterFavBoth, blockedBoth.Revision)
	}

	// Complete restore: import later.
	if _, err := f.db.ImportCategories(ctx, f.alice, []ImportCategory{{Name: laterExport.Name, Meta: laterExport.Meta}}, false, 1<<20, nil); err != nil {
		t.Fatal(err)
	}
	afterBoth := shelfResult(t, f.db, f.alice, both.ID)
	if afterBoth.InvalidCategory || afterBoth.BackgroundBlock() != "" || afterBoth.Revision != blockedBoth.Revision+1 {
		t.Fatalf("both after full import = %+v, want valid and rev %d", afterBoth, blockedBoth.Revision+1)
	}
	// favOnly was already valid; importing later must not bump its revision again.
	if favOnlyAgain := shelfResult(t, f.db, f.alice, favOnly.ID); favOnlyAgain.Revision != afterFavFavOnly.Revision {
		t.Fatalf("favOnly revision bumped on later import: got %d, want %d", favOnlyAgain.Revision, afterFavFavOnly.Revision)
	}
}
