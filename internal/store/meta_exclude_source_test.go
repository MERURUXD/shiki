package store

import (
	"fmt"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestListMetaExcludeSource(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	localSrc, err := f.db.UpsertSource(ctx, model.Source{Key: model.LocalSourceKey, Kind: model.SourcePlugin, Name: "Local"})
	if err != nil {
		t.Fatal(err)
	}
	localBooks, err := f.db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{
		{URL: "/local/1", Title: "Local 1"},
		{URL: "/local/2", Title: "Local 2"},
		{URL: "/local/3", Title: "Local 3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	lm1, lm2, lm3 := localBooks[0].ID, localBooks[1].ID, localBooks[2].ID
	localChs, err := f.db.SyncChapters(ctx, lm1, []model.ChapterInfo{{URL: "/local/1/ch1", Name: "Ch 1"}})
	if err != nil {
		t.Fatal(err)
	}
	lc1 := localChs.IDs[0]

	mixedWork, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, lm1, []model.MangaID{lm1, f.manga})
	if err != nil {
		t.Fatal(err)
	}
	localOnlyWork, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, lm2, []model.MangaID{lm2, lm3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: f.manga, WorkID: mixedWork.ID, Feature: "nsfw", Value: "1"},
		{MangaID: lm2, WorkID: localOnlyWork.ID, Feature: "nsfw", Value: "1"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaManga, TargetID: int64(lm1), Key: "m"}:                              "local",
		{Scope: model.MetaManga, TargetID: int64(f.manga), Key: "m"}:                          "remote",
		{Scope: model.MetaChapter, TargetID: int64(lc1), Key: "c"}:                            "local",
		{Scope: model.MetaChapter, TargetID: int64(f.chapters[0]), Key: "c"}:                  "remote",
		{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.favorite.%d", lm1)}:   "1001",
		{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.later.%d", lm1)}:      "1002",
		{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.nsfw.m.%d", lm1)}:     "1",
		{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.tags.%d", lm1)}:       `{"add":["Hidden"]}`,
		{Scope: model.MetaGlobal, TargetID: 0, Key: fmt.Sprintf("sukimi.nsfw.m.%d", f.manga)}: "1",
		{Scope: model.MetaGlobal, TargetID: 0, Key: "app.theme"}:                              "dark",
	}); err != nil {
		t.Fatal(err)
	}

	// Manga scope excludes local manga.
	mangaMeta, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaManga, ExcludeSource: localSrc})
	if err != nil {
		t.Fatal(err)
	}
	if len(mangaMeta) != 1 || mangaMeta[model.MetaKey{Scope: model.MetaManga, TargetID: int64(f.manga), Key: "m"}] != "remote" {
		t.Fatalf("MetaManga ExcludeSource = %+v", mangaMeta)
	}

	// Chapter scope excludes local chapter.
	chapMeta, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaChapter, ExcludeSource: localSrc})
	if err != nil {
		t.Fatal(err)
	}
	if len(chapMeta) != 1 || chapMeta[model.MetaKey{Scope: model.MetaChapter, TargetID: int64(f.chapters[0]), Key: "c"}] != "remote" {
		t.Fatalf("MetaChapter ExcludeSource = %+v", chapMeta)
	}

	// Global scope excludes legacy local keys and local-only work, keeps mixed work and remote/non-work keys.
	globalMeta, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal, ExcludeSource: localSrc})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		fmt.Sprintf("sukimi.favorite.%d", lm1),
		fmt.Sprintf("sukimi.later.%d", lm1),
		fmt.Sprintf("sukimi.nsfw.m.%d", lm1),
		fmt.Sprintf("sukimi.tags.%d", lm1),
		workMarkKey(localOnlyWork.ID),
	} {
		if _, ok := globalMeta[model.MetaKey{Scope: model.MetaGlobal, Key: forbidden}]; ok {
			t.Fatalf("MetaGlobal ExcludeSource leaked %q: %+v", forbidden, globalMeta)
		}
	}
	for _, required := range []string{
		"app.theme",
		fmt.Sprintf("sukimi.nsfw.m.%d", f.manga),
		workMarkKey(mixedWork.ID),
	} {
		if _, ok := globalMeta[model.MetaKey{Scope: model.MetaGlobal, Key: required}]; !ok {
			t.Fatalf("MetaGlobal ExcludeSource missing %q: %+v", required, globalMeta)
		}
	}

	// Non-preset prefix (early-return path) also filters local legacy keys.
	nsfwMeta, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaGlobal, Prefix: "sukimi.nsfw.", ExcludeSource: localSrc})
	if err != nil {
		t.Fatal(err)
	}
	if len(nsfwMeta) != 1 || nsfwMeta[model.MetaKey{Scope: model.MetaGlobal, Key: fmt.Sprintf("sukimi.nsfw.m.%d", f.manga)}] != "1" {
		t.Fatalf("MetaGlobal nsfw prefix ExcludeSource = %+v", nsfwMeta)
	}

	// ExcludeSource == 0 returns local entries too.
	allMangaMeta, err := f.db.ListMeta(ctx, f.alice, MetaFilter{Scope: model.MetaManga})
	if err != nil {
		t.Fatal(err)
	}
	if len(allMangaMeta) != 2 {
		t.Fatalf("MetaManga ExcludeSource=0 len = %d, want 2", len(allMangaMeta))
	}
}
