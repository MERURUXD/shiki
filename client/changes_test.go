package client_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
)

// nextChange returns the next change event on the stream, skipping job
// and download events.
func nextChange(t *testing.T, events <-chan api.Event) api.Event {
	t.Helper()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event stream closed")
			}
			if ev.Changed != nil {
				return ev
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no change event")
		}
	}
}

// TestChangeEvents: each write tells the writer's streams what to reload,
// once, and nobody else; a refresh of shared manga tells the users who
// follow it, and only when something changed.
func TestChangeEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin, reader, _ := pluginServer(t)
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs := must[[]api.Source](t)(reader.Sources(ctx))
	manga := must[api.BrowsePage](t)(reader.Browse(ctx, srcs[0].ID, api.BrowseRequest{Listing: api.ListingPopular, Page: 1})).Manga[0].ID

	evCtx, stop := context.WithCancel(ctx)
	defer stop()
	readerEvents := must[<-chan api.Event](t)(reader.Events(evCtx))
	adminEvents := must[<-chan api.Event](t)(admin.Events(evCtx))

	presets := categoryIDs(must[[]api.Category](t)(reader.Categories(ctx)))
	var cat api.Category
	var chapters []api.Chapter
	at := time.Date(2026, 7, 1, 8, 0, 0, 0, time.UTC)
	steps := []struct {
		name  string
		do    func() error
		typs  []string
		manga []int64
	}{
		{"add to library", func() error { return reader.AddToLibrary(ctx, manga) }, []string{api.EventLibrary}, []int64{manga}},
		{"first refresh", func() error {
			d, err := reader.RefreshManga(ctx, manga)
			chapters = d.Chapters
			return err
		}, []string{api.EventManga}, []int64{manga}},
		// Nothing changed on the site: the next event is the next step's.
		{"refresh without change", func() error { _, err := reader.RefreshManga(ctx, manga); return err }, nil, nil},
		{"create category", func() (err error) { cat, err = reader.CreateCategory(ctx, "分类"); return err }, []string{api.EventLibrary}, nil},
		{"rename category", func() error {
			_, err := reader.UpdateCategory(ctx, cat.ID, api.CategoryPatch{Name: ptr("改名")})
			return err
		}, []string{api.EventLibrary}, nil},
		{"reorder categories", func() error { return reader.ReorderCategories(ctx, append([]int64{cat.ID}, presets...)) }, []string{api.EventLibrary}, nil},
		{"set categories", func() error { return reader.SetMangaCategories(ctx, manga, []int64{cat.ID}) }, []string{api.EventLibrary}, []int64{manga}},
		{"change categories", func() error {
			return reader.ChangeCategories(ctx, api.ChangeCategories{MangaIDs: []int64{manga}, Remove: []int64{cat.ID}})
		}, []string{api.EventLibrary}, []int64{manga}},
		{"read a chapter", func() error {
			_, err := reader.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{chapters[0].ID}, Read: ptr(true), ReadAt: &at})
			return err
		}, []string{api.EventManga}, []int64{manga}},
		{"delete history", func() error {
			_, err := reader.DeleteHistory(ctx, api.HistoryDelete{ChapterIDs: []int64{chapters[0].ID}})
			return err
		}, []string{api.EventManga}, []int64{manga}},
		// Nothing left in history: nothing to tell.
		{"delete no history", func() error { _, err := reader.DeleteHistory(ctx, api.HistoryDelete{All: true}); return err }, nil, nil},
		{"set meta", func() error {
			return reader.SetMeta(ctx, api.MetaEntry{MetaKey: api.MetaKey{Scope: "global", Key: "k"}, Value: "v"})
		}, []string{api.EventMeta}, nil},
		{"delete meta", func() error { return reader.DeleteMeta(ctx, api.MetaKey{Scope: "global", Key: "k"}) }, []string{api.EventMeta}, nil},
		{"change own settings", func() error {
			_, err := reader.UpdateSettings(ctx, api.UserSettingsPatch{AutoDownload: ptr(true)})
			return err
		}, []string{api.EventSettings}, nil},
		// The same value again changes nothing.
		{"settings unchanged", func() error {
			_, err := reader.UpdateSettings(ctx, api.UserSettingsPatch{AutoDownload: ptr(true)})
			return err
		}, nil, nil},
		{"delete category", func() error { return reader.DeleteCategory(ctx, cat.ID) }, []string{api.EventLibrary}, nil},
		{"delete preset", func() error { return reader.DeleteCategory(ctx, presets[0]) }, []string{api.EventLibrary, api.EventMeta}, nil},
		{"restore presets", func() error { _, err := reader.RestorePresets(ctx); return err }, []string{api.EventLibrary, api.EventMeta}, nil},
		{"remove from library", func() error { return reader.RemoveFromLibrary(ctx, manga) }, []string{api.EventLibrary}, []int64{manga}},
		{"add again", func() error { return reader.AddToLibrary(ctx, manga) }, []string{api.EventLibrary}, []int64{manga}},
		{"remove many", func() error { return reader.RemoveManyFromLibrary(ctx, manga) }, []string{api.EventLibrary}, []int64{manga}},
		// No longer followed: the reader is not told of a refresh.
		{"refresh unfollowed", func() error { _, err := reader.RefreshManga(ctx, manga); return err }, nil, nil},
	}
	for _, st := range steps {
		if err := st.do(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		for _, typ := range st.typs {
			ev := nextChange(t, readerEvents)
			if ev.Type != typ || !slices.Equal(ev.Changed.MangaIDs, st.manga) {
				t.Fatalf("%s: event %s %+v, want %s %v", st.name, ev.Type, ev.Changed, typ, st.manga)
			}
		}
	}

	// A backup import may touch anything of the importer's.
	if _, err := reader.ImportBackup(ctx, fictionalBackup(t)); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{api.EventLibrary, api.EventManga, api.EventMeta} {
		if ev := nextChange(t, readerEvents); ev.Type != typ || len(ev.Changed.MangaIDs) != 0 {
			t.Fatalf("import: event %s %+v, want %s", ev.Type, ev.Changed, typ)
		}
	}

	// The admin heard none of it: their first change event is their own.
	if err := admin.SetMeta(ctx, api.MetaEntry{MetaKey: api.MetaKey{Scope: "global", Key: "k"}, Value: "v"}); err != nil {
		t.Fatal(err)
	}
	if ev := nextChange(t, adminEvents); ev.Type != api.EventMeta {
		t.Fatalf("admin's first change event: %s %+v", ev.Type, ev.Changed)
	}
}

// TestChangeEventsOfTakeover: a plugin taking over a foreign source may
// move anyone's manga, so everyone is told to reload.
func TestChangeEventsOfTakeover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin, reader, _ := pluginServer(t)
	if j := waitJob(t, reader, must[api.Job](t)(reader.ImportBackup(ctx, fictionalBackup(t)))); j.State != api.JobSucceeded {
		t.Fatalf("import = %+v", j)
	}
	evCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := must[<-chan api.Event](t)(reader.Events(evCtx))
	if _, err := admin.UploadPlugin(ctx, plugintest.Fiction(t, map[string]string{"mihonIDs": "42"})); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{api.EventLibrary, api.EventManga} {
		if ev := nextChange(t, events); ev.Type != typ || len(ev.Changed.MangaIDs) != 0 {
			t.Fatalf("event %s %+v, want %s", ev.Type, ev.Changed, typ)
		}
	}
}
