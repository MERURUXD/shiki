package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func initialNSFWShelf(t *testing.T, db *DB, uid model.UserID) Shelf {
	t.Helper()
	all, err := db.Shelves(t.Context(), uid)
	if err != nil || len(all) != 1 {
		t.Fatalf("user %d shelves = %+v, %v", uid, all, err)
	}
	s := all[0].Shelf
	if s.System != "nsfw" || s.Name != "NSFW" || s.Position != 0 || s.Match != "all" || !slices.Equal(s.Rules, []ShelfRule{{Field: "nsfw", Op: "is"}}) || s.BackgroundBlock() != "" {
		t.Fatalf("initial shelf = %+v", s)
	}
	if !s.Policy["blurCovers"] || !s.Policy["hideFromHome"] {
		t.Fatalf("initial policy = %v", s.Policy)
	}
	return s
}

func TestNSFWShelfMigration(t *testing.T) {
	t.Parallel()
	db := upgradeFrom(t, 40, `INSERT INTO users(id,name,role,created_at) VALUES (1,'alice','user',0),(2,'bob','user',0)`)
	u, err := db.CreateUser(t.Context(), "carol", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, uid := range []model.UserID{1, 2, u.ID} {
		initialNSFWShelf(t, db, uid)
	}
}

func TestNSFWShelfPolicyMigration(t *testing.T) {
	t.Parallel()
	db := upgradeFrom(t, 41, `INSERT INTO users(id,name,role,created_at) VALUES (1,'alice','user',0)`)
	u, err := db.CreateUser(t.Context(), "bob", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	want := model.ShelfPolicy{BlurCovers: true, HideFromHome: true}
	for _, uid := range []model.UserID{1, u.ID} {
		s := initialNSFWShelf(t, db, uid)
		var raw []byte
		if err := db.r.QueryRowContext(t.Context(), "SELECT policy FROM smart_shelf WHERE id = ?", s.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var got model.ShelfPolicy
		if err := json.Unmarshal(raw, &got); err != nil || got != want {
			t.Fatalf("user %d policy = %s, %v, want %+v", uid, raw, err, want)
		}
	}
}

func TestNSFWShelfDefinition(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	s := initialNSFWShelf(t, f.db, f.alice)
	s.Name, s.Position = "Private", 3
	s.Policy = map[string]bool{"blurCovers": true}
	saved, err := f.db.SaveShelf(ctx, f.alice, s)
	if err != nil || saved.Revision != s.Revision+1 {
		t.Fatalf("rename = %+v, %v", saved, err)
	}
	got := shelfResult(t, f.db, f.alice, s.ID)
	if got.Name != s.Name || got.Position != 3 || got.System != "nsfw" || !maps.Equal(got.Policy, saved.Policy) || !got.Policy["blurCovers"] || got.Policy["hideFromHome"] {
		t.Fatal(got)
	}
	match, rules, create := saved, saved, saved
	match.Match = "any"
	rules.Rules = []ShelfRule{{Field: "nsfw", Op: "isNot"}}
	create.ID, create.Revision = 0, 0
	for _, bad := range []Shelf{match, rules, create} {
		if _, err := f.db.SaveShelf(ctx, f.alice, bad); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("save %+v: %v", bad, err)
		}
	}
	if err := f.db.DeleteShelf(ctx, f.alice, s.ID, saved.Revision); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("delete: %v", err)
	}
}

func TestNSFWRule(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, rating, manual, category, source string
		work, want                             bool
	}{
		{"manual", "safe", "1", "", "", false, true},
		{"allowed", "adult", "0", "1", "", false, false},
		{"category", "safe", "", "1", "0", false, true},
		{"adult", "adult", "", "", "", false, true},
		{"allowed source", "adult", "", "", "0", false, false},
		{"marked source", "safe", "", "", "1", false, true},
		{"second source", "adult", "", "", "", true, true},
		{"invalid keys", "safe", "bad", "0", "bad", false, false},
		{"invalid override", "adult", "bad", "0", "bad", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			s := initialNSFWShelf(t, f.db, f.alice)
			key := "fake"
			if tc.work {
				key = "second"
			}
			src, err := f.db.UpsertSource(ctx, model.Source{Key: key, Kind: model.SourcePlugin, Name: "Test", ContentRating: tc.rating})
			if err != nil {
				t.Fatal(err)
			}
			if tc.work {
				b := addWorkManga(t, f.db, src, "/second")
				createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
			}
			cat, err := f.db.CreateCategory(ctx, f.alice, "Test")
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
				t.Fatal(err)
			}
			meta := map[model.MetaKey]string{}
			add := func(kind string, id int64, value string) {
				prefix := "sukimi.nsfw." + kind + "."
				meta[model.MetaKey{Scope: model.MetaGlobal, Key: fmt.Sprintf("%s0%d", prefix, id)}] = "1"
				if value != "" {
					meta[model.MetaKey{Scope: model.MetaGlobal, Key: fmt.Sprintf("%s%d", prefix, id)}] = value
				}
			}
			add("m", int64(f.manga), tc.manual)
			add("c", int64(cat.ID), tc.category)
			add("s", int64(src), tc.source)
			if err := f.db.SetMeta(ctx, f.alice, meta); err != nil {
				t.Fatal(err)
			}
			inverse, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Safe", Match: "all", Rules: []ShelfRule{{Field: "nsfw", Op: "isNot"}}})
			if err != nil {
				t.Fatal(err)
			}
			for id, want := range map[int64]bool{s.ID: tc.want, inverse.ID: !tc.want} {
				r := shelfResult(t, f.db, f.alice, id)
				if len(r.Unknown) != 0 || slices.Contains(r.Matched, f.manga) != want {
					t.Fatalf("want match %v, got %+v", want, r)
				}
				if id == s.ID && (slices.Contains(r.Included, f.manga) != (tc.manual == "1") || slices.Contains(r.Excluded, f.manga) != (tc.manual == "0")) {
					t.Fatal(r)
				}
			}
			plan, err := f.db.DownloadWork(ctx, f.alice, f.manga, s.ID)
			if err != nil || plan.ShelfMatch != tc.want {
				t.Fatalf("download match = %v, %v", plan.ShelfMatch, err)
			}
		})
	}
}

