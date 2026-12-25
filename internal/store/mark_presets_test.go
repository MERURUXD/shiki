package store

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestMarkPresetsMigrationMovesMarks(t *testing.T) {
	t.Parallel()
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
	if bob := mustCategories(t, db, 2); len(bob) != 3 {
		t.Fatalf("bob presets: %+v", bob)
	}
}

// The preset membership is the only copy: a category edit is a mark edit
// and the other way round.
func TestPresetMarksAndCategoriesAreOneState(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	c := mustCategories(t, f.db, f.alice)[1]
	off := false
	if _, err := f.db.UpdateCategory(ctx, f.alice, id, CategoryPatch{AllowOutsideLibrary: &off, Revision: &c.Revision}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("turning off outside members of the later shelf = %v", err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, id); err != nil {
		t.Fatalf("deleting the later shelf = %v", err)
	}
}

// Older clients still read and write the legacy keys through meta.
func TestLegacyMetaWritesPresetMarks(t *testing.T) {
	t.Parallel()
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

func presetTimes(t *testing.T, db *DB, uid model.UserID, feature string, manga ...model.MangaID) map[model.MangaID]int64 {
	t.Helper()
	times, err := presetMarkTimes(t.Context(), db.r, uid, manga)
	if err != nil {
		t.Fatal(err)
	}
	out := map[model.MangaID]int64{}
	for id, features := range times {
		if at, ok := features[feature]; ok {
			out[id] = at
		}
	}
	return out
}

// Editing a work leaves its members' own memberships alone unless the
// members holding a mark leave.
func TestSaveWorkKeepsMemberMarksApart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	a := f.manga
	b := addWorkManga(t, f.db, source, "/apart/b")
	c := addWorkManga(t, f.db, source, "/apart/c")
	work := createTestWork(t, f.db, f.alice, a, a, b)
	key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", a)}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "40"}); err != nil {
		t.Fatal(err)
	}
	appended, _, err := f.db.SaveWork(ctx, f.alice, work.ID, work.Revision, b, []model.MangaID{a, b, c})
	if err != nil {
		t.Fatal(err)
	}
	if got := presetTimes(t, f.db, f.alice, "favorite", a, b, c); !maps.Equal(got, map[model.MangaID]int64{a: 40}) {
		t.Fatalf("favorites after a primary change and an append = %v", got)
	}
	if _, _, err := f.db.SaveWork(ctx, f.alice, work.ID, appended.Revision, b, []model.MangaID{b, c}); err != nil {
		t.Fatal(err)
	}
	if got := presetTimes(t, f.db, f.alice, "favorite", a, b, c); !maps.Equal(got, map[model.MangaID]int64{a: 40, b: 40, c: 40}) {
		t.Fatalf("favorites after the holder left = %v", got)
	}
}

// A plugin takeover that moves a work's only marked member into another
// work leaves the mark on the members that stay.
func TestPluginTakeoverKeepsSurvivingWorkMarks(t *testing.T) {
	t.Parallel()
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
	to := addWorkManga(t, f.db, native, "/takeover")
	_, from, _ := importForeign(t, f, 42, "/takeover")
	stays := addWorkManga(t, f.db, native, "/takeover/stays")
	partner := addWorkManga(t, f.db, native, "/takeover/partner")
	createTestWork(t, f.db, f.alice, from, from, stays)
	createTestWork(t, f.db, f.alice, to, to, partner)
	key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", from)}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "60"}); err != nil {
		t.Fatal(err)
	}
	install("1.1.0", []int64{42})
	if got := presetTimes(t, f.db, f.alice, "later", to, stays, partner); !maps.Equal(got, map[model.MangaID]int64{to: 60, stays: 60}) {
		t.Fatalf("later after the takeover = %v", got)
	}
}

// A backup names its mark presets by key, not by their changeable name:
// a renamed preset receives its shelf with the shelf's meta, and an ordinary
// category under the default name stays ordinary.
func TestImportCategoriesMatchesPresetsByKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{MangaID: f.manga, Feature: "favorite", Value: "5"}}); err != nil {
		t.Fatal(err)
	}
	id, _, err := markPreset(ctx, f.db.r, f.alice, "favorite")
	if err != nil {
		t.Fatal(err)
	}
	name := "必看"
	if _, err := f.db.UpdateCategory(ctx, f.alice, id, CategoryPatch{Name: &name}); err != nil {
		t.Fatal(err)
	}
	export, err := f.db.ExportUser(ctx, f.alice)
	if err != nil || len(export.Categories) != 3 || export.Categories[0].Meta[presetCategoryKey] != "favorite" {
		t.Fatalf("exported categories = %+v, %v", export.Categories, err)
	}
	ids, err := f.db.ImportCategories(ctx, f.alice, []ImportCategory{
		{Name: "旧名", Meta: map[string]string{presetCategoryKey: "favorite", "sukimi.color": "red"}},
		{Name: "特别关心"},
	}, false, 1<<20, nil)
	if err != nil || ids["旧名"] != id || ids["特别关心"] == id {
		t.Fatalf("imported ids = %v, %v; want only the keyed shelf in preset %d", ids, err, id)
	}
	cats := mustCategories(t, f.db, f.alice)
	if len(cats) != 4 || cats[0].Name != "必看" || cats[3].Name != "特别关心" || cats[3].Preset != "" {
		t.Fatalf("categories after import = %+v", cats)
	}
	target := int64(id)
	meta, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaCategory, Target: &target})
	if err != nil || !maps.Equal(meta, map[model.MetaKey]string{{Scope: model.MetaCategory, TargetID: target, Key: "sukimi.color"}: "red"}) {
		t.Fatalf("preset meta after import = %v, %v", meta, err)
	}
	reserved := model.MetaKey{Scope: model.MetaCategory, TargetID: target, Key: presetCategoryKey}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{reserved: "later"}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("writing the reserved key = %v", err)
	}
}

