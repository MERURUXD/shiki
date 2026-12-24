package client_test

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
)

func TestPageBookmarkGallery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srv, _ := newServer(t, true)
	c := client.NewInProcess(srv.Handler())
	if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 14 {
		t.Fatalf("page bookmark level = %d", info.APILevel)
	}
	const key = "sukimi.pageBookmarks"
	backup := &mihon.Backup{Sources: []mihon.Source{{Name: "A", SourceID: 42}, {Name: "B", SourceID: 43}}}
	for _, src := range backup.Sources {
		backup.Manga = append(backup.Manga, mihon.Manga{Source: src.SourceID, Title: src.Name, URL: "/comic", Favorite: true,
			Chapters: []mihon.Chapter{{Name: "One", URL: "/chapter", ChapterNumber: 1, LastPageRead: 4, Meta: map[string]string{key: "0,2"}}}})
	}
	var buf bytes.Buffer
	if err := mihon.Encode(&buf, backup); err != nil {
		t.Fatal(err)
	}
	if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, buf.Bytes()))); job.State != api.JobSucceeded {
		t.Fatalf("import = %+v", job)
	}
	lib := must[api.Library](t)(c.Library(ctx))
	a, b := lib.Entries[0].Manga.ID, lib.Entries[1].Manga.ID
	work := must[api.Work](t)(c.CreateWork(ctx, api.SaveWork{PrimaryMangaID: a, MangaIDs: []int64{a, b}}))
	before := must[api.MangaDetail](t)(c.Manga(ctx, a)).Chapters[0]
	k := api.MetaKey{Scope: "chapter", Target: before.ID, Key: key}
	if err := c.SetMeta(ctx, api.MetaEntry{MetaKey: k, Value: "0,2,5,5"}); err != nil {
		t.Fatal(err)
	}
	q := client.PageBookmarkQuery{WorkID: work.ID, Limit: 1}
	want := map[[2]int64]bool{{a, 0}: true, {a, 2}: true, {a, 5}: true, {b, 0}: true, {b, 2}: true}
	for i := range 5 {
		page := must[api.PageBookmarkPage](t)(c.PageBookmarks(ctx, q))
		if len(page.Entries) != 1 || (i == 4) != (page.Next == "") {
			t.Fatalf("page %d = %+v", i, page)
		}
		e := page.Entries[0]
		pair := [2]int64{e.MangaID, int64(e.Page)}
		if !want[pair] || e.WorkID != work.ID || e.SourceAvailable || e.ChapterMissing || e.ChapterName != "One" || e.SourceName == "" || (e.CreatedAt != nil) != (i == 0) || (e.Page == 5) != (i == 0) {
			t.Fatalf("entry %d = %+v", i, e)
		}
		detail := must[api.MangaDetail](t)(c.Manga(ctx, e.MangaID))
		if e.SourceID != detail.Manga.SourceID || e.Title != detail.Manga.Title || e.ChapterID != detail.Chapters[0].ID {
			t.Fatalf("wrong version = %+v", e)
		}
		delete(want, pair)
		q.Cursor = page.Next
	}
	if err := c.DeleteMeta(ctx, k); err != nil {
		t.Fatal(err)
	}
	after := must[api.MangaDetail](t)(c.Manga(ctx, a)).Chapters[0]
	if before.ID != after.ID || !reflect.DeepEqual(before.State, after.State) {
		t.Fatalf("chapter changed: %+v -> %+v", before, after)
	}
	if page := must[api.PageBookmarkPage](t)(c.PageBookmarks(ctx, client.PageBookmarkQuery{MangaID: a})); len(page.Entries) != 0 {
		t.Fatalf("deleted bookmarks = %+v", page)
	}
	if page := must[api.PageBookmarkPage](t)(c.PageBookmarks(ctx, client.PageBookmarkQuery{})); len(page.Entries) != 2 {
		t.Fatalf("global = %+v", page)
	}
	if _, err := c.PageBookmarks(ctx, client.PageBookmarkQuery{Cursor: "0.0"}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("cursor error = %v", err)
	}
}
