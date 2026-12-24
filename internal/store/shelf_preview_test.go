package store

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestPreviewShelf(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a := f.manga
	b := addWorkManga(t, f.db, f.source, "/preview/b")
	c := addWorkManga(t, f.db, f.source, "/preview/c")
	d := addWorkManga(t, f.db, f.source, "/preview/d")
	for _, id := range []model.MangaID{b, c, d} {
		if err := f.db.AddToLibrary(ctx, f.alice, id); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := f.db.CreateCategory(ctx, f.alice, "Draft")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []model.MangaID{b, c} {
		if err := f.db.SetMangaCategories(ctx, f.alice, id, []model.CategoryID{cat.ID}); err != nil {
			t.Fatal(err)
		}
	}
	s, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Original", Match: "all", Rules: []ShelfRule{{Field: "started", Op: "is"}}})
	if err != nil {
		t.Fatal(err)
	}
	for mode, id := range map[string]model.MangaID{ShelfInclude: a, ShelfExclude: b} {
		if err := f.db.SetShelfOverrides(ctx, f.alice, s.ID, []model.MangaID{id}, mode); err != nil {
			t.Fatal(err)
		}
	}
	rules := []ShelfRule{{Field: "category", Op: "is", Number: int64(cat.ID)}, {Field: "estimatedMinutes", Op: "lte", Number: 10}}
	rules = append(rules, rules[0])
	for _, tc := range []struct {
		match            string
		matched, unknown []model.MangaID
		withoutCategory  int
	}{
		{"all", []model.MangaID{a}, []model.MangaID{c}, 1},
		{"any", []model.MangaID{a, c}, []model.MangaID{d}, 2},
	} {
		got, err := f.db.PreviewShelf(ctx, f.alice, s.ID, tc.match, rules)
		if err != nil {
			t.Fatal(err)
		}
		category := ShelfRulePreview{Matched: 2, Without: ptr(tc.withoutCategory)}
		want := []ShelfRulePreview{category, {Unknown: 4, Without: ptr(2)}, category}
		if !slices.Equal(got.Matched, tc.matched) || !slices.Equal(got.Unknown, tc.unknown) ||
			!slices.Equal(got.Included, []model.MangaID{a}) || !slices.Equal(got.Excluded, []model.MangaID{b}) || !reflect.DeepEqual(got.Rules, want) {
			t.Fatalf("%s: %+v", tc.match, got)
		}
		for i := range rules {
			rest, err := f.db.PreviewShelf(ctx, f.alice, s.ID, tc.match, slices.Delete(slices.Clone(rules), i, i+1))
			if err != nil || len(rest.Matched) != *got.Rules[i].Without {
				t.Fatalf("%s without rule %d: %+v, %v, want %d", tc.match, i, rest.Matched, err, *got.Rules[i].Without)
			}
		}
		checkStoredShelves(t, f.db, f.alice, s)
		s.Match, s.Rules = tc.match, rules
		s, err = f.db.SaveShelf(ctx, f.alice, s)
		if err != nil {
			t.Fatal(err)
		}
		listed := shelfResult(t, f.db, f.alice, s.ID)
		if !slices.Equal(got.Matched, listed.Matched) || !slices.Equal(got.Unknown, listed.Unknown) ||
			!slices.Equal(got.Included, listed.Included) || !slices.Equal(got.Excluded, listed.Excluded) {
			t.Fatalf("%s: preview %+v, saved %+v", tc.match, got, listed)
		}
	}
	if err := f.db.DeleteCategory(ctx, f.alice, cat.ID); err != nil {
		t.Fatal(err)
	}
	source := ShelfRule{Field: "source", Op: "is", Number: int64(f.source)}
	rules = []ShelfRule{rules[0], source, source}
	got, err := f.db.PreviewShelf(ctx, f.alice, s.ID, "any", rules)
	want := []ShelfRulePreview{{Unknown: 4, Missing: true, Without: ptr(3)}, {Matched: 4, Without: ptr(1)}, {Matched: 4, Without: ptr(1)}}
	if err != nil || !reflect.DeepEqual(got.Rules, want) || !slices.Equal(got.Matched, []model.MangaID{a}) ||
		!slices.Equal(got.Unknown, []model.MangaID{c, d}) || !slices.Equal(got.Excluded, []model.MangaID{b}) {
		t.Fatalf("deleted category: %+v, %v", got, err)
	}
}

func TestPreviewShelfIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	rules := []ShelfRule{{Field: "later", Op: "isNot"}}
	s, err := f.db.SaveShelf(ctx, f.bob, Shelf{Name: "Bob", Match: "all", Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.PreviewShelf(ctx, f.alice, s.ID, "all", rules); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("foreign shelf: %v", err)
	}
	cat, err := f.db.CreateCategory(ctx, f.bob, "Bob")
	if err != nil {
		t.Fatal(err)
	}
	rules = append(rules, ShelfRule{Field: "category", Op: "isNot", Number: int64(cat.ID)})
	check := func(want []ShelfRulePreview) {
		t.Helper()
		got, err := f.db.PreviewShelf(ctx, f.alice, 0, "any", rules)
		if err != nil || len(got.Matched) != 0 || !slices.Equal(got.Unknown, []model.MangaID{f.manga}) || !reflect.DeepEqual(got.Rules, want) {
			t.Fatalf("missing: %+v, %v, want %+v", got, err, want)
		}
		if _, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Alice", Match: "any", Rules: rules}); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("save: %v", err)
		}
		checkStoredShelves(t, f.db, f.alice)
	}
	check([]ShelfRulePreview{{Matched: 1, Without: ptr(0)}, {Unknown: 1, Missing: true, Without: ptr(1)}})
	cats, err := f.db.Categories(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cats {
		if c.Preset == "later" {
			if err := f.db.DeleteCategory(ctx, f.alice, c.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	missing := ShelfRulePreview{Unknown: 1, Missing: true, Without: ptr(0)}
	check([]ShelfRulePreview{missing, missing})
}