func TestNSFWShelfOverrides(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	s := initialNSFWShelf(t, f.db, f.alice)
	a := addWorkManga(t, f.db, f.source, "/a")
	b := addWorkManga(t, f.db, f.source, "/b")
	if err := f.db.AddToLibrary(ctx, f.alice, a); err != nil {
		t.Fatal(err)
	}
	w := createTestWork(t, f.db, f.alice, a, a, b)
	for _, tc := range []struct{ mode, value string }{{ShelfInclude, "1"}, {ShelfExclude, "0"}, {"", ""}} {
		if err := f.db.SetShelfOverrides(ctx, f.alice, s.ID, []model.MangaID{f.manga, b, a, 999999}, tc.mode); err != nil {
			t.Fatal(err)
		}
		meta, err := storedGlobalMarks(ctx, f.db.r, f.alice)
		if err != nil {
			t.Fatal(err)
		}
		marks, err := decodeWorkMarks(meta[workMarkKey(w.ID)])
		if err != nil {
			t.Fatal(err)
		}
		v, ok := meta[legacyWorkMarkKey("nsfw", f.manga)]
		workValue, explicit := marks["nsfw"]
		if ok != (tc.value != "") || v != tc.value || !explicit || workValue != tc.value {
			t.Fatalf("%q: singleton %q, work %+v", tc.mode, v, marks)
		}
		for _, id := range []model.MangaID{a, b, 999999} {
			if _, ok := meta[legacyWorkMarkKey("nsfw", id)]; ok {
				t.Fatalf("unexpected mark for %d", id)
			}
		}
		var count int
		if err := f.db.r.QueryRowContext(ctx, "SELECT count(*) FROM smart_shelf_override").Scan(&count); err != nil || count != 0 {
			t.Fatalf("override rows = %d, %v", count, err)
		}
		if _, err := f.db.w.ExecContext(ctx, `INSERT INTO smart_shelf_override (user_id, shelf_id, manga_id, mode, added_at)
			VALUES (?, ?, ?, 'include', 0)`, f.alice, s.ID, f.manga); err == nil {
			t.Fatal("stored an override row on the system shelf")
		}
		r := shelfResult(t, f.db, f.alice, s.ID)
		var included, excluded []model.MangaID
		if tc.mode == ShelfInclude {
			included = []model.MangaID{f.manga, a}
		}
		if tc.mode == ShelfExclude {
			excluded = []model.MangaID{f.manga, a}
		}
		if !slices.Equal(r.Included, included) || !slices.Equal(r.Excluded, excluded) || !slices.Equal(r.Matched, included) {
			t.Fatalf("%q: %+v", tc.mode, r)
		}
	}
}

