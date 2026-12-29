package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestPerfEditWorkLibraryEquivalence(t *testing.T) {
	t.Parallel()

	newEnv := func(t *testing.T) (*DB, model.UserID, model.SourceID, model.Category, model.Category, model.Category, model.Category, model.Category) {
		t.Helper()
		f := newFixture(t)
		db, ctx, u := f.db, t.Context(), f.alice
		catA, err := db.CreateCategory(ctx, u, "CatA")
		if err != nil {
			t.Fatal(err)
		}
		catB, err := db.CreateCategory(ctx, u, "CatB")
		if err != nil {
			t.Fatal(err)
		}
		extCat, err := db.CreateCategory(ctx, u, "ExtCat")
		if err != nil {
			t.Fatal(err)
		}
		allow := true
		extCat, err = db.UpdateCategory(ctx, u, extCat.ID, CategoryPatch{AllowOutsideLibrary: &allow, Revision: &extCat.Revision})
		if err != nil {
			t.Fatal(err)
		}
		// Ensure favorite and later preset categories exist.
		favID, err := db.ensureTestPreset(t, u, "favorite")
		if err != nil {
			t.Fatal(err)
		}
		laterID, err := db.ensureTestPreset(t, u, "later")
		if err != nil {
			t.Fatal(err)
		}
		return db, u, f.source, catA, catB, extCat, model.Category{ID: favID}, model.Category{ID: laterID}
	}

	countRow := func(t *testing.T, db *DB, table string, uid model.UserID, mid model.MangaID, cid model.CategoryID) int {
		t.Helper()
		var n int
		if err := db.r.QueryRowContext(t.Context(), `SELECT count(*) FROM `+table+` WHERE user_id = ? AND manga_id = ? AND category_id = ?`, uid, mid, cid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	hasLinkUndo := func(t *testing.T, db *DB, uid model.UserID, wid model.WorkID) bool {
		t.Helper()
		var exists bool
		if err := db.r.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM user_meta WHERE user_id = ? AND scope = 'global' AND target_id = 0 AND key = ?)`, uid, workLinkKey(wid)).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		return exists
	}

	t.Run("empty_and_invalid_inputs", func(t *testing.T) {
		t.Parallel()
		db, u, src, catA, catB, _, _, _ := newEnv(t)
		ctx := t.Context()
		m1 := addWorkManga(t, db, src, "/empty/1")

		// Empty targets with empty categories -> no-op.
		changed, meta, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{Action: "set"})
		if err != nil || len(changed) != 0 || meta {
			t.Fatalf("empty set = (%v, %v, %v), want (nil, false, nil)", changed, meta, err)
		}
		// Empty targets with valid categories -> no-op.
		changed, meta, err = db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{Action: "set", Categories: []model.CategoryID{catA.ID}})
		if err != nil || len(changed) != 0 || meta {
			t.Fatalf("empty set with cat = (%v, %v, %v), want (nil, false, nil)", changed, meta, err)
		}
		// Empty targets with invalid category -> ErrInvalid.
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{Action: "set", Categories: []model.CategoryID{999999}}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("empty targets with nonexistent cat err = %v, want ErrInvalid", err)
		}
		// Overlapping add and remove -> ErrInvalid.
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{Action: "change", Categories: []model.CategoryID{catA.ID}, Remove: []model.CategoryID{catA.ID}}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("overlap err = %v, want ErrInvalid", err)
		}
		// Bad action / remove with categories / non-change with remove.
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{Action: "bogus"}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("bogus action err = %v, want ErrInvalid", err)
		}
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{Action: "remove", Categories: []model.CategoryID{catA.ID}}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("remove with cats err = %v, want ErrInvalid", err)
		}
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{Action: "set", Remove: []model.CategoryID{catB.ID}}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("set with remove err = %v, want ErrInvalid", err)
		}
		// Invalid target fields.
		for _, bad := range []WorkLibraryTarget{
			{MangaID: 0},
			{MangaID: -1},
			{MangaID: m1, WorkID: 1, Revision: 0},
			{MangaID: m1, WorkID: 0, Revision: 1},
			{MangaID: m1, WorkID: -1, Revision: 0},
		} {
			if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{Action: "add", Targets: []WorkLibraryTarget{bad}}); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("bad target %+v err = %v, want ErrInvalid", bad, err)
			}
		}
	})

	t.Run("single_and_batch_add_set_change_remove_with_presets_and_external", func(t *testing.T) {
		t.Parallel()
		db, u, src, catA, catB, extCat, favCat, laterCat := newEnv(t)
		ctx := t.Context()

		// Singleton s1 (not in library yet), singleton s2 (not in library yet),
		// grouped work w1 = [g1(primary), g2(alt)], grouped work w2 = [g3(primary), g4(alt)].
		s1 := addWorkManga(t, db, src, "/batch/s1")
		s2 := addWorkManga(t, db, src, "/batch/s2")
		g1 := addWorkManga(t, db, src, "/batch/g1")
		g2 := addWorkManga(t, db, src, "/batch/g2")
		g3 := addWorkManga(t, db, src, "/batch/g3")
		g4 := addWorkManga(t, db, src, "/batch/g4")
		w1 := createTestWork(t, db, u, g1, g1, g2)
		w2 := createTestWork(t, db, u, g3, g3, g4)

		// Single-target add with catA (non-preset) -> metaChanged=false.
		changed, meta, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action:     "add",
			Targets:    []WorkLibraryTarget{{MangaID: s1}},
			Categories: []model.CategoryID{catA.ID},
		})
		if err != nil || !slices.Equal(changed, []model.MangaID{s1}) || meta {
			t.Fatalf("single add = (%v, %v, %v), want ([%d], false, nil)", changed, meta, err, s1)
		}
		if countRow(t, db, "category_manga", u, s1, catA.ID) != 1 {
			t.Fatalf("s1 missing catA")
		}

		// Batch add: s1 (already in library + catA -> no-op), s2 (new), w1 (new, g1 primary joins library, g2 stays outside),
		// w2 (new, g3 primary joins library, g4 stays outside), with catA + extCat + favCat.
		changed, meta, err = db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "add",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: s2},
				{MangaID: g2, WorkID: w1.ID, Revision: w1.Revision},
				{MangaID: g3, WorkID: w2.ID, Revision: w2.Revision},
			},
			Categories: []model.CategoryID{catA.ID, extCat.ID, favCat.ID},
		})
		if err != nil || !meta {
			t.Fatalf("batch add = (%v, %v, %v), want metaChanged=true", changed, meta, err)
		}
		wantChanged := []model.MangaID{s1, s2, g1, g2, g3, g4}
		if !slices.Equal(changed, wantChanged) {
			t.Fatalf("batch add changed = %v, want %v", changed, wantChanged)
		}
		// Outside-library alternates g2 and g4 must NOT be in library_entry or category_manga,
		// must NOT get catA (allow_outside_library=0), and MUST get extCat and favCat in category_external_manga.
		for _, alt := range []model.MangaID{g2, g4} {
			if countRow(t, db, "category_manga", u, alt, catA.ID) != 0 || countRow(t, db, "category_manga", u, alt, extCat.ID) != 0 {
				t.Fatalf("alt %d leaked into category_manga", alt)
			}
			if countRow(t, db, "category_external_manga", u, alt, catA.ID) != 0 {
				t.Fatalf("alt %d got non-external catA", alt)
			}
			if countRow(t, db, "category_external_manga", u, alt, extCat.ID) != 1 || countRow(t, db, "category_external_manga", u, alt, favCat.ID) != 1 {
				t.Fatalf("alt %d missing extCat/favCat in category_external_manga", alt)
			}
		}
		// Grouped works had revision bumped and link undo cleared.
		w1After, err := db.Work(ctx, u, w1.ID)
		if err != nil || w1After.Revision != w1.Revision+1 {
			t.Fatalf("w1 revision = %+v, err=%v, want %d", w1After, err, w1.Revision+1)
		}
		w2After, err := db.Work(ctx, u, w2.ID)
		if err != nil || w2After.Revision != w2.Revision+1 {
			t.Fatalf("w2 revision = %+v, err=%v, want %d", w2After, err, w2.Revision+1)
		}
		if hasLinkUndo(t, db, u, w1.ID) || hasLinkUndo(t, db, u, w2.ID) {
			t.Fatalf("link undo was not cleared for dirty works")
		}

		// Idempotent re-add with STALE revision on w1: touches nothing, must succeed with changed=nil, metaChanged=false, no revision bump.
		changed, meta, err = db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "add",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: g1, WorkID: w1.ID, Revision: w1.Revision}, // stale!
			},
			Categories: []model.CategoryID{catA.ID, favCat.ID},
		})
		if err != nil || len(changed) != 0 || meta {
			t.Fatalf("idempotent stale add = (%v, %v, %v), want (nil, false, nil)", changed, meta, err)
		}
		w1Check, _ := db.Work(ctx, u, w1.ID)
		if w1Check.Revision != w1After.Revision {
			t.Fatalf("idempotent stale add bumped revision: %d -> %d", w1After.Revision, w1Check.Revision)
		}

		// Batch change: add catB + laterCat, remove catA + favCat (with duplicate targets for w1).
		changed, meta, err = db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "change",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: g1, WorkID: w1After.ID, Revision: w1After.Revision},
				{MangaID: g2, WorkID: w1After.ID, Revision: w1After.Revision}, // duplicate member, same rev
				{MangaID: g3, WorkID: w2After.ID, Revision: w2After.Revision},
			},
			Categories: []model.CategoryID{catB.ID, laterCat.ID},
			Remove:     []model.CategoryID{catA.ID, favCat.ID},
		})
		if err != nil || !meta {
			t.Fatalf("batch change = (%v, %v, %v), want metaChanged=true", changed, meta, err)
		}
		if !slices.Equal(changed, []model.MangaID{s1, g1, g2, g3, g4}) {
			t.Fatalf("batch change changed = %v", changed)
		}
		if countRow(t, db, "category_manga", u, s1, catA.ID) != 0 || countRow(t, db, "category_manga", u, s1, favCat.ID) != 0 {
			t.Fatalf("s1 still has removed categories")
		}
		if countRow(t, db, "category_manga", u, s1, catB.ID) != 1 || countRow(t, db, "category_manga", u, s1, laterCat.ID) != 1 {
			t.Fatalf("s1 missing added categories")
		}
		if countRow(t, db, "category_external_manga", u, g2, favCat.ID) != 0 || countRow(t, db, "category_external_manga", u, g2, laterCat.ID) != 1 {
			t.Fatalf("g2 external preset categories wrong")
		}

		// Batch set to [catA] (removes catB, extCat, laterCat -> metaChanged=true because laterCat removed).
		w1After, _ = db.Work(ctx, u, w1.ID)
		w2After, _ = db.Work(ctx, u, w2.ID)
		changed, meta, err = db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "set",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: g1, WorkID: w1After.ID, Revision: w1After.Revision},
			},
			Categories: []model.CategoryID{catA.ID},
		})
		if err != nil || !meta || !slices.Equal(changed, []model.MangaID{s1, g1, g2}) {
			t.Fatalf("batch set = (%v, %v, %v)", changed, meta, err)
		}
		if countRow(t, db, "category_external_manga", u, g2, laterCat.ID) != 0 || countRow(t, db, "category_external_manga", u, g2, extCat.ID) != 0 {
			t.Fatalf("g2 external categories not cleared by set")
		}

		// Batch set to [catB] (no presets involved -> metaChanged=false).
		w1After, _ = db.Work(ctx, u, w1.ID)
		changed, meta, err = db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "set",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: g1, WorkID: w1After.ID, Revision: w1After.Revision},
			},
			Categories: []model.CategoryID{catB.ID},
		})
		if err != nil || meta || !slices.Equal(changed, []model.MangaID{s1, g1, g2}) {
			t.Fatalf("batch set non-preset = (%v, %v, %v), want metaChanged=false", changed, meta, err)
		}

		// Batch remove: s1 and w1 removed from library (metaChanged must be false for remove).
		w1After, _ = db.Work(ctx, u, w1.ID)
		changed, meta, err = db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "remove",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: g1, WorkID: w1After.ID, Revision: w1After.Revision},
			},
		})
		if err != nil || meta || !slices.Equal(changed, []model.MangaID{s1, g1, g2}) {
			t.Fatalf("batch remove = (%v, %v, %v), want metaChanged=false", changed, meta, err)
		}
		// Idempotent remove of already-removed targets with stale revision -> no-op.
		changed, meta, err = db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "remove",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: g1, WorkID: w1After.ID, Revision: w1After.Revision}, // stale!
			},
		})
		if err != nil || len(changed) != 0 || meta {
			t.Fatalf("idempotent remove = (%v, %v, %v), want (nil, false, nil)", changed, meta, err)
		}
	})

	t.Run("conflict_and_atomic_rollback", func(t *testing.T) {
		t.Parallel()
		db, u, src, catA, catB, _, _, _ := newEnv(t)
		ctx := t.Context()

		s1 := addWorkManga(t, db, src, "/rb/s1")
		g1 := addWorkManga(t, db, src, "/rb/g1")
		g2 := addWorkManga(t, db, src, "/rb/g2")
		notInLib := addWorkManga(t, db, src, "/rb/notinlib")
		w := createTestWork(t, db, u, g1, g1, g2)
		if err := db.AddToLibrary(ctx, u, s1); err != nil {
			t.Fatal(err)
		}
		if err := db.AddToLibrary(ctx, u, g1); err != nil {
			t.Fatal(err)
		}
		// Bump w's revision to 2.
		if _, err := db.EditWorkLibrary(ctx, u, WorkLibraryEdit{
			Action:     "set",
			Targets:    []WorkLibraryTarget{{MangaID: g1, WorkID: w.ID, Revision: w.Revision}},
			Categories: []model.CategoryID{catA.ID},
		}); err != nil {
			t.Fatal(err)
		}
		// Now w.Revision is 2, client sends stale Revision=1 along with singleton s1.
		// Entire transaction must roll back so s1 does NOT get catB.
		changed, meta, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "set",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: g1, WorkID: w.ID, Revision: 1}, // stale and divergent!
			},
			Categories: []model.CategoryID{catB.ID},
		})
		if !errors.Is(err, model.ErrConflict) || len(changed) != 0 || meta {
			t.Fatalf("stale batch = (%v, %v, %v), want ErrConflict", changed, meta, err)
		}
		if countRow(t, db, "category_manga", u, s1, catB.ID) != 0 {
			t.Fatalf("singleton s1 change was not rolled back on batch conflict")
		}
		if countRow(t, db, "category_manga", u, g1, catA.ID) != 1 || countRow(t, db, "category_manga", u, g1, catB.ID) != 0 {
			t.Fatalf("work g1 change was not rolled back on batch conflict")
		}

		// Duplicate targets with conflicting revision/workID -> ErrConflict.
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "set",
			Targets: []WorkLibraryTarget{
				{MangaID: g1, WorkID: w.ID, Revision: 2},
				{MangaID: g2, WorkID: w.ID, Revision: 1},
			},
			Categories: []model.CategoryID{catB.ID},
		}); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("duplicate target conflicting rev err = %v, want ErrConflict", err)
		}

		// Target revision > current revision -> ErrConflict.
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action:     "set",
			Targets:    []WorkLibraryTarget{{MangaID: g1, WorkID: w.ID, Revision: 99}},
			Categories: []model.CategoryID{catA.ID},
		}); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("future revision err = %v, want ErrConflict", err)
		}

		// Wrong workID -> ErrConflict.
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action:     "set",
			Targets:    []WorkLibraryTarget{{MangaID: g1, WorkID: 0, Revision: 0}},
			Categories: []model.CategoryID{catA.ID},
		}); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("wrong workID err = %v, want ErrConflict", err)
		}

		// Not in library on "set" -> ErrNotFound (and rolls back earlier s1).
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "set",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: notInLib},
			},
			Categories: []model.CategoryID{catB.ID},
		}); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("not in library set err = %v, want ErrNotFound", err)
		}
		if countRow(t, db, "category_manga", u, s1, catB.ID) != 0 {
			t.Fatalf("singleton s1 change was not rolled back on ErrNotFound")
		}

		// Not in library on "set" with stale work revision -> ErrConflict.
		g3 := addWorkManga(t, db, src, "/rb/g3")
		g4 := addWorkManga(t, db, src, "/rb/g4")
		wOut := createTestWork(t, db, u, g3, g3, g4)
		// SaveWork to bump wOut revision to 2 while keeping it out of library.
		if _, _, err := db.SaveWork(ctx, u, wOut.ID, wOut.Revision, g4, []model.MangaID{g3, g4}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "set",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: g3, WorkID: wOut.ID, Revision: 1}, // stale + not in library
			},
			Categories: []model.CategoryID{catB.ID},
		}); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("not in library with stale rev err = %v, want ErrConflict", err)
		}
		if countRow(t, db, "category_manga", u, s1, catB.ID) != 0 {
			t.Fatalf("singleton s1 change was not rolled back on stale not-in-library conflict")
		}
	})

	t.Run("additional_edge_cases", func(t *testing.T) {
		t.Parallel()
		db, u, src, catA, _, extCat, favCat, _ := newEnv(t)
		ctx := t.Context()

		// 1. Batch "add" with nonexistent manga rolls back earlier valid additions.
		s1 := addWorkManga(t, db, src, "/edge/s1")
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "add",
			Targets: []WorkLibraryTarget{
				{MangaID: s1},
				{MangaID: 99999999},
			},
			Categories: []model.CategoryID{catA.ID},
		}); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("batch add nonexistent manga err = %v, want ErrNotFound", err)
		}
		var inLib int
		if err := db.r.QueryRowContext(ctx, `SELECT count(*) FROM library_entry WHERE user_id = ? AND manga_id = ?`, u, s1).Scan(&inLib); err != nil || inLib != 0 {
			t.Fatalf("s1 leaked into library_entry after FK rollback: count=%d err=%v", inLib, err)
		}

		// 2. Grouped work where alternate (g2) is in library and primary (g1) is outside library.
		// "add" must NOT insert g1 into library_entry, must add catA+extCat to g2 in category_manga,
		// and only extCat to g1 in category_external_manga.
		g1 := addWorkManga(t, db, src, "/edge/g1")
		g2 := addWorkManga(t, db, src, "/edge/g2")
		if err := db.AddToLibrary(ctx, u, g2); err != nil {
			t.Fatal(err)
		}
		w1 := createTestWork(t, db, u, g1, g1, g2)
		// Also create a second work w2 that is already in catA+extCat (will be clean in the batch).
		g3 := addWorkManga(t, db, src, "/edge/g3")
		g4 := addWorkManga(t, db, src, "/edge/g4")
		if err := db.AddToLibrary(ctx, u, g3); err != nil {
			t.Fatal(err)
		}
		if err := db.SetMangaCategories(ctx, u, g3, []model.CategoryID{catA.ID, extCat.ID}); err != nil {
			t.Fatal(err)
		}
		// Put g4 in extCat externally before linking w2 so adding catA+extCat to w2 is a complete no-op.
		if err := db.AddToLibrary(ctx, u, g4); err != nil {
			t.Fatal(err)
		}
		if err := db.SetMangaCategories(ctx, u, g4, []model.CategoryID{extCat.ID}); err != nil {
			t.Fatal(err)
		}
		if err := db.RemoveFromLibrary(ctx, u, g4); err != nil {
			t.Fatal(err)
		}
		w2 := createTestWork(t, db, u, g3, g3, g4)

		// Duplicate category IDs in edit.Categories should be deduplicated cleanly.
		changed, meta, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "add",
			Targets: []WorkLibraryTarget{
				{MangaID: g1, WorkID: w1.ID, Revision: w1.Revision},
				{MangaID: g3, WorkID: w2.ID, Revision: w2.Revision},
			},
			Categories: []model.CategoryID{catA.ID, catA.ID, extCat.ID},
		})
		if err != nil || meta || !slices.Equal(changed, []model.MangaID{g1, g2}) {
			t.Fatalf("mixed dirty/clean add = (%v, %v, %v), want ([%d %d], false, nil)", changed, meta, err, g1, g2)
		}
		if err := db.r.QueryRowContext(ctx, `SELECT count(*) FROM library_entry WHERE user_id = ? AND manga_id = ?`, u, g1).Scan(&inLib); err != nil || inLib != 0 {
			t.Fatalf("g1 unexpectedly added to library_entry: count=%d err=%v", inLib, err)
		}
		if countRow(t, db, "category_manga", u, g2, catA.ID) != 1 || countRow(t, db, "category_manga", u, g2, extCat.ID) != 1 {
			t.Fatalf("g2 missing expected categories in category_manga")
		}
		if countRow(t, db, "category_external_manga", u, g1, extCat.ID) != 1 || countRow(t, db, "category_external_manga", u, g1, catA.ID) != 0 {
			t.Fatalf("g1 external categories mismatch")
		}
		// w1 bumped + link undo cleared; w2 untouched + link undo preserved.
		w1After, _ := db.Work(ctx, u, w1.ID)
		w2After, _ := db.Work(ctx, u, w2.ID)
		if w1After.Revision != w1.Revision+1 || hasLinkUndo(t, db, u, w1.ID) {
			t.Fatalf("dirty w1 revision/undo wrong: %+v undo=%v", w1After, hasLinkUndo(t, db, u, w1.ID))
		}
		if w2After.Revision != w2.Revision || !hasLinkUndo(t, db, u, w2.ID) {
			t.Fatalf("clean w2 revision/undo unexpectedly modified: %+v undo=%v", w2After, hasLinkUndo(t, db, u, w2.ID))
		}

		// 3. Batch "set" with empty Categories clears all categories including preset and reports metaChanged=true.
		if _, _, err := db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action:     "add",
			Targets:    []WorkLibraryTarget{{MangaID: g1, WorkID: w1After.ID, Revision: w1After.Revision}},
			Categories: []model.CategoryID{favCat.ID},
		}); err != nil {
			t.Fatal(err)
		}
		w1After, _ = db.Work(ctx, u, w1.ID)
		changed, meta, err = db.EditWorkLibraryWithMeta(ctx, u, WorkLibraryEdit{
			Action: "set",
			Targets: []WorkLibraryTarget{
				{MangaID: g1, WorkID: w1After.ID, Revision: w1After.Revision},
				{MangaID: g3, WorkID: w2After.ID, Revision: w2After.Revision},
			},
			Categories: nil,
		})
		if err != nil || !meta || !slices.Equal(changed, []model.MangaID{g1, g2, g3, g4}) {
			t.Fatalf("empty set clear = (%v, %v, %v)", changed, meta, err)
		}
		if countRow(t, db, "category_manga", u, g2, favCat.ID) != 0 || countRow(t, db, "category_external_manga", u, g1, favCat.ID) != 0 || countRow(t, db, "category_external_manga", u, g1, extCat.ID) != 0 {
			t.Fatalf("empty set did not clear all categories")
		}
	})
}

func (db *DB) ensureTestPreset(t *testing.T, uid model.UserID, key string) (model.CategoryID, error) {
	t.Helper()
	var id model.CategoryID
	err := db.tx(t.Context(), func(tx *sql.Tx) error {
		var err error
		id, err = ensureMarkPreset(t.Context(), tx, uid, key)
		return err
	})
	return id, err
}

func BenchmarkEditWorkLibraryBeforeAfter(b *testing.B) {
	for _, n := range []int{0, 1, 100, 1000} {
		b.Run(fmt.Sprintf("targets=%d", n), func(b *testing.B) {
			ctx := b.Context()
			db, err := Open(ctx, b.TempDir()+"/bench.db")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = db.Close() })
			u, err := db.CreateUser(ctx, "bench", model.RoleAdmin, "")
			if err != nil {
				b.Fatal(err)
			}
			src, err := db.UpsertSource(ctx, model.Source{Key: "fake", Kind: model.SourcePlugin, Name: "Fake", Lang: "en"})
			if err != nil {
				b.Fatal(err)
			}
			catA, err := db.CreateCategory(ctx, u.ID, "CatA")
			if err != nil {
				b.Fatal(err)
			}
			catB, err := db.CreateCategory(ctx, u.ID, "CatB")
			if err != nil {
				b.Fatal(err)
			}
			targets := make([]WorkLibraryTarget, n)
			if n > 0 {
				infos := make([]model.MangaInfo, n)
				for i := range n {
					infos[i] = model.MangaInfo{URL: fmt.Sprintf("/m/%d", i), Title: fmt.Sprintf("M%d", i)}
				}
				ms, err := db.AddBrowsedManga(ctx, src, infos)
				if err != nil {
					b.Fatal(err)
				}
				for i, m := range ms {
					if err := db.AddToLibrary(ctx, u.ID, m.ID); err != nil {
						b.Fatal(err)
					}
					targets[i] = WorkLibraryTarget{MangaID: m.ID}
				}
			}
			cats := [][]model.CategoryID{{catA.ID}, {catB.ID}}
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				if _, _, err := db.EditWorkLibraryWithMeta(ctx, u.ID, WorkLibraryEdit{
					Action:     "set",
					Targets:    targets,
					Categories: cats[i%2],
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
