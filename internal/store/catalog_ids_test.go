package store

import (
	"errors"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestPluginMergeRetiresCatalogIDs(t *testing.T) {
	t.Parallel()
	for _, viaBackup := range []bool{false, true} {
		name := "browse"
		if viaBackup {
			name = "import"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t)
			install := func(version string, aliases ...int64) InstallResult {
				t.Helper()
				res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-plugin", Version: version}, []PluginSource{
					{Key: "fiction-site", Name: "Fiction Site", MihonIDs: aliases},
				})
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			install("1.0.0", 41)
			site, err := f.db.ResolveMihonSource(ctx, 41, "")
			if err != nil {
				t.Fatal(err)
			}
			browse := func(url string, chapters ...model.ChapterInfo) (model.MangaID, []model.ChapterID) {
				t.Helper()
				manga, err := f.db.AddBrowsedManga(ctx, site, []model.MangaInfo{{URL: url, Title: url}})
				if err != nil {
					t.Fatal(err)
				}
				res, err := f.db.SyncChapters(ctx, manga[0].ID, chapters)
				if err != nil {
					t.Fatal(err)
				}
				return manga[0].ID, res.IDs
			}
			browse("/comic/a", model.ChapterInfo{URL: "/comic/a/2", Number: 2})
			_, retiredManga, chapters := importForeign(t, f, 42, "/comic/a")
			retiredChapter := chapters[1]
			if res := install("1.1.0", 41, 42); res.MergedManga != 1 {
				t.Fatalf("merged manga = %d, want 1", res.MergedManga)
			}

			const other = "/comic/unrelated"
			chapter := model.ChapterInfo{URL: other + "/1", Number: 1}
			if viaBackup {
				_, err := f.db.ImportManga(ctx, f.alice, site, ImportManga{
					Info: model.MangaInfo{URL: other, Title: other}, Chapters: []ImportChapter{{Info: chapter}},
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				browse(other, chapter)
			}
			if err := f.db.AddToLibrary(ctx, f.alice, retiredManga); !errors.Is(err, model.ErrNotFound) {
				t.Errorf("adding retired manga %d: %v, want not found", retiredManga, err)
			}
			if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{retiredChapter}, StatePatch{
				Read: ptr(true), Bookmarked: ptr(true), LastPage: ptr(9),
			}); !errors.Is(err, model.ErrNotFound) {
				t.Errorf("updating retired chapter %d: %v, want not found", retiredChapter, err)
			}
		})
	}
}
