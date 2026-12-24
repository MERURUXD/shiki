package backup

import (
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/chapteralias"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestCopy20ImportAlias(t *testing.T) {
	t.Parallel()
	const (
		primary = int64(7238667504044899585)
		manga   = "/comic/fiction"
		ch1     = "fiction/chapter/11111111-1111-4111-8111-111111111111"
		ch2     = "fiction/chapter/22222222-2222-4222-8222-222222222222"
		wrong   = "/comic/other/chapter/11111111-1111-4111-8111-111111111111"
	)
	e := newEnv(t)
	makeBackup := func(src int64, chapters ...mihon.Chapter) *mihon.Backup {
		return &mihon.Backup{Manga: []mihon.Manga{{Source: src, URL: manga,
			Title: "虚构", Favorite: true, Chapters: chapters}}}
	}
	src := store.PluginSource{Key: "copymanga", Name: "拷贝漫画", Lang: "zh", MihonIDs: []int64{primary}}
	rec := store.PluginRecord{ID: "copymanga", Version: "1.0.0"}
	if _, err := e.db.InstallPlugin(e.ctx, rec, []store.PluginSource{src}); err != nil {
		t.Fatal(err)
	}
	e.mustImport(t, e.alice, makeBackup(primary, mihon.Chapter{URL: ch1, Name: "第1话", ChapterNumber: 1, LastPageRead: 3}, mihon.Chapter{URL: ch2, Name: "第1话", ChapterNumber: 1}))
	old := makeBackup(copyID, mihon.Chapter{URL: "/comic/" + ch1, Name: "旧标题", Bookmark: true, LastPageRead: 7}, mihon.Chapter{URL: wrong, Name: "第1话", Read: true})
	old.Manga[0].History = []mihon.History{{URL: "/comic/" + ch1, LastRead: 2000, ReadDuration: 50}}
	e.mustImport(t, e.alice, old)
	if got := e.mustExport(t, e.alice); len(got.Manga) != 2 {
		t.Fatalf("before install: expected canonical and foreign sources, got %+v", got.Manga)
	}
	src.MihonImportAliases = []store.MihonImportAlias{{ID: copyID, ChapterURLRule: chapteralias.ComicUUIDPath}}
	rec.Version = "1.1.0"
	if _, err := e.db.InstallPlugin(e.ctx, rec, []store.PluginSource{src}); err != nil {
		t.Fatal(err)
	}
	checkOld := func() {
		t.Helper()
		got := e.mustExport(t, e.alice)
		if len(got.Manga) != 1 || got.Manga[0].Source != primary {
			t.Fatalf("unexpected exported identity: %+v", got.Manga)
		}
		m := got.Manga[0]
		state := map[string]mihon.Chapter{}
		for _, c := range m.Chapters {
			state[c.URL] = c
		}
		if len(state) != 3 || !state[ch1].Bookmark || state[ch1].LastPageRead != 7 || state[ch1].Read || state[ch2].Bookmark || state[ch2].Read || !state[wrong].Read {
			t.Fatalf("progress lost or lent to the wrong chapter: %+v", state)
		}
		if len(m.History) != 1 || m.History[0].URL != ch1 || m.History[0].ReadDuration != 50 {
			t.Fatalf("history lost or duplicated: %+v", m.History)
		}
	}
	checkOld()
	// Reimport an old-format backup after install. Its chapter and history
	// can use different spellings and still resolve to the existing row.
	newImport := makeBackup(copyID, mihon.Chapter{URL: "/comic/" + ch1, Name: "another title", LastPageRead: 6})
	newImport.Manga[0].History = []mihon.History{{URL: ch1, LastRead: 1000, ReadDuration: 20}}
	e.mustImport(t, e.alice, newImport)
	probe, err := e.db.ResolveMihonManga(e.ctx, []store.MihonManga{{Source: copyID, URL: manga}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.db.SyncChaptersByURL(e.ctx, probe[0], []model.ChapterInfo{{URL: ch1, Name: "第1话", Number: 1}, {URL: ch2, Name: "第1话", Number: 1}})
	if err != nil || res.Added != 0 || res.Transferred != 0 {
		t.Fatalf("refresh should match exact canonical URLs: %+v, %v", res, err)
	}
	// The mismatched URL is not merged; an offline/exported state survives.
	checkOld()
}

func TestCopy20AliasExactMatchOnly(t *testing.T) {
	t.Parallel()
	const id = "11111111-1111-4111-8111-111111111111"
	for _, in := range []string{
		"/comic/other/chapter/" + id,
		"/comic/fiction/chapter/",
		"/comic/fiction/chapter/" + id + "?x=1",
		"/comic/fiction/chapter/" + id + "/sub",
		"commentList?comicId=fiction",
		"https://example.invalid/comic/fiction/chapter/" + id,
	} {
		if got := chapteralias.Canonical(chapteralias.ComicUUIDPath, "/comic/fiction", in); got != in {
			t.Errorf("%q rewrites to %q", in, got)
		}
	}
}
