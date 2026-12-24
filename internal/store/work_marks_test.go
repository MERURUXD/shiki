package store

import (
	"database/sql"
	"errors"
	"maps"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestLegacyWorkMarksLifecycle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	a := f.manga
	source := mustManga(t, f.db, a).SourceID
	b := addWorkManga(t, f.db, source, "/work-marks/b")
	c := addWorkManga(t, f.db, source, "/work-marks/c")
	meta := func(uid model.UserID, id model.MangaID, feature, value string) {
		t.Helper()
		key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey(feature, id)}
		if err := f.db.SetMeta(ctx, uid, map[model.MetaKey]string{key: value}); err != nil {
			t.Fatal(err)
		}
	}
	meta(f.alice, a, "favorite", "20")
	meta(f.alice, a, "nsfw", "1")
	meta(f.alice, b, "nsfw", "0")
	meta(f.alice, b, "tags", `{"add":["Mystery"]}`)
	meta(f.alice, c, "favorite", "90")
	meta(f.bob, a, "favorite", "75")
	work := createTestWork(t, f.db, f.alice, a, a, b)
	// A database created by API level 7 has no work record.
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		return deleteGlobalMark(ctx, tx, f.alice, workMarkKey(work.ID))
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := func(want workMarkValues) {
		t.Helper()
		for range 2 {
			groups, _, err := f.db.WorkMarks(ctx, f.alice)
			if err != nil || len(groups) != 1 || groups[0].ID != work.ID || !maps.Equal(groups[0].Values, want) {
				t.Fatalf("work mark snapshot = %+v, %v; want %v", groups, err, want)
			}
		}
	}
	want := workMarkValues{"favorite": "20", "nsfw": "1", "tags": `{"add":["Mystery"],"hide":[]}`}
	snapshot(want)
	edits := []WorkMarkEdit{{MangaID: b, WorkID: work.ID, Feature: "favorite", Previous: "20"}}
	if changed, err := f.db.SetWorkMarks(ctx, f.alice, edits); err != nil || !changed {
		t.Fatalf("clear from secondary = %v, %v", changed, err)
	}
	if changed, err := f.db.SetWorkMarks(ctx, f.alice, edits); err != nil || changed {
		t.Fatalf("retry clear = %v, %v", changed, err)
	}
	want["favorite"] = ""
	snapshot(want)
	// A legacy client writing at a member's ID marks that member, and with it
	// the work.
	meta(f.alice, a, "favorite", "1000")
	got, _, err := f.db.SaveWork(ctx, f.alice, work.ID, work.Revision, b, []model.MangaID{a, b, c})
	if err != nil {
		t.Fatal(err)
	}
	want["favorite"] = "1000"
	snapshot(want)
	partial := []WorkMarkEdit{
		{MangaID: c, WorkID: work.ID, Feature: "later", Value: "100"},
		{MangaID: a, Feature: "favorite", Value: "1"},
	}
	if changed, err := f.db.SetWorkMarks(ctx, f.alice, partial); changed || !errors.Is(err, model.ErrConflict) {
		t.Fatalf("partial stale reassignment = %v, %v", changed, err)
	}
	snapshot(want)
	single, _, err := f.db.SaveWork(ctx, f.alice, work.ID, got.Revision, b, []model.MangaID{b})
	if err != nil {
		t.Fatal(err)
	}
	snapshot(want)
	if _, err := f.db.DeleteWork(ctx, f.alice, work.ID, single.Revision); err != nil {
		t.Fatal(err)
	}
	groups, legacy, err := f.db.WorkMarks(ctx, f.alice)
	if err != nil || len(groups) != 0 {
		t.Fatalf("dissolved work = %+v, %v", groups, err)
	}
	for _, id := range []model.MangaID{a, b, c} {
		if legacy[legacyWorkMarkKey("favorite", id)] != "1000" || legacy[legacyWorkMarkKey("nsfw", id)] != "1" {
			t.Fatalf("detached manga %d inherited the wrong marks: %+v", id, legacy)
		}
	}
	groups, legacy, err = f.db.WorkMarks(ctx, f.bob)
	if err != nil || len(groups) != 0 || legacy[legacyWorkMarkKey("favorite", a)] != "75" {
		t.Fatalf("other account = %+v, %+v, %v", groups, legacy, err)
	}
	legacyEntries, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal, Prefix: WorkMarkPrefix})
	if err != nil || len(legacyEntries) != 0 {
		t.Fatalf("orphan work records = %+v, %v", legacyEntries, err)
	}
}