func TestSetPresetMarkReplacesStrayRow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	if err := f.db.AddToLibrary(ctx, f.alice, f.manga); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{MangaID: f.manga, Feature: "later", Value: "10"}}); err != nil {
		t.Fatal(err)
	}
	id, _, err := markPreset(ctx, f.db.r, f.alice, "later")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, `INSERT INTO category_external_manga (user_id, category_id, manga_id, added_at) VALUES (?, ?, ?, 99)`,
		f.alice, id, f.manga); err != nil {
		t.Fatal(err)
	}
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		return setPresetMark(ctx, tx, f.alice, "later", []model.MangaID{f.manga}, "20")
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.db.r.QueryRow(`SELECT count(*) FROM category_external_manga WHERE user_id = ? AND category_id = ?`, f.alice, id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stray outside rows = %d, %v", n, err)
	}
	if got := presetTimes(t, f.db, f.alice, "later", f.manga); !maps.Equal(got, map[model.MangaID]int64{f.manga: 20}) {
		t.Fatalf("later = %v", got)
	}
}

// A rewrite limited to some manga leaves records whose members it lacks.
func TestOverlayPresetMarksSkipsPartlyLoadedWorks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	b := addWorkManga(t, f.db, mustManga(t, f.db, f.manga).SourceID, "/overlay/b")
	work := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{MangaID: b, WorkID: work.ID, Feature: "favorite", Value: "8"}}); err != nil {
		t.Fatal(err)
	}
	// Leave only b in the preset, so a rewrite that sees f.manga alone would
	// think the work unmarked.
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		return setPresetMark(ctx, tx, f.alice, "favorite", []model.MangaID{f.manga}, "")
	}); err != nil {
		t.Fatal(err)
	}
	record := `{"favorite":"8"}`
	meta := map[string]string{workMarkKey(work.ID): record}
	if err := overlayPresetMarks(ctx, f.db.r, f.alice, meta, []model.MangaID{f.manga}); err != nil {
		t.Fatal(err)
	}
	if meta[workMarkKey(work.ID)] != record {
		t.Fatalf("partly loaded record = %s", meta[workMarkKey(work.ID)])
	}
}

// A broken work record does not take its members' legacy marks with it.
func TestMarkPresetsMigrationKeepsMarksOfBrokenRecords(t *testing.T) {
	t.Parallel()
	db := upgradeFrom(t, 38,
		`INSERT INTO users(id,name,role,created_at) VALUES (1,'alice','user',0)`,
		`INSERT INTO source(id,key,kind,name) VALUES (1,'fiction','plugin','Fiction')`,
		`INSERT INTO manga(id,source_id,url,title,created_at) VALUES (1,1,'/one','One',0),(2,1,'/two','Two',0)`,
		`INSERT INTO work(id,user_id,revision) VALUES (5,1,1)`,
		`INSERT INTO work_member(user_id,work_id,manga_id,is_primary) VALUES (1,5,1,1),(1,5,2,0)`,
		`INSERT INTO user_meta(user_id,scope,target_id,key,value) VALUES
			(1,'global',0,'sukimi.work.5','null'),(1,'global',0,'sukimi.favorite.2','300')`,
	)
	if got := presetTimes(t, db, 1, "favorite", 1, 2); !maps.Equal(got, map[model.MangaID]int64{1: 300, 2: 300}) {
		t.Fatalf("favorite after migration = %v", got)
	}
}

func TestMetaFilterMayMatchPresetMarks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		f    MetaFilter
		want bool
	}{
		{MetaFilter{}, true},
		{MetaFilter{Prefix: "sukimi."}, true},
		{MetaFilter{Prefix: "sukimi.later.12"}, true},
		{MetaFilter{Prefix: "sukimi.reader."}, false},
		{MetaFilter{Keys: []string{"sukimi.reader.mode"}}, false},
		{MetaFilter{Keys: []string{"sukimi.reader.mode", "sukimi.work.3"}}, true},
	} {
		if got := tc.f.mayMatchPresetMarks(); got != tc.want {
			t.Errorf("%+v may match = %v, want %v", tc.f, got, tc.want)
		}
	}
}
