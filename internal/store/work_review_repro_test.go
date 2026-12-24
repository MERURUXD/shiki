package store

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestUndoWorkLinkRestoresIndependentMarks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	b := addWorkManga(t, f.db, mustManga(t, f.db, f.manga).SourceID, "/undo/b")
	key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", f.manga)}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "18"}); err != nil {
		t.Fatal(err)
	}
	w := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
	if err := f.db.UndoWorkLink(ctx, f.alice, w.ID, w.Revision); err != nil {
		t.Fatal(err)
	}
	_, actual, err := f.db.WorkMarks(ctx, f.alice)
	if err != nil || !maps.Equal(actual, map[string]string{key.Key: "18"}) {
		t.Fatalf("撤销后的来源标记 = %v, %v", actual, err)
	}
}

func TestMergeWorkMarkValuesCombinesTimestampPrivacyAndTags(t *testing.T) {
	t.Parallel()
	target := workMarkValues{"favorite": "12", "nsfw": "0", "tags": `{"add":["青"],"hide":[]}`}
	mergeWorkMarkValues(target, workMarkValues{"favorite": "14", "nsfw": "1", "tags": `{"add":["蓝"],"hide":[]}`})
	if want := (workMarkValues{"favorite": "14", "nsfw": "1", "tags": `{"add":["青","蓝"],"hide":[]}`}); !maps.Equal(target, want) {
		t.Fatalf("合并后的标记 = %v，应为 %v", target, want)
	}
}

func TestUndoWorkLinkRestoresExistingWorkMarks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	src := mustManga(t, f.db, f.manga).SourceID
	b := addWorkManga(t, f.db, src, "/undo/append/b")
	c := addWorkManga(t, f.db, src, "/undo/append/c")
	w := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: f.manga, WorkID: w.ID, Feature: "favorite"},
		{MangaID: f.manga, WorkID: w.ID, Feature: "nsfw", Value: "0"},
		{MangaID: f.manga, WorkID: w.ID, Feature: "tags", Value: `{"add":["现有"],"hide":[]}`},
	}); err != nil {
		t.Fatal(err)
	}
	legacy := map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", c)}: "200",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", c)}:    "300",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("nsfw", c)}:     "1",
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("tags", c)}:     `{"add":["新来源"],"hide":[]}`,
	}
	if err := f.db.SetMeta(ctx, f.alice, legacy); err != nil {
		t.Fatal(err)
	}
	linked, _, err := f.db.SaveWork(ctx, f.alice, w.ID, w.Revision, f.manga, []model.MangaID{b, c, f.manga})
	if err != nil {
		t.Fatal(err)
	}
	groups, _, err := f.db.WorkMarks(ctx, f.alice)
	// The added member keeps its own favorite, which marks the work.
	want := workMarkValues{"favorite": "200", "later": "300", "nsfw": "1", "tags": `{"add":["现有"],"hide":[]}`}
	if err != nil || len(groups) != 1 || !maps.Equal(groups[0].Values, want) || !slices.Equal(groups[0].HiddenCoverMangaIDs, []model.MangaID{c}) {
		t.Fatalf("appended marks = %+v, %v; want %v", groups, err, want)
	}
	// A legacy client can still write the member's own key. Undo leaves it intact.
	key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", c)}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "305"}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UndoWorkLink(ctx, f.alice, w.ID, linked.Revision); err != nil {
		t.Fatal(err)
	}
	groups, memberMarks, err := f.db.WorkMarks(ctx, f.alice)
	want = workMarkValues{"favorite": "", "nsfw": "0", "tags": `{"add":["现有"],"hide":[]}`}
	if err != nil || len(groups) != 1 || groups[0].ID != w.ID || groups[0].Revision <= linked.Revision ||
		len(groups[0].MangaIDs) != 2 || !maps.Equal(groups[0].Values, want) {
		t.Fatalf("undo append = %+v, %v; want %v", groups, err, want)
	}
	if memberMarks[legacyWorkMarkKey("favorite", c)] != "200" || memberMarks[key.Key] != "305" {
		t.Fatalf("undo overwrote independent marks: %+v", memberMarks)
	}
}

func TestUndoWorkLinkRacesWithMarkEdit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	b := addWorkManga(t, f.db, mustManga(t, f.db, f.manga).SourceID, "/undo/race")
	w := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
	start := make(chan struct{})
	edited, undone := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		_, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{MangaID: b, WorkID: w.ID, Feature: "favorite", Value: "123"}})
		edited <- err
	}()
	go func() {
		<-start
		undone <- f.db.UndoWorkLink(ctx, f.alice, w.ID, w.Revision)
	}()
	close(start)
	editErr, undoErr := <-edited, <-undone
	groups, legacy, err := f.db.WorkMarks(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case editErr == nil && errors.Is(undoErr, model.ErrConflict):
		if len(groups) != 1 || groups[0].Values["favorite"] != "123" {
			t.Fatalf("undo lost later edit: %+v", groups)
		}
	case undoErr == nil && errors.Is(editErr, model.ErrConflict):
		if len(groups) != 0 || legacy[legacyWorkMarkKey("favorite", b)] != "" {
			t.Fatalf("stale edit wrote a mark after undo: %+v, %v", groups, legacy)
		}
	default:
		t.Fatalf("edit = %v, undo = %v", editErr, undoErr)
	}
}

func TestWorkMarkBackupPreviewCountsLegacyAndExplicitClears(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	src := mustManga(t, f.db, f.manga).SourceID
	b := addWorkManga(t, f.db, src, "/preview/b")
	c := addWorkManga(t, f.db, src, "/preview/c")
	d := addWorkManga(t, f.db, src, "/preview/d")
	e := addWorkManga(t, f.db, src, "/preview/e")
	g := addWorkManga(t, f.db, src, "/preview/g")
	legacy := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
	cleared := createTestWork(t, f.db, f.alice, c, c, d)
	createTestWork(t, f.db, f.alice, e, e, g)
	if err := f.db.tx(ctx, func(tx *sql.Tx) error {
		if err := deleteGlobalMark(ctx, tx, f.alice, workMarkKey(legacy.ID)); err != nil {
			return err
		}
		return setPresetMark(ctx, tx, f.alice, "later", []model.MangaID{b}, "30")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{{MangaID: d, WorkID: cleared.ID, Feature: "tags"}}); err != nil {
		t.Fatal(err)
	}
	if estimate, err := f.db.MihonExportPreview(ctx, f.alice); err != nil || estimate.WorksOmitted != 3 || estimate.WorkMarksOmitted != 2 {
		t.Fatalf("estimate for uncollected works = %+v, %v", estimate, err)
	}
	key := workMarkKey(legacy.ID)
	got, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal, Keys: []string{key}})
	if err != nil || len(got) != 0 {
		t.Fatalf("preview initialized legacy marks: %v, %v", got, err)
	}
}