// A cleared work merged with a marked one is marked: the mark is
// membership, and the other work's members keep theirs.
func TestMergeWorksUnitesPresetMarks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	source := mustManga(t, f.db, f.manga).SourceID
	b := addWorkManga(t, f.db, source, "/merge-marks/b")
	c := addWorkManga(t, f.db, source, "/merge-marks/c")
	d := addWorkManga(t, f.db, source, "/merge-marks/d")
	target := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
	other := createTestWork(t, f.db, f.alice, c, c, d)
	edits := []WorkMarkEdit{
		{MangaID: f.manga, WorkID: target.ID, Feature: "favorite"},
		{MangaID: c, WorkID: other.ID, Feature: "favorite", Value: "12"},
		{MangaID: d, WorkID: other.ID, Feature: "later", Value: "34"},
	}
	if _, err := f.db.SetWorkMarks(ctx, f.alice, edits); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.MergeWorks(ctx, f.alice, target.ID, target.Revision, other.ID, other.Revision+1); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale merge returned %v", err)
	}
	got, err := f.db.MergeWorks(ctx, f.alice, target.ID, target.Revision, other.ID, other.Revision)
	if err != nil || got.ID != target.ID || len(got.MangaIDs) != 4 {
		t.Fatalf("merged = %+v, %v", got, err)
	}
	groups, _, err := f.db.WorkMarks(ctx, f.alice)
	if err != nil || len(groups) != 1 || !maps.Equal(groups[0].Values, workMarkValues{"favorite": "12", "later": "34"}) {
		t.Fatalf("merged marks = %+v, %v", groups, err)
	}
	if _, err := f.db.SetWorkMarks(ctx, f.alice, edits[1:2]); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("write to the old work returned %v", err)
	}
	if err := f.db.UndoWorkLink(ctx, f.alice, got.ID, got.Revision); err != nil {
		t.Fatal(err)
	}
	groups, _, err = f.db.WorkMarks(ctx, f.alice)
	if err != nil || len(groups) != 2 || groups[1].ID != other.ID ||
		!maps.Equal(groups[0].Values, workMarkValues{"favorite": ""}) ||
		!maps.Equal(groups[1].Values, workMarkValues{"favorite": "12", "later": "34"}) {
		t.Fatalf("undone merge = %+v, %v", groups, err)
	}
}

func TestSaveWorkInheritsAddedMemberHide(t *testing.T) {
	t.Parallel()
	for _, explicit := range []string{"0", ""} {
		t.Run("nsfw="+explicit, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			source := mustManga(t, f.db, f.manga).SourceID
			b := addWorkManga(t, f.db, source, "/inherit/b")
			c := addWorkManga(t, f.db, source, "/inherit/c")
			w := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
			if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{MangaID: f.manga, WorkID: w.ID, Feature: "nsfw", Value: explicit}}); err != nil {
				t.Fatal(err)
			}
			key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", c)}
			if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "1"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.db.SaveWork(ctx, f.alice, w.ID, w.Revision, f.manga, []model.MangaID{f.manga, b, c}); err != nil {
				t.Fatal(err)
			}
			groups, _, err := f.db.WorkMarks(ctx, f.alice)
			if err != nil || len(groups) != 1 || groups[0].Values["nsfw"] != "1" {
				t.Fatalf("work after adding a hidden manga = %+v, %v; want nsfw 1", groups, err)
			}
		})
	}
}

func TestSaveWorkNSFWThreeState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		workNSFW string   // "", "0", "1", or "unset"
		added    []string // per-added-member legacy nsfw: "", "0", "1"
		want     string
	}{
		{"hide+hide", "1", []string{"1"}, "1"},
		{"hide+allow", "1", []string{"0"}, "1"},
		{"hide+inherit", "1", []string{""}, "1"},
		{"allow+hide", "0", []string{"1"}, "1"},
		{"allow+allow", "0", []string{"0"}, "0"},
		{"allow+all_allow", "0", []string{"0", "0"}, "0"},
		{"allow+inherit", "0", []string{""}, "0"},
		{"allow+allow_and_inherit", "0", []string{"0", ""}, "0"},
		{"allow+allow_and_hide", "0", []string{"0", "1"}, "1"},
		{"inherit_explicit+hide", "", []string{"1"}, "1"},
		{"inherit_explicit+allow", "", []string{"0"}, ""},
		{"inherit_explicit+inherit", "", []string{""}, ""},
		{"inherit_unset+hide", "unset", []string{"1"}, "1"},
		{"inherit_unset+allow", "unset", []string{"0"}, ""},
		{"inherit_unset+inherit", "unset", []string{""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			source := mustManga(t, f.db, f.manga).SourceID
			b := addWorkManga(t, f.db, source, "/nsfw-3state/b")
			w := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
			if tc.workNSFW != "unset" {
				if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{
					MangaID: f.manga,
					WorkID:  w.ID,
					Feature: "nsfw",
					Value:   tc.workNSFW,
				}}); err != nil {
					t.Fatal(err)
				}
			}
			members := []model.MangaID{f.manga, b}
			for i, mark := range tc.added {
				m := addWorkManga(t, f.db, source, "/nsfw-3state/add/"+string(rune('a'+i)))
				members = append(members, m)
				if mark != "" {
					key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", m)}
					if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: mark}); err != nil {
						t.Fatal(err)
					}
				}
			}
			saved, _, err := f.db.SaveWork(ctx, f.alice, w.ID, w.Revision, f.manga, members)
			if err != nil {
				t.Fatal(err)
			}
			groups, _, err := f.db.WorkMarks(ctx, f.alice)
			if err != nil || len(groups) != 1 {
				t.Fatalf("work marks = %+v, %v", groups, err)
			}
			if got := groups[0].Values["nsfw"]; got != tc.want {
				t.Fatalf("work nsfw = %q, want %q (values=%+v)", got, tc.want, groups[0].Values)
			}
			if tc.workNSFW == "0" && tc.want == "1" {
				if err := f.db.UndoWorkLink(ctx, f.alice, saved.ID, saved.Revision); err != nil {
					t.Fatalf("UndoWorkLink: %v", err)
				}
				groups, _, err = f.db.WorkMarks(ctx, f.alice)
				if err != nil || len(groups) != 1 || groups[0].Values["nsfw"] != "0" {
					t.Fatalf("work after undo = %+v, %v; want nsfw 0", groups, err)
				}
			}
		})
	}
}
