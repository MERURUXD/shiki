package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func checkStoredShelves(t *testing.T, db *DB, uid model.UserID, want ...Shelf) {
	t.Helper()
	ctx := context.Background()
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		got, err := listShelves(ctx, tx, uid)
		var custom []Shelf
		for _, s := range got {
			if s.System == "" {
				custom = append(custom, s)
			}
		}
		if err == nil && !reflect.DeepEqual(custom, want) {
			t.Errorf("shelves = %+v, want %+v", got, want)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestShelfStorageCRUD(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	save := func(s Shelf) Shelf {
		t.Helper()
		got, err := f.db.SaveShelf(ctx, f.alice, s)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	input := Shelf{Name: "Unread", Position: 2, Match: "all", Rules: []ShelfRule{{Field: "unread", Op: "gte", Number: 5}}}
	for _, bad := range []Shelf{{}, {ID: 1, Name: input.Name, Match: input.Match, Rules: input.Rules}, {Revision: 1, Name: input.Name, Match: input.Match, Rules: input.Rules}} {
		if _, err := f.db.SaveShelf(ctx, f.alice, bad); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("invalid save = %v", err)
		}
	}
	a := save(input)
	if a.ID <= 0 || a.Revision != 1 {
		t.Fatalf("created %+v", a)
	}
	var raw string
	if err := f.db.r.QueryRowContext(ctx, "SELECT rules FROM smart_shelf WHERE user_id = ? AND id = ?", f.alice, a.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored []map[string]any
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, []map[string]any{{"field": "unread", "op": "gte", "number": float64(5), "text": ""}}) {
		t.Fatalf("stored rules = %s", raw)
	}
	input.Name = "Later"
	b := save(input)
	input.Name = "First"
	input.Position = 0
	c := save(input)
	checkStoredShelves(t, f.db, f.alice, c, a, b)
	checkStoredShelves(t, f.db, f.bob)
	if _, err := f.db.SaveShelf(ctx, f.bob, a); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("foreign update = %v", err)
	}
	if err := f.db.DeleteShelf(ctx, f.bob, a.ID, a.Revision); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("foreign delete = %v", err)
	}
	edit := a
	edit.Name = "Edited"
	edit.Match = "any"
	edit.Rules = []ShelfRule{{Field: "tag", Op: "is", Text: "Mystery"}}
	updated := save(edit)
	edit.Revision++
	if !reflect.DeepEqual(updated, edit) {
		t.Fatalf("update = %+v, want %+v", updated, edit)
	}
	if _, err := f.db.SaveShelf(ctx, f.alice, a); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale update = %v", err)
	}
	if err := f.db.DeleteShelf(ctx, f.alice, a.ID, a.Revision); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale delete = %v", err)
	}
	checkStoredShelves(t, f.db, f.alice, c, edit, b)
	if err := f.db.DeleteShelf(ctx, f.alice, edit.ID, edit.Revision); err != nil {
		t.Fatal(err)
	}
	checkStoredShelves(t, f.db, f.alice, c, b)
}

func TestShelfStorageCategoryReuse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	cat, err := f.db.CreateCategory(ctx, f.alice, "Original")
	if err != nil {
		t.Fatal(err)
	}
	input := Shelf{Name: "Five", Match: "all", Rules: []ShelfRule{
		{Field: "unread", Op: "gte", Number: 5},
		{Field: "category", Op: "is", Number: int64(cat.ID)},
	}}
	if _, err := f.db.SaveShelf(ctx, f.bob, input); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("foreign category = %v", err)
	}
	original, err := f.db.SaveShelf(ctx, f.alice, input)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Source", Match: "all", Rules: []ShelfRule{{Field: "source", Op: "is", Number: int64(cat.ID)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, cat.ID); err != nil {
		t.Fatal(err)
	}
	invalid := original
	invalid.InvalidCategory = true
	invalid.Revision++
	checkStoredShelves(t, f.db, f.alice, invalid, other)
	if _, err := f.db.SaveShelf(ctx, f.alice, invalid); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing category = %v", err)
	}
	replacement, err := f.db.CreateCategory(ctx, f.alice, "Replacement")
	if err != nil || replacement.ID != cat.ID {
		t.Fatalf("expected category ID %d to be reused, got %+v, %v", cat.ID, replacement, err)
	}
	if _, err := f.db.SaveShelf(ctx, f.alice, original); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale rebind = %v", err)
	}
	checkStoredShelves(t, f.db, f.alice, invalid, other)
	restored, err := f.db.SaveShelf(ctx, f.alice, invalid)
	if err != nil || restored.InvalidCategory || restored.Revision != invalid.Revision+1 {
		t.Fatalf("rebind = %+v, %v", restored, err)
	}
	checkStoredShelves(t, f.db, f.alice, restored, other)
}

func TestSmartShelfPolicy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	empty := map[string]bool{
		"quickButton": false, "pinFirst": false,
		"updateNotification": false, "showOnHome": false, "showContinueReading": false,
		"showUnreadCount": false, "blurCovers": false, "hideFromHome": false,
	}
	save := func(s Shelf, want map[string]bool) Shelf {
		t.Helper()
		got, err := f.db.SaveShelf(ctx, f.alice, s)
		if err != nil || !maps.Equal(got.Policy, want) {
			t.Fatalf("save policy = %v, %v, want %v", got.Policy, err, want)
		}
		if listed := shelfResult(t, f.db, f.alice, got.ID); !maps.Equal(listed.Policy, want) {
			t.Fatalf("listed policy = %v, want %v", listed.Policy, want)
		}
		return got
	}
	s := Shelf{Name: "Started", Match: "all", Rules: []ShelfRule{{Field: "started", Op: "is"}}}
	plain := save(s, empty)
	var raw string
	if err := f.db.r.QueryRowContext(ctx, "SELECT policy FROM smart_shelf WHERE id = ?", plain.ID).Scan(&raw); err != nil || raw != "{}" {
		t.Fatalf("default policy = %q, %v", raw, err)
	}
	s.Name = "Private"
	s.Policy = map[string]bool{"hideFromHome": true, "blurCovers": true}
	want := maps.Clone(empty)
	want["hideFromHome"], want["blurCovers"] = true, true
	s = save(s, want)
	s.Policy = nil
	s = save(s, want)
	s.Policy = map[string]bool{"showOnHome": true}
	want = maps.Clone(empty)
	want["showOnHome"] = true
	s = save(s, want)
	for _, key := range []string{"allowOutsideLibrary", "removeAfterRead", "unknown"} {
		s.Policy = map[string]bool{key: false}
		if _, err := f.db.SaveShelf(ctx, f.alice, s); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("policy key %q: %v", key, err)
		}
	}
	s.Policy = map[string]bool{}
	save(s, empty)
}
