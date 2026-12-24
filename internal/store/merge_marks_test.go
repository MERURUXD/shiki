package store

import (
	"maps"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

// A plugin takeover folds a foreign manga into the native one with the same
// URL. Personal marks the clients keep under the folded manga's ID must
// follow it, as its manga meta does.
func TestPluginTakeoverKeepsLegacyWorkMarks(t *testing.T) {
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
	to := addWorkManga(t, f.db, native, "/collision")
	_, from, _ := importForeign(t, f, 42, "/collision")
	other := addWorkManga(t, f.db, native, "/other")
	set := func(uid model.UserID, id model.MangaID, feature, value string) {
		t.Helper()
		key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey(feature, id)}
		if err := f.db.SetMeta(ctx, uid, map[model.MetaKey]string{key: value}); err != nil {
			t.Fatal(err)
		}
	}
	// Alice marked only the folded manga; both sides combine for Bob.
	set(f.alice, from, "nsfw", "1")
	set(f.alice, from, "favorite", "50")
	set(f.alice, from, "tags", `{"add":["Mystery"]}`)
	set(f.bob, from, "favorite", "70")
	set(f.bob, to, "favorite", "30")
	set(f.bob, from, "nsfw", "1")
	set(f.bob, to, "nsfw", "0")
	// Carol groups the destination; the folded manga joins the work as an
	// added member would.
	carol, err := f.db.CreateUser(ctx, "carol", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	set(carol.ID, from, "nsfw", "1")
	set(carol.ID, from, "later", "5")
	work := createTestWork(t, f.db, carol.ID, to, to, other)
	// Dave's work predates work mark records: its marks come from its own
	// members, then the folded manga fills only what they leave unset.
	dave, err := f.db.CreateUser(ctx, "dave", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	set(dave.ID, to, "favorite", "30")
	set(dave.ID, other, "nsfw", "0")
	set(dave.ID, from, "favorite", "70")
	set(dave.ID, from, "nsfw", "0")
	set(dave.ID, from, "later", "9")
	daveWork := createTestWork(t, f.db, dave.ID, to, to, other)
	if _, err := f.db.w.ExecContext(ctx, `DELETE FROM user_meta WHERE user_id = ? AND key = ?`,
		dave.ID, workMarkKey(daveWork.ID)); err != nil {
		t.Fatal(err)
	}

	install("1.1.0", []int64{42})
	if _, err := f.db.Manga(ctx, from); err == nil {
		t.Fatal("folded manga still in the catalog")
	}

	legacy := func(uid model.UserID) map[string]string {
		t.Helper()
		_, meta, err := f.db.WorkMarks(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		return meta
	}
	want := map[string]string{
		legacyWorkMarkKey("nsfw", to):     "1",
		legacyWorkMarkKey("favorite", to): "50",
		legacyWorkMarkKey("tags", to):     `{"add":["Mystery"],"hide":[]}`,
	}
	if got := legacy(f.alice); !maps.Equal(got, want) {
		t.Fatalf("alice marks = %v; want %v", got, want)
	}
	want = map[string]string{
		legacyWorkMarkKey("nsfw", to):     "1",
		legacyWorkMarkKey("favorite", to): "70",
	}
	if got := legacy(f.bob); !maps.Equal(got, want) {
		t.Fatalf("bob marks = %v; want %v", got, want)
	}
	groups, _, err := f.db.WorkMarks(ctx, carol.ID)
	if err != nil || len(groups) != 1 || groups[0].ID != work.ID {
		t.Fatalf("carol works = %+v, %v", groups, err)
	}
	if got := groups[0].Values; got["nsfw"] != "1" || got["later"] != "5" {
		t.Fatalf("carol work marks = %v", got)
	}
	groups, _, err = f.db.WorkMarks(ctx, dave.ID)
	if err != nil || len(groups) != 1 || groups[0].ID != daveWork.ID {
		t.Fatalf("dave works = %+v, %v", groups, err)
	}
	// Favorite and later are memberships now; the folded manga's later mark
	// time wins as it does between ungrouped manga.
	if got := groups[0].Values; got["favorite"] != "70" || got["later"] != "9" || got["nsfw"] != "" {
		t.Fatalf("dave work marks = %v; want favorite 70, later 9, nsfw inherited", got)
	}
}

func TestPluginTakeoverWorkNSFWThreeState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		workNSFW     string // "unset", "", "0", "1"
		fromNSFW     string // "", "0", "1"
		wantWorkNSFW string
		wantUndoable bool
	}{
		{"work_0+from_1", "0", "1", "1", false},
		{"work_empty+from_1", "", "1", "1", false},
		{"work_unset+from_1", "unset", "1", "1", false},
		{"work_1+from_1_keeps_undo", "1", "1", "1", true},
		{"work_0+from_0", "0", "0", "0", true},
		{"work_empty+from_0", "", "0", "", true},
		{"work_unset+from_0", "unset", "0", "", true},
		{"work_1+from_0", "1", "0", "1", true},
		{"work_0+from_unset", "0", "", "0", true},
		{"work_1+from_unset", "1", "", "1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			install := func(version string, aliases []int64) {
				t.Helper()
				if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-nsfw", Version: version},
					[]PluginSource{{Key: "plugin-nsfw", Name: "Plugin NSFW", MihonIDs: aliases}}); err != nil {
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
				if s.Key == "plugin-nsfw" {
					native = s.ID
				}
			}
			to := addWorkManga(t, f.db, native, "/collision-nsfw")
			_, from, _ := importForeign(t, f, 88, "/collision-nsfw")
			other := addWorkManga(t, f.db, native, "/other-nsfw")
			extra := addWorkManga(t, f.db, native, "/extra-nsfw")

			work := createTestWork(t, f.db, f.alice, to, to, other)
			if tc.workNSFW != "unset" {
				if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{
					MangaID: to,
					WorkID:  work.ID,
					Feature: "nsfw",
					Value:   tc.workNSFW,
				}}); err != nil {
					t.Fatal(err)
				}
			}
			// Re-establish a workLinkUndo snapshot (SetWorkMarks deletes it) by
			// adding extra with the same nsfw state so we can verify whether
			// mergeLegacyWorkMarks unnecessarily clears workLinkKey.
			if tc.workNSFW == "0" {
				key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", extra)}
				if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "0"}); err != nil {
					t.Fatal(err)
				}
			}
			work, _, err = f.db.SaveWork(ctx, f.alice, work.ID, work.Revision, to, []model.MangaID{to, other, extra})
			if err != nil {
				t.Fatal(err)
			}

			if tc.fromNSFW != "" {
				key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", from)}
				if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: tc.fromNSFW}); err != nil {
					t.Fatal(err)
				}
			}

			install("1.1.0", []int64{88})

			groups, legacy, err := f.db.WorkMarks(ctx, f.alice)
			if err != nil || len(groups) != 1 || groups[0].ID != work.ID {
				t.Fatalf("works = %+v, %v", groups, err)
			}
			if got := groups[0].Values["nsfw"]; got != tc.wantWorkNSFW {
				t.Fatalf("work nsfw = %q, want %q (values=%+v)", got, tc.wantWorkNSFW, groups[0].Values)
			}
			if tc.fromNSFW == "1" {
				if got := legacy[legacyWorkMarkKey("nsfw", to)]; got != "1" {
					t.Fatalf("legacy nsfw on target manga = %q, want 1", got)
				}
			}
			undoErr := f.db.UndoWorkLink(ctx, f.alice, work.ID, work.Revision)
			if tc.wantUndoable && undoErr != nil {
				t.Fatalf("expected workLinkUndo to be preserved, got %v", undoErr)
			}
			if !tc.wantUndoable && undoErr == nil {
				t.Fatalf("expected workLinkUndo to be invalidated after work mark update")
			}
		})
	}
}
