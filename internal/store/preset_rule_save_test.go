package store

import (
	"errors"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

// A shelf whose rules use a deleted preset must stay invalid: saving it, or
// creating a new one, would otherwise clear the block on background downloads.
func TestSaveShelfRejectsDismissedPresetRule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	var fav model.Category
	for _, c := range mustCategories(t, f.db, f.alice) {
		if c.Preset == "favorite" {
			fav = c
		}
	}
	rules := []ShelfRule{{Field: "favorite", Op: "isNot"}}
	s, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Not starred", Match: "all", Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, fav.ID); err != nil {
		t.Fatal(err)
	}
	shelves, err := f.db.Shelves(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	var stored Shelf
	for _, r := range shelves {
		if r.Shelf.ID == s.ID {
			stored = r.Shelf
		}
	}
	if !stored.InvalidCategory {
		t.Fatalf("shelf after preset deletion = %+v, want invalid", stored)
	}
	icon := "star"
	stored.Icon = &icon
	if _, err := f.db.SaveShelf(ctx, f.alice, stored); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("save with dismissed preset rule: %v, want not found", err)
	}
	if _, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "New", Match: "all", Rules: rules}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("create with dismissed preset rule: %v, want not found", err)
	}
	if _, err := f.db.RestorePresets(ctx, f.alice); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SaveShelf(ctx, f.alice, stored); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("save with stale revision after restore: %v, want conflict", err)
	}
	restored := shelfResult(t, f.db, f.alice, s.ID).Shelf
	if restored.InvalidCategory || restored.Revision != stored.Revision+1 {
		t.Fatalf("shelf after restore = %+v, want valid and revision %d", restored, stored.Revision+1)
	}
	restored.Icon = &icon
	if _, err := f.db.SaveShelf(ctx, f.alice, restored); err != nil {
		t.Fatalf("save after restore: %v", err)
	}
}
