package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestSmartShelfIconAndDisplayOptions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	s := Shelf{Name: "Started", Match: "all", Rules: []ShelfRule{{Field: "started", Op: "is"}}}
	for _, icon := range []string{"Star", "-star", "star-", "star--2", "a_b", "a b", "猫", strings.Repeat("a", 41)} {
		s.Icon = &icon
		if _, err := f.db.SaveShelf(ctx, f.alice, s); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("icon %q: %v", icon, err)
		}
	}
	save := func(input Shelf, icon string, quick, pin bool) Shelf {
		t.Helper()
		got, err := f.db.SaveShelf(ctx, f.alice, input)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range []Shelf{got, shelfResult(t, f.db, f.alice, got.ID).Shelf} {
			if row.Icon == nil || *row.Icon != icon || row.Policy["quickButton"] != quick || row.Policy["pinFirst"] != pin {
				t.Fatalf("shelf = %+v, want icon %q, quickButton %t, pinFirst %t", row, icon, quick, pin)
			}
		}
		return got
	}
	s.Icon = nil
	save(s, "", false, false)
	s.Name = "In progress"
	icon := strings.Repeat("a", 38) + "-2"
	s.Icon = &icon
	s.Policy = map[string]bool{"quickButton": true}
	s = save(s, icon, true, false)
	s.Icon, s.Policy = nil, nil
	s = save(s, icon, true, false)
	s.Icon = ptr("")
	s.Policy = map[string]bool{"pinFirst": true}
	save(s, "", false, true)
}

func TestNSFWShelfIcon(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := upgradeFrom(t, 42, `INSERT INTO users(id,name,role,created_at) VALUES (1,'alice','user',0)`)
	bob, err := db.CreateUser(ctx, "bob", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	s := initialNSFWShelf(t, db, 1)
	if s.Icon == nil || *s.Icon != "eye-off" {
		t.Fatalf("migrated shelf = %+v", s)
	}
	s.Icon = ptr("bad--icon")
	if _, err := db.SaveShelf(ctx, 1, s); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("invalid system icon: %v", err)
	}
	s.Icon = ptr("shield-2")
	s.Policy["quickButton"], s.Policy["pinFirst"] = true, true
	s, err = db.SaveShelf(ctx, 1, s)
	if err != nil {
		t.Fatal(err)
	}
	s.Icon, s.Policy = nil, nil
	if _, err := db.SaveShelf(ctx, 1, s); err != nil {
		t.Fatal(err)
	}
	got := initialNSFWShelf(t, db, 1)
	if got.Icon == nil || *got.Icon != "shield-2" || !got.Policy["quickButton"] || !got.Policy["pinFirst"] {
		t.Fatalf("edited shelf = %+v", got)
	}
	other := initialNSFWShelf(t, db, bob.ID)
	if other.Icon == nil || *other.Icon != "eye-off" || other.Policy["quickButton"] || other.Policy["pinFirst"] {
		t.Fatalf("other user's shelf = %+v", other)
	}
}
