package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestUnifiedShelfMigrationPromotesDiscardShelf(t *testing.T) {
	t.Parallel()
	rows := []string{
		`INSERT INTO users(id,name,role,created_at) VALUES (1,'alice','user',0),(2,'bob','user',0)`,
		`INSERT INTO source(id,key,kind,name) VALUES (1,'fiction','plugin','Fiction')`,
		`INSERT INTO manga(id,source_id,url,title,created_at) VALUES (1,1,'/one','One',0),(2,1,'/two','Two',0)`,
		`INSERT INTO library_entry(user_id,manga_id,added_at) VALUES (1,1,100),(1,2,200),(2,1,300)`,
		`INSERT INTO category(id,user_id,name,sort) VALUES (10,1,'丢弃甲',0),(11,1,'丢弃乙',1),(20,2,'在追',0)`,
		`INSERT INTO category_manga(user_id,category_id,manga_id) VALUES (1,10,1),(1,11,2),(2,20,1)`,
		`INSERT INTO user_meta(user_id,scope,target_id,key,value) VALUES
			(1,'category',10,'sukimi.shelf','1'),(1,'category',11,'sukimi.shelf','1'),
			(1,'global',0,'sukimi.favorite.2','1700000000100'),
			(1,'global',0,'sukimi.later.1','1700000000200')`,
		`INSERT INTO smart_shelf(id,user_id,name,position,match_mode,rules) VALUES (7,1,'智能规则',0,'all','[]')`,
	}
	db := upgradeFrom(t, 37, rows...)
	byID := map[model.CategoryID]model.Category{}
	for _, c := range mustCategories(t, db, 1) {
		byID[c.ID] = c
	}
	if c := byID[10]; c.Preset != "discarded" || c.Name != "丢弃甲" ||
		c.InUpdate != model.InclusionExclude || c.InDownload != model.InclusionExclude {
		t.Fatalf("promoted shelf = %+v", c)
	}
	if c := byID[11]; c.Preset != "" {
		t.Fatalf("second marked category = %+v, want an ordinary category", c)
	}
	if len(byID) != 4 {
		t.Fatalf("alice categories = %+v, want the mark presets added", byID)
	}
	var n int
	if err := db.r.QueryRow(`SELECT count(*) FROM category_manga WHERE user_id=1 AND category_id=10`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("discarded members = %d, %v", n, err)
	}
	if err := db.r.QueryRow(`SELECT count(*) FROM category_manga WHERE user_id=1 AND category_id=11`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("second marked category members = %d, %v", n, err)
	}
	// Migration 39 moves the legacy marks onto their presets.
	if err := db.r.QueryRow(`SELECT count(*) FROM user_meta WHERE user_id=1 AND scope='global' AND key IN ('sukimi.favorite.2','sukimi.later.1')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("legacy work marks = %d, %v", n, err)
	}
	if err := db.r.QueryRow(`SELECT count(*) FROM category_external_manga`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("outside-library members = %d, %v", n, err)
	}
	var smartName string
	if err := db.r.QueryRow(`SELECT name FROM smart_shelf WHERE id=7`).Scan(&smartName); err != nil || smartName != "智能规则" {
		t.Fatalf("smart shelf changed = %q, %v", smartName, err)
	}
	bob := mustCategories(t, db, 2)
	if len(bob) != 4 || bob[0].Preset != "" || bob[0].InUpdate == model.InclusionExclude {
		t.Fatalf("bob categories = %+v", bob)
	}
}

func mustCategories(t *testing.T, db *DB, uid model.UserID) []model.Category {
	t.Helper()
	c, err := db.Categories(t.Context(), uid)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestUnifiedShelfMarkerPromotesOnlyTheFirstShelf(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	removeDiscardedFixture(t, f.db, f.alice)
	first, err := f.db.CreateCategory(ctx, f.alice, "搁置")
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.db.CreateCategory(ctx, f.alice, "搁置 2")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []model.CategoryID{first.ID, second.ID} {
		if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
			{Scope: model.MetaCategory, TargetID: int64(id), Key: "sukimi.shelf"}: "1",
		}); err != nil {
			t.Fatal(err)
		}
	}
	byID := map[model.CategoryID]model.Category{}
	for _, c := range mustCategories(t, f.db, f.alice) {
		byID[c.ID] = c
	}
	if c := byID[first.ID]; c.Preset != "discarded" || c.InUpdate != model.InclusionExclude || c.InDownload != model.InclusionExclude {
		t.Fatalf("first marked category = %+v", c)
	}
	if c := byID[second.ID]; c.Preset != "" {
		t.Fatalf("second marked category = %+v", c)
	}
	name := "弃置"
	if _, err := f.db.UpdateCategory(ctx, f.alice, first.ID, CategoryPatch{Name: &name}); err != nil {
		t.Fatalf("rename preset = %v", err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, second.ID); err != nil {
		t.Fatalf("delete ordinary category = %v", err)
	}
	other, err := f.db.CreateCategory(ctx, f.bob, "Archive")
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCategories(t, f.db, f.bob); len(got) != 4 || got[3].ID != other.ID || got[3].Preset != "" {
		t.Fatalf("bob categories = %+v", got)
	}
}

func TestUnifiedShelfKeepsOutsideLibraryMembers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	second := addWorkManga(t, f.db, f.source, "/outside")
	createTestWork(t, f.db, f.alice, f.manga, f.manga, second)
	cat, err := f.db.CreateCategory(ctx, f.alice, "Reading")
	if err != nil {
		t.Fatal(err)
	}
	allow := true
	if _, err := f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{AllowOutsideLibrary: &allow, Revision: &cat.Revision}); err != nil {
		t.Fatal(err)
	}
	count := func(table string, manga model.MangaID) int {
		t.Helper()
		var n int
		if err := f.db.r.QueryRow(`SELECT count(*) FROM `+table+` WHERE user_id=? AND category_id=? AND manga_id=?`, f.alice, cat.ID, manga).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// A write through one member covers the whole work, keeping the
	// unfavorited alternate outside the library table.
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	if count("category_manga", f.manga) != 1 || count("category_external_manga", second) != 1 {
		t.Fatal("work membership was not expanded to both members")
	}
	joined := func() int64 {
		t.Helper()
		var at int64
		if err := f.db.r.QueryRow(`SELECT added_at FROM category_manga WHERE user_id=? AND category_id=? AND manga_id=?`, f.alice, cat.ID, f.manga).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := joined()
	if _, err := f.db.w.Exec(`UPDATE category_manga SET added_at = added_at - 1000 WHERE user_id=? AND category_id=?`, f.alice, cat.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	if got := joined(); got != before-1000 {
		t.Fatalf("re-setting categories reset the join time: %d, want %d", got, before-1000)
	}
	if err := f.db.ChangeMangaCategories(ctx, f.alice, []model.MangaID{f.manga}, []model.CategoryID{cat.ID}, nil); err != nil {
		t.Fatal(err)
	}
	if got := joined(); got != before-1000 {
		t.Fatalf("adding again reset the join time: %d, want %d", got, before-1000)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, second); err != nil {
		t.Fatal(err)
	}
	if count("category_manga", second) != 1 || count("category_external_manga", second) != 0 {
		t.Fatal("member did not move into the library table")
	}
	if err := f.db.RemoveFromLibrary(ctx, f.alice, second); err != nil {
		t.Fatal(err)
	}
	if count("category_manga", second) != 0 || count("category_external_manga", second) != 1 {
		t.Fatal("member was lost when leaving the library")
	}
	ordinary, err := f.db.CreateCategory(ctx, f.alice, "Plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{ordinary.ID}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.db.r.QueryRow(`SELECT count(*) FROM category_external_manga WHERE user_id=? AND category_id=?`, f.alice, ordinary.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("ordinary category outside-library members = %d, %v", n, err)
	}
	estimate, err := f.db.MihonExportPreview(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	if estimate.OutsideLibraryOmitted != 0 {
		t.Fatalf("omitted = %d after the work moved to another category", estimate.OutsideLibraryOmitted)
	}
}

func TestUnifiedShelfRevisionAndTypedPolicy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	c, err := f.db.CreateCategory(ctx, f.alice, "Reading")
	if err != nil {
		t.Fatal(err)
	}
	name := "Renamed"
	if _, err := f.db.UpdateCategory(ctx, f.alice, c.ID, CategoryPatch{Name: &name}); err != nil {
		t.Fatalf("legacy name update without revision = %v", err)
	}
	show := false
	if _, err := f.db.UpdateCategory(ctx, f.alice, c.ID, CategoryPatch{ShowInBar: &show}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("shelf update without revision = %v", err)
	}
	wrong := int64(1)
	if _, err := f.db.UpdateCategory(ctx, f.alice, c.ID, CategoryPatch{ShowInBar: &show, Revision: &wrong}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale shelf revision = %v", err)
	}
	current, err := f.db.Categories(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	var got model.Category
	for _, item := range current {
		if item.ID == c.ID {
			got = item
		}
	}
	policy := map[string]bool{"hideFromHome": true, "showOnHome": true, "allowOutsideLibrary": true}
	updated, err := f.db.UpdateCategory(ctx, f.alice, c.ID, CategoryPatch{ShelfPolicy: policy, Revision: &got.Revision})
	if err != nil || !updated.AllowOutsideLibrary || updated.ShelfPolicy == "" {
		t.Fatalf("typed shelf policy = %+v, %v", updated, err)
	}
	var stored model.ShelfPolicy
	if err := json.Unmarshal([]byte(updated.ShelfPolicy), &stored); err != nil || !stored.HideFromHome {
		t.Fatalf("stored policy = %s, %v", updated.ShelfPolicy, err)
	}
	policy["unknown"] = true
	if _, err := f.db.UpdateCategory(ctx, f.alice, c.ID, CategoryPatch{ShelfPolicy: policy, Revision: &updated.Revision}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("unknown shelf policy key = %v", err)
	}
}

func TestUnifiedShelfWorkEditsCoverOutsideMembers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	second := addWorkManga(t, f.db, f.source, "/outside")
	work := createTestWork(t, f.db, f.alice, f.manga, f.manga, second)
	cat, err := f.db.CreateCategory(ctx, f.alice, "Reading")
	if err != nil {
		t.Fatal(err)
	}
	allow := true
	if cat, err = f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{AllowOutsideLibrary: &allow, Revision: &cat.Revision}); err != nil {
		t.Fatal(err)
	}
	outside := func() int {
		t.Helper()
		var n int
		if err := f.db.r.QueryRow(`SELECT count(*) FROM category_external_manga WHERE user_id=? AND category_id=? AND manga_id=?`, f.alice, cat.ID, second).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	edit := func(action string, add, remove []model.CategoryID) {
		t.Helper()
		w, err := f.db.Work(ctx, f.alice, work.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.EditWorkLibrary(ctx, f.alice, WorkLibraryEdit{
			Targets: []WorkLibraryTarget{{MangaID: f.manga, WorkID: w.ID, Revision: w.Revision}},
			Action:  action, Categories: add, Remove: remove,
		}); err != nil {
			t.Fatal(err)
		}
	}
	edit("change", []model.CategoryID{cat.ID}, nil)
	if outside() != 1 {
		t.Fatal("work-level add left the outside member out")
	}
	edit("change", nil, []model.CategoryID{cat.ID})
	if outside() != 0 {
		t.Fatal("work-level remove kept the outside member")
	}
	edit("set", []model.CategoryID{cat.ID}, nil)
	if outside() != 1 {
		t.Fatal("work-level set left the outside member out")
	}
	edit("set", nil, nil)
	if outside() != 0 {
		t.Fatal("work-level set to nothing kept the outside member")
	}

	edit("set", []model.CategoryID{cat.ID}, nil)
	deny := false
	got, err := f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{AllowOutsideLibrary: &deny, Revision: &cat.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if outside() != 0 || got.AllowOutsideLibrary {
		t.Fatalf("disabling outside members kept them: %+v", got)
	}
	if strings.Contains(got.ShelfPolicy, "allowOutsideLibrary") {
		t.Fatalf("policy stores a second copy of the column: %s", got.ShelfPolicy)
	}
}

func TestUnifiedShelfMangaMergeKeepsJoinTime(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	other := addWorkManga(t, f.db, f.source, "/other")
	cat, err := f.db.CreateCategory(ctx, f.alice, "Reading")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.Exec(`UPDATE category_manga SET added_at=1234 WHERE user_id=? AND category_id=?`, f.alice, cat.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.tx(ctx, func(tx *sql.Tx) error { return mergeManga(ctx, tx, int64(f.manga), int64(other)) }); err != nil {
		t.Fatal(err)
	}
	var at int64
	if err := f.db.r.QueryRow(`SELECT added_at FROM category_manga WHERE user_id=? AND category_id=? AND manga_id=?`, f.alice, cat.ID, other).Scan(&at); err != nil || at != 1234 {
		t.Fatalf("merged join time = %d, %v", at, err)
	}
}

func TestUnifiedShelfMergeIntoLibraryTargetKeepsOneTable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	from := addWorkManga(t, f.db, f.source, "/from")
	cat, err := f.db.CreateCategory(ctx, f.alice, "Later")
	if err != nil {
		t.Fatal(err)
	}
	allow := true
	if _, err := f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{AllowOutsideLibrary: &allow, Revision: &cat.Revision}); err != nil {
		t.Fatal(err)
	}
	// from is outside the library in the shelf; the target f.manga is in the library.
	if _, err := f.db.w.Exec(`INSERT INTO category_external_manga(user_id,category_id,manga_id,added_at) VALUES (?,?,?,77)`, f.alice, cat.ID, from); err != nil {
		t.Fatal(err)
	}
	if err := f.db.tx(ctx, func(tx *sql.Tx) error { return mergeManga(ctx, tx, int64(from), int64(f.manga)) }); err != nil {
		t.Fatal(err)
	}
	var internal, external int
	if err := f.db.r.QueryRow(`SELECT (SELECT count(*) FROM category_manga WHERE user_id=?1 AND manga_id=?2),
		(SELECT count(*) FROM category_external_manga WHERE user_id=?1 AND manga_id=?2)`, f.alice, f.manga).Scan(&internal, &external); err != nil {
		t.Fatal(err)
	}
	if internal != 1 || external != 0 {
		t.Fatalf("merged membership: internal=%d external=%d", internal, external)
	}
	if err := f.db.RemoveFromLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatalf("leaving the library after a merge = %v", err)
	}
}

func TestUnifiedShelfLeavingLibraryToleratesStrayOutsideRow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	cat, err := f.db.CreateCategory(ctx, f.alice, "Later")
	if err != nil {
		t.Fatal(err)
	}
	allow := true
	if _, err := f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{AllowOutsideLibrary: &allow, Revision: &cat.Revision}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.Exec(`INSERT INTO category_external_manga(user_id,category_id,manga_id,added_at) VALUES (?,?,?,1)`, f.alice, cat.ID, f.manga); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RemoveFromLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatalf("leaving the library with a stray outside row = %v", err)
	}
}

func TestUnifiedShelfImportRoutesDiscardShelfToPreset(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	shelf := mustCategories(t, f.db, f.alice)[2]
	ids, err := f.db.ImportCategories(ctx, f.alice, []ImportCategory{{Name: "搁置", Meta: map[string]string{"sukimi.shelf": "1"}}}, false, 1<<20,
		func(existing, incoming []byte, _ int) ([]byte, error) { return existing, nil })
	if err != nil {
		t.Fatal(err)
	}
	if ids["搁置"] != shelf.ID {
		t.Fatalf("imported discard shelf = %d, want preset %d", ids["搁置"], shelf.ID)
	}
	if got := mustCategories(t, f.db, f.alice); len(got) != 3 {
		t.Fatalf("categories after import = %+v", got)
	}
}

func TestUnifiedShelfMarkerBatchPromotesLowestID(t *testing.T) {
	t.Parallel()
	for range 20 {
		f := newFixture(t)
		ctx := t.Context()
		removeDiscardedFixture(t, f.db, f.alice)
		a, err := f.db.CreateCategory(ctx, f.alice, "A")
		if err != nil {
			t.Fatal(err)
		}
		b, err := f.db.CreateCategory(ctx, f.alice, "B")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
			{Scope: model.MetaCategory, TargetID: int64(b.ID), Key: "sukimi.shelf"}: "1",
			{Scope: model.MetaCategory, TargetID: int64(a.ID), Key: "sukimi.shelf"}: "1",
		}); err != nil {
			t.Fatal(err)
		}
		for _, c := range mustCategories(t, f.db, f.alice) {
			if (c.Preset == "discarded") != (c.ID == a.ID) {
				t.Fatalf("promoted %+v, want category %d", c, a.ID)
			}
		}
	}
}

// Simulate an account missing the preset without an explicit dismissal.
func removeDiscardedFixture(t *testing.T, db *DB, uid model.UserID) {
	t.Helper()
	if _, err := db.w.Exec(`DELETE FROM category WHERE user_id=? AND preset_key='discarded'`, uid); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateCategoryRejectsAllowOutsideLibraryConflict(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	cat, err := f.db.CreateCategory(ctx, f.alice, "OutsideConflict")
	if err != nil {
		t.Fatal(err)
	}
	allow := true
	cat, err = f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{
		AllowOutsideLibrary: &allow,
		ShelfPolicy:         map[string]bool{"pinFirst": true, "quickButton": true},
		Revision:            &cat.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	outsideManga := addWorkManga(t, f.db, f.source, "/outside-conflict")
	if _, err := f.db.w.Exec(`INSERT INTO category_external_manga(user_id,category_id,manga_id,added_at) VALUES (?,?,?,100)`,
		f.alice, cat.ID, outsideManga); err != nil {
		t.Fatal(err)
	}
	extCount := func() int {
		t.Helper()
		var n int
		if err := f.db.r.QueryRow(`SELECT count(*) FROM category_external_manga WHERE user_id=? AND category_id=?`, f.alice, cat.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Conflicting top-level true vs shelfPolicy false must return ErrInvalid and not delete outside members.
	if _, err := f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{
		AllowOutsideLibrary: ptr(true),
		ShelfPolicy:         map[string]bool{"allowOutsideLibrary": false, "pinFirst": false},
		Revision:            &cat.Revision,
	}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("conflict true/false: err = %v, want ErrInvalid", err)
	}
	if extCount() != 1 {
		t.Fatalf("conflict true/false deleted outside-library members: count = %d", extCount())
	}

	// Conflicting top-level false vs shelfPolicy true must also return ErrInvalid.
	if _, err := f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{
		AllowOutsideLibrary: ptr(false),
		ShelfPolicy:         map[string]bool{"allowOutsideLibrary": true},
		Revision:            &cat.Revision,
	}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("conflict false/true: err = %v, want ErrInvalid", err)
	}
	if extCount() != 1 {
		t.Fatalf("conflict false/true deleted outside-library members: count = %d", extCount())
	}

	// Verify category revision and policy remained untouched.
	var stored model.Category
	for _, c := range mustCategories(t, f.db, f.alice) {
		if c.ID == cat.ID {
			stored = c
		}
	}
	if stored.Revision != cat.Revision || !stored.AllowOutsideLibrary {
		t.Fatalf("category changed after conflict: got %+v, want rev %d allowOutsideLibrary=true", stored, cat.Revision)
	}
	var sp model.ShelfPolicy
	if err := json.Unmarshal([]byte(stored.ShelfPolicy), &sp); err != nil || !sp.PinFirst || !sp.QuickButton {
		t.Fatalf("policy changed after conflict: %s (%v)", stored.ShelfPolicy, err)
	}

	// Matching values succeed and keep outside-library members.
	cat, err = f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{
		AllowOutsideLibrary: ptr(true),
		ShelfPolicy:         map[string]bool{"allowOutsideLibrary": true, "pinFirst": true},
		Revision:            &cat.Revision,
	})
	if err != nil {
		t.Fatalf("matching true/true: %v", err)
	}
	if cat.Revision != stored.Revision+1 || !cat.AllowOutsideLibrary || extCount() != 1 {
		t.Fatalf("after matching update: cat=%+v ext=%d", cat, extCount())
	}

	// Non-nil empty ShelfPolicy clears all JSON policy keys while preserving AllowOutsideLibrary.
	cat, err = f.db.UpdateCategory(ctx, f.alice, cat.ID, CategoryPatch{
		ShelfPolicy: map[string]bool{},
		Revision:    &cat.Revision,
	})
	if err != nil {
		t.Fatalf("empty ShelfPolicy: %v", err)
	}
	if !cat.AllowOutsideLibrary || extCount() != 1 {
		t.Fatalf("empty ShelfPolicy changed allowOutsideLibrary: cat=%+v ext=%d", cat, extCount())
	}
	if err := json.Unmarshal([]byte(cat.ShelfPolicy), &sp); err != nil || sp != (model.ShelfPolicy{}) {
		t.Fatalf("empty ShelfPolicy did not clear keys: %s (%v)", cat.ShelfPolicy, err)
	}
}
