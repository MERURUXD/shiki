package store

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func checkCategoryPolicy(t *testing.T, c model.Category, want model.ShelfPolicy) {
	t.Helper()
	var p model.ShelfPolicy
	if err := json.Unmarshal([]byte(c.ShelfPolicy), &p); err != nil || p != want {
		t.Fatalf("%s policy = %s, %v, want %+v", c.Name, c.ShelfPolicy, err, want)
	}
}

func TestPresetDefaultsAndRestore(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	cats := mustCategories(t, f.db, f.alice)
	check := func(cats []model.Category) {
		t.Helper()
		if len(cats) != 3 || cats[0].Preset != "favorite" || cats[0].Icon != "star" || !cats[0].AllowOutsideLibrary ||
			cats[1].Preset != "later" || cats[1].Icon != "clock-plus" || !cats[1].AllowOutsideLibrary ||
			cats[2].Preset != "discarded" || cats[2].Icon != "archive" || cats[2].InUpdate != model.InclusionExclude || cats[2].InDownload != model.InclusionExclude {
			t.Fatalf("defaults = %+v", cats)
		}
		checkCategoryPolicy(t, cats[0], model.ShelfPolicy{QuickButton: true, PinFirst: true, UpdateNotification: true})
		checkCategoryPolicy(t, cats[1], model.ShelfPolicy{RemoveAfterRead: true})
		checkCategoryPolicy(t, cats[2], model.ShelfPolicy{})
		var marker string
		if err := f.db.r.QueryRow("SELECT value FROM user_meta WHERE user_id=? AND scope='category' AND target_id=? AND key='sukimi.shelf'",
			f.alice, cats[2].ID).Scan(&marker); err != nil || marker != "1" {
			t.Fatalf("discard marker = %q, %v", marker, err)
		}
	}
	check(cats)
	for _, c := range cats {
		if err := f.db.DeleteCategory(ctx, f.alice, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	ordinary, err := f.db.CreateCategory(ctx, f.alice, cats[0].Name)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := f.db.RestorePresets(ctx, f.alice)
	if err != nil || len(restored) != 4 || restored[0] != ordinary || restored[1].Name != ordinary.Name+" 2" {
		t.Fatalf("restore = %+v, %v", restored, err)
	}
	check(restored[1:])
	later, err := f.db.UpdateCategory(ctx, f.alice, restored[2].ID, CategoryPatch{Name: ptr("Queue"), Icon: ptr("custom-2"), ShelfPolicy: map[string]bool{"pinFirst": true}, Revision: &restored[2].Revision})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, restored[1].ID); err != nil {
		t.Fatal(err)
	}
	again, err := f.db.RestorePresets(ctx, f.alice)
	if err != nil || len(again) != 4 || again[1] != later || again[2] != restored[3] {
		t.Fatalf("surviving shelves changed: %+v, %v", again, err)
	}
	if got, err := f.db.RestorePresets(ctx, f.alice); err != nil || !slices.Equal(got, again) {
		t.Fatalf("repeated restore = %+v, %v", got, err)
	}
}

func TestDismissedPresetWritesAndRules(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	other := addWorkManga(t, f.db, f.source, "/another")
	w := createTestWork(t, f.db, f.alice, f.manga, f.manga, other)
	for _, c := range mustCategories(t, f.db, f.alice) {
		if c.Preset == "discarded" {
			if err := f.db.DeleteCategory(ctx, f.alice, c.ID); err != nil {
				t.Fatal(err)
			}
			continue
		}
		s, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: c.Name, Match: "all", Rules: []ShelfRule{{Field: c.Preset, Op: "is"}}})
		if err != nil {
			t.Fatal(err)
		}
		edit := WorkMarkEdit{MangaID: f.manga, WorkID: w.ID, Feature: c.Preset, Value: "123"}
		if changed, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{edit}); err != nil || !changed {
			t.Fatalf("set %s = %v, %v", c.Preset, changed, err)
		}
		if err := f.db.DeleteCategory(ctx, f.alice, c.ID); err != nil {
			t.Fatal(err)
		}
		got := shelfResult(t, f.db, f.alice, s.ID)
		if !got.InvalidCategory || got.Revision != s.Revision+1 {
			t.Fatalf("dependent shelf = %+v", got)
		}
		k := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey(c.Preset, f.manga)}
		if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{k: "222"}); err != nil {
			t.Fatal(err)
		}
		edit.Previous = "123"
		if changed, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{edit}); err != nil || changed {
			t.Fatalf("dismissed edit = %v, %v", changed, err)
		}
		edit.Value = ""
		if changed, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{edit}); err != nil || changed {
			t.Fatalf("dismissed clear = %v, %v", changed, err)
		}
		var n int
		if err := f.db.r.QueryRow(`SELECT count(*) FROM user_meta WHERE user_id=? AND (key=? OR (key=? AND json_type(value,?) IS NOT NULL))`, f.alice, k.Key, workMarkKey(w.ID), "$."+c.Preset).Scan(&n); err != nil || n != 0 {
			t.Fatalf("stored marks = %d, %v", n, err)
		}
		if err := f.db.DeleteMeta(ctx, f.alice, k); err != nil {
			t.Fatal(err)
		}
	}
	if got := mustCategories(t, f.db, f.alice); len(got) != 0 {
		t.Fatalf("recreated presets: %+v", got)
	}
	for _, fact := range readShelfFacts(t, f.db, f.alice) {
		if fact.Favorite || fact.Later {
			t.Fatalf("stale mark: %+v", fact)
		}
	}
	out, err := f.db.ExportUser(ctx, f.alice)
	if err != nil || len(out.Categories) != 0 || len(out.Manga) != 1 || len(out.Manga[0].Categories) != 0 {
		t.Fatalf("export = %+v, %v", out, err)
	}
	ordinary, err := f.db.CreateCategory(ctx, f.alice, "Archive")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{{Scope: model.MetaCategory, TargetID: int64(ordinary.ID), Key: shelfCategoryKey}: "1"}); err != nil {
		t.Fatal(err)
	}
	if got := mustCategories(t, f.db, f.alice); len(got) != 1 || got[0] != ordinary {
		t.Fatalf("promoted despite dismissal: %+v", got)
	}
}

