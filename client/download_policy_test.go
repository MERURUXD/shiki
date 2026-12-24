package client_test

import (
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
)

func TestDownloadWindowOverAPI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	admin, reader, _ := pluginServerOver(t, false)
	if info := must[api.ServerInfo](t)(reader.Info(ctx)); info.APILevel < 16 {
		t.Fatal(info.APILevel)
	}
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs := must[[]api.Source](t)(reader.Sources(ctx))
	page := must[api.BrowsePage](t)(reader.Browse(ctx, srcs[0].ID, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
	d := must[api.MangaDetail](t)(reader.RefreshManga(ctx, page.Manga[0].ID))
	if err := reader.AddToLibrary(ctx, d.Manga.ID); err != nil {
		t.Fatal(err)
	}
	if err := reader.SetDownloadsPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	first, second := d.Chapters[1].ID, d.Chapters[0].ID
	if d.Chapters[0].Number < d.Chapters[1].Number {
		first, second = second, first
	}
	if _, err := reader.SetDownloadAhead(ctx, 0, second); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("missing anchor: %v", err)
	}
	for _, want := range []int{1, 0} {
		if n := must[api.DownloadWindow](t)(reader.SetDownloadAhead(ctx, first, second)); n.Queued != want || len(n.ChapterIDs) != 1 || n.ChapterIDs[0] != second {
			t.Fatalf("window %+v, want %d", n, want)
		}
	}
	if n := must[int](t)(admin.EnqueueKeptDownloads(ctx, second)); n != 0 {
		t.Fatal(n)
	}
	must[api.DownloadWindow](t)(reader.SetDownloadAhead(ctx, 0))
	if q := must[[]api.Download](t)(reader.Downloads(ctx)); len(q) != 1 || q[0].ChapterID != second {
		t.Fatalf("lost retained download: %+v", q)
	}
	shelf := must[api.Shelf](t)(reader.CreateShelf(ctx, api.SaveShelf{Name: "Recent", Match: "all", Rules: []api.ShelfRule{{Field: "unread", Op: "gte", Number: 1}}}))
	u := must[api.UserSettings](t)(reader.UpdateSettings(ctx, api.UserSettingsPatch{AutoDownloadFavorites: new(true), AutoDownloadShelfID: &shelf.ID}))
	if !u.AutoDownloadFavorites || u.AutoDownloadShelfID != shelf.ID {
		t.Fatalf("download scope = %+v", u)
	}
	if _, err := reader.UpdateSettings(ctx, api.UserSettingsPatch{AutoDownloadShelfID: new(int64(-1))}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("negative shelf: %v", err)
	}
}