func TestNSFWShelfAfterWorkLinkAndCatalogMerge(t *testing.T) {
	t.Parallel()
	t.Run("SaveWork preserves work allow when appending unmarked safe source member", func(t *testing.T) {
		f := newFixture(t)
		ctx := t.Context()
		nsfwShelf := initialNSFWShelf(t, f.db, f.alice)
		safeShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
			Name:  "Safe",
			Match: "all",
			Rules: []ShelfRule{{Field: "nsfw", Op: "isNot"}},
		})
		if err != nil {
			t.Fatal(err)
		}

		safeSrc := mustManga(t, f.db, f.manga).SourceID
		adultSrc, err := f.db.UpsertSource(ctx, model.Source{
			Key:           "adult-plugin",
			Kind:          model.SourcePlugin,
			Name:          "Adult Source",
			ContentRating: "adult",
		})
		if err != nil {
			t.Fatal(err)
		}

		a := addWorkManga(t, f.db, adultSrc, "/adult/a")
		b := addWorkManga(t, f.db, adultSrc, "/adult/b")
		if err := f.db.AddToLibrary(ctx, f.alice, a); err != nil {
			t.Fatal(err)
		}
		c := addWorkManga(t, f.db, safeSrc, "/safe/c")
		w := createTestWork(t, f.db, f.alice, a, a, b)
		if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{
			MangaID: a,
			WorkID:  w.ID,
			Feature: "nsfw",
			Value:   "0",
		}}); err != nil {
			t.Fatal(err)
		}

		if _, _, err := f.db.SaveWork(ctx, f.alice, w.ID, w.Revision, a, []model.MangaID{a, b, c}); err != nil {
			t.Fatal(err)
		}

		nsfwRes := shelfResult(t, f.db, f.alice, nsfwShelf.ID)
		if slices.Contains(nsfwRes.Matched, a) || !slices.Contains(nsfwRes.Excluded, a) {
			t.Fatalf("NSFW shelf = %+v; want matched=false, excluded=true for %d", nsfwRes, a)
		}
		safeRes := shelfResult(t, f.db, f.alice, safeShelf.ID)
		if !slices.Contains(safeRes.Matched, a) {
			t.Fatalf("inverse nsfw isNot shelf = %+v; want matched=true for %d", safeRes, a)
		}
		plan, err := f.db.DownloadWork(ctx, f.alice, a, nsfwShelf.ID)
		if err != nil || plan.ShelfMatch {
			t.Fatalf("DownloadWork.ShelfMatch = %v, %v; want false", plan.ShelfMatch, err)
		}
	})

	t.Run("mergeManga folds hidden manga into allowed work", func(t *testing.T) {
		f := newFixture(t)
		ctx := t.Context()
		nsfwShelf := initialNSFWShelf(t, f.db, f.alice)
		safeShelf, err := f.db.SaveShelf(ctx, f.alice, Shelf{
			Name:  "Safe",
			Match: "all",
			Rules: []ShelfRule{{Field: "nsfw", Op: "isNot"}},
		})
		if err != nil {
			t.Fatal(err)
		}

		install := func(version string, aliases []int64) {
			t.Helper()
			if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-shelf", Version: version},
				[]PluginSource{{Key: "plugin-shelf", Name: "Plugin Shelf", MihonIDs: aliases}}); err != nil {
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
			if s.Key == "plugin-shelf" {
				native = s.ID
			}
		}
		to := addWorkManga(t, f.db, native, "/merge-shelf")
		_, from, _ := importForeign(t, f, 99, "/merge-shelf")
		if err := f.db.AddToLibrary(ctx, f.alice, to); err != nil {
			t.Fatal(err)
		}
		other := addWorkManga(t, f.db, native, "/merge-shelf-other")
		w := createTestWork(t, f.db, f.alice, to, to, other)
		if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{
			MangaID: to,
			WorkID:  w.ID,
			Feature: "nsfw",
			Value:   "0",
		}}); err != nil {
			t.Fatal(err)
		}
		key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", from)}
		if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "1"}); err != nil {
			t.Fatal(err)
		}

		install("1.1.0", []int64{99})

		nsfwRes := shelfResult(t, f.db, f.alice, nsfwShelf.ID)
		if !slices.Contains(nsfwRes.Matched, to) || !slices.Contains(nsfwRes.Included, to) || slices.Contains(nsfwRes.Excluded, to) {
			t.Fatalf("NSFW shelf = %+v; want matched=true, included=true, excluded=false for %d", nsfwRes, to)
		}
		safeRes := shelfResult(t, f.db, f.alice, safeShelf.ID)
		if slices.Contains(safeRes.Matched, to) {
			t.Fatalf("inverse nsfw isNot shelf = %+v; want matched=false for %d", safeRes, to)
		}
		plan, err := f.db.DownloadWork(ctx, f.alice, to, nsfwShelf.ID)
		if err != nil || !plan.ShelfMatch {
			t.Fatalf("DownloadWork.ShelfMatch = %v, %v; want true", plan.ShelfMatch, err)
		}
	})
}