func TestImportRestoresOnlyKeyedPreset(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	backup, err := f.db.ExportUser(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range backup.Categories {
		if err := f.db.DeleteCategory(ctx, f.alice, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range backup.Categories {
		ids, err := f.db.ImportCategories(ctx, f.alice, []ImportCategory{{Name: c.Name, Meta: c.Meta}}, false, 1<<20, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := mustCategories(t, f.db, f.alice)
		if len(got) != i+1 || got[i].ID != ids[c.Name] || got[i].Preset != c.Preset {
			t.Fatalf("import %s = %+v", c.Name, got)
		}
		var n int
		if err := f.db.r.QueryRow("SELECT count(*) FROM preset_dismissed WHERE user_id=?", f.alice).Scan(&n); err != nil || n != 2-i {
			t.Fatalf("dismissals = %d, %v", n, err)
		}
	}
}

func TestPresetPolicyUpgrade(t *testing.T) {
	t.Parallel()
	db := upgradeFrom(t, 42, `INSERT INTO users(id,name,role,created_at) VALUES(1,'reader','user',0)`,
		`INSERT INTO category(user_id,name,sort,preset_key,shelf_policy) VALUES
 (1,'Stars',0,'favorite','{"pinFirst":false,"updateNotification":false,"blurCovers":true}'),
 (1,'Queue',1,'later','{"removeAfterRead":false}'),
 (1,'弃置',2,'','{}')`)
	cats := mustCategories(t, db, 1)
	if len(cats) != 4 || cats[0].Icon != "star" || cats[1].Icon != "clock-plus" || cats[2].Icon != "" || cats[3].Name != "弃置 2" || cats[3].Icon != "archive" {
		t.Fatalf("upgraded categories = %+v", cats)
	}
	checkCategoryPolicy(t, cats[0], model.ShelfPolicy{QuickButton: true, BlurCovers: true})
	checkCategoryPolicy(t, cats[1], model.ShelfPolicy{})
}

func TestCategoryIconAndDisplayOptions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	icon := strings.Repeat("x", 38) + "-2"
	cat, err := f.db.CreateCategoryWithIcon(ctx, f.alice, "Travel", icon)
	if err != nil {
		t.Fatal(err)
	}
	checkCategoryPolicy(t, cat, model.ShelfPolicy{})
	for _, bad := range []string{"A", " space", "a--b", "-a", "b-", "日", icon + "x"} {
		if _, err := f.db.CreateCategoryWithIcon(ctx, f.alice, "Invalid", bad); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("create icon %q: %v", bad, err)
		}
		if _, err := f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{Icon: &bad}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("update icon %q: %v", bad, err)
		}
	}
	cat, err = f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{Revision: &cat.Revision, ShelfPolicy: map[string]bool{"quickButton": true, "pinFirst": true}})
	if err != nil || cat.Icon != icon || mustCategories(t, f.db, f.alice)[3] != cat {
		t.Fatalf("updated = %+v, %v", cat, err)
	}
	checkCategoryPolicy(t, cat, model.ShelfPolicy{QuickButton: true, PinFirst: true})
	if cleared, err := f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{Icon: ptr("")}); err != nil || cleared.Icon != "" {
		t.Fatalf("clear icon = %+v, %v", cleared, err)
	}
}

func TestPresetBackfillKeepsNumberingPastOneHundred(t *testing.T) {
	t.Parallel()
	db := upgradeFrom(t, 42, `INSERT INTO users(id,name,role,created_at) VALUES (1,'reader','user',0)`,
		`WITH RECURSIVE names(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM names WHERE i<100)
 INSERT INTO category(user_id,name,sort)
 SELECT 1, CASE WHEN i=1 THEN '特别关心' ELSE '特别关心 ' || i END,i FROM names`)
	cats := mustCategories(t, db, 1)
	if len(cats) != 103 || cats[100].Name != "特别关心 101" || cats[100].Preset != "favorite" {
		t.Fatalf("backfilled categories = %+v", cats)
	}
}
