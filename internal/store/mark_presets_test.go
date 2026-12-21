package store

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestMarkPresetsMigrationMovesMarks(t *testing.T) {
	rows := []string{
		`INSERT INTO users(id,name,role,created_at) VALUES (1,'alice','user',0),(2,'bob','user',0)`,
		`INSERT INTO source(id,key,kind,name) VALUES (1,'fiction','plugin','Fiction')`,
		`INSERT INTO manga(id,source_id,url,title,created_at) VALUES (1,1,'/one','One',0),(2,1,'/two','Two',0),
			(3,1,'/three','Three',0),(4,1,'/four','Four',0)`,
		`INSERT INTO library_entry(user_id,manga_id,added_at) VALUES (1,1,100),(1,2,200)`,
		`INSERT INTO category(id,user_id,name,sort) VALUES (10,1,'特别关心',0)`,
		`INSERT INTO work(id,user_id,revision) VALUES (5,1,1)`,
		`INSERT INTO work_member(user_id,work_id,manga_id,is_primary) VALUES (1,5,2,1),(1,5,3,0)`,
		// The work record's clear wins over a member's stale key.
		`INSERT INTO user_meta(user_id,scope,target_id,key,value) VALUES
			(1,'global',0,'sukimi.work.5','{"favorite":"","later":"500","nsfw":"1"}'),
			(1,'global',0,'sukimi.favorite.3','100'),
			(1,'global',0,'sukimi.favorite.1','1700.9'),
			(1,'global',0,'sukimi.later.4',' 0x10 '),
			(1,'global',0,'sukimi.later.99','5'),
			(2,'global',0,'sukimi.nsfw.m.1','1')`,
	}
	db := upgradeFrom(t, 38, rows...)
	presets := map[string]model.Category{}
	for _, c := range mustCategories(t, db, 1) {
		if c.Preset != "" {
			presets[c.Preset] = c
		}
	}
	// The user's own category keeps its name; the preset takes the next one.
	if presets["favorite"].Name != "特别关心 2" || !presets["favorite"].AllowOutsideLibrary || presets["later"].Name != "稍后再看" {
		t.Fatalf("presets = %+v", presets)
	}
	members := func(table string, cat model.CategoryID) map[model.MangaID]int64 {
		t.Helper()
		rows, err := db.r.Query(`SELECT manga_id, added_at FROM `+table+` WHERE user_id = 1 AND category_id = ?`, cat)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[model.MangaID]int64{}
		for rows.Next() {
			var id model.MangaID
			var at int64
			if err := rows.Scan(&id, &at); err != nil {
				t.Fatal(err)
			}
			out[id] = at
		}
		return out
	}
	fav, later := presets["favorite"].ID, presets["later"].ID
	if got := members("category_manga", fav); !maps.Equal(got, map[model.MangaID]int64{1: 1700}) {
		t.Fatalf("favorite members = %v", got)
	}
	if got := members("category_external_manga", fav); len(got) != 0 {
		t.Fatalf("favorite outside members = %v", got)
	}
	if got := members("category_manga", later); !maps.Equal(got, map[model.MangaID]int64{2: 500}) {
		t.Fatalf("later members = %v", got)
	}
	if got := members("category_external_manga", later); !maps.Equal(got, map[model.MangaID]int64{3: 500, 4: 16}) {
		t.Fatalf("later outside members = %v", got)
	}
	var n int
	if err := db.r.QueryRow(`SELECT count(*) FROM user_meta WHERE key GLOB 'sukimi.favorite.*' OR key GLOB 'sukimi.later.*'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("legacy mark keys left = %d, %v", n, err)
	}
	var record string
	if err := db.r.QueryRow(`SELECT value FROM user_meta WHERE user_id = 1 AND key = 'sukimi.work.5'`).Scan(&record); err != nil ||
		record != `{"favorite":"","nsfw":"1"}` {
		t.Fatalf("stored record = %s, %v", record, err)
	}
	groups, legacy, err := db.WorkMarks(t.Context(), 1)
	if err != nil || len(groups) != 1 || !maps.Equal(groups[0].Values, workMarkValues{"favorite": "", "later": "500", "nsfw": "1"}) {
		t.Fatalf("work marks = %+v, %v", groups, err)
	}
	if legacy[legacyWorkMarkKey("favorite", 1)] != "1700" || legacy[legacyWorkMarkKey("later", 4)] != "16" {
		t.Fatalf("legacy view = %v", legacy)
	}
	if bob := mustCategories(t, db, 2); len(bob) != 0 {
		t.Fatalf("bob got presets without marks: %+v", bob)
	}
}

// The preset membership is the only copy: a category edit is a mark edit
// and the other way round.
func TestPresetMarksAndCategoriesAreOneState(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	if err := f.db.AddToLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{MangaID: f.manga, Feature: "favorite", Value: "1234.5"}}); err != nil {
		t.Fatal(err)
	}
	fav, ok, err := markPreset(ctx, f.db.r, f.alice, "favorite")
	if err != nil || !ok {
		t.Fatalf("favorite preset = %v, %v", ok, err)
	}
	categories := func() []model.CategoryID {
		t.Helper()
		lib, err := f.db.Library(ctx, f.alice)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range lib {
			if e.MangaID == f.manga {
				return e.Categories
			}
		}
		t.Fatal("manga left the library")
		return nil
	}
	if got := categories(); !slices.Equal(got, []model.CategoryID{fav}) {
		t.Fatalf("categories after favorite = %v", got)
	}
	legacyFavorite := func() string {
		t.Helper()
		_, legacy, err := f.db.WorkMarks(ctx, f.alice)
		if err != nil {
			t.Fatal(err)
		}
		return legacy[legacyWorkMarkKey("favorite", f.manga)]
	}
	if got := legacyFavorite(); got != "1234" {
		t.Fatalf("favorite view = %q", got)
	}
	if err := f.db.ChangeMangaCategories(ctx, f.alice, []model.MangaID{f.manga}, nil, []model.CategoryID{fav}); err != nil {
		t.Fatal(err)
	}
	if got := legacyFavorite(); got != "" {
		t.Fatalf("favorite after leaving the shelf = %q", got)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{fav}); err != nil {
		t.Fatal(err)
	}
	if got := legacyFavorite(); got == "" {
		t.Fatal("joining the shelf did not mark the manga")
	}
	// Bob's view is his own.
	if _, legacy, err := f.db.WorkMarks(ctx, f.bob); err != nil || len(legacy) != 0 {
		t.Fatalf("bob marks = %v, %v", legacy, err)
	}
}

func TestPresetMarkSurvivesLeavingTheLibrary(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	if err := f.db.AddToLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{MangaID: f.manga, Feature: "later", Value: "77"}}); err != nil {
		t.Fatal(err)
	}
	later := func() string {
		t.Helper()
		_, legacy, err := f.db.WorkMarks(ctx, f.alice)
		if err != nil {
			t.Fatal(err)
		}
		return legacy[legacyWorkMarkKey("later", f.manga)]
	}
	if err := f.db.RemoveFromLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	if got := later(); got != "77" {
		t.Fatalf("later outside the library = %q", got)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	if got := later(); got != "77" {
		t.Fatalf("later back in the library = %q", got)
	}
	id, _, err := markPreset(ctx, f.db.r, f.alice, "later")
	if err != nil {
		t.Fatal(err)
	}
	c := mustCategories(t, f.db, f.alice)[0]
	off := false
	if _, err := f.db.UpdateCategory(ctx, f.alice, id, CategoryPatch{AllowOutsideLibrary: &off, Revision: &c.Revision}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("turning off outside members of the later shelf = %v", err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, id); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("deleting the later shelf = %v", err)
	}
}

// Older clients still read and write the legacy keys through meta.
func TestLegacyMetaWritesPresetMarks(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", f.manga)}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "42"}); err != nil {
		t.Fatal(err)
	}
	var stored int
	if err := f.db.r.QueryRow(`SELECT count(*) FROM user_meta WHERE key = ?`, key.Key).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("legacy key stored as meta: %d, %v", stored, err)
	}
	list := func() map[model.MetaKey]string {
		t.Helper()
		got, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal, Prefix: "sukimi.favorite."})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := list(); !maps.Equal(got, map[model.MetaKey]string{key: "42"}) {
		t.Fatalf("listed legacy marks = %v", got)
	}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "not a time"}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("invalid mark time = %v", err)
	}
	if err := f.db.DeleteMeta(ctx, f.alice, key); err != nil {
		t.Fatal(err)
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("legacy marks after delete = %v", got)
	}
}
