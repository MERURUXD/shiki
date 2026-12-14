package client_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/httpapi"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/tracking"
	"github.com/MERURUXD/shiki/internal/tracking/trackingtest"
)

func TestWorkTracking(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	set, err := settings.Open(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	al := trackingtest.NewAniList(t)
	h := httpapi.New(httpapi.Config{DB: db, Settings: set, SetupToken: "tok",
		Tracking: tracking.New(db, nil, tracking.NewAniList(al.Config()))})
	t.Cleanup(h.Close)
	reader := client.NewInProcess(h)
	if _, err := reader.Setup(ctx, "reader", "reader-pass", "tok"); err != nil {
		t.Fatal(err)
	}
	src, _ := db.UpsertSource(ctx, model.Source{Key: "fake", Kind: model.SourcePlugin, Name: "Fake", Lang: "zh"})
	ms, _ := db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/a", Title: "Fictional Moon"}, {URL: "/b", Title: "Fictional Moon"}, {URL: "/c", Title: "Fictional Moon"}})
	a, b, c := int64(ms[0].ID), int64(ms[1].ID), int64(ms[2].ID)
	work := must[api.Work](t)(reader.CreateWork(ctx, api.SaveWork{PrimaryMangaID: a, MangaIDs: []int64{a, b}}))
	must[api.Tracker](t)(reader.LoginTracker(ctx, 2, api.TrackerLogin{Token: "al-token"}))

	evCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := must[<-chan api.Event](t)(reader.Events(evCtx))
	bound := must[api.WorkTrack](t)(reader.BindWorkTrack(ctx, work.ID, api.WorkTrackBind{TrackerID: 2, RemoteID: 1001, LastChapterRead: 4}))
	if bound.MangaID != a || !slices.Equal(bound.MangaIDs, []int64{a, b}) || bound.LastChapterRead != 4 {
		t.Fatalf("bound = %+v", bound)
	}
	if ev := nextChange(t, events); ev.Type != api.EventManga || !slices.Equal(ev.Changed.MangaIDs, []int64{a, b}) {
		t.Fatalf("bind event %s %+v", ev.Type, ev.Changed)
	}
	// The manga API sees each member's record.
	if got := must[[]api.Track](t)(reader.Tracks(ctx, b)); len(got) != 1 || got[0].RemoteID != 1001 || got[0].LastChapterRead != 4 {
		t.Fatalf("member records = %+v", got)
	}
	if up := must[api.WorkTrack](t)(reader.AdvanceWorkTrack(ctx, work.ID, 2, 1001, api.TrackProgress{LastChapterRead: 3})); up.LastChapterRead != 4 {
		t.Fatalf("advanced backwards = %+v", up)
	}
	if up := must[api.WorkTrack](t)(reader.AdvanceWorkTrack(ctx, work.ID, 2, 1001, api.TrackProgress{LastChapterRead: 6})); up.LastChapterRead != 6 {
		t.Fatalf("advanced = %+v", up)
	}
	eight := "8"
	if up := must[api.WorkTrack](t)(reader.UpdateWorkTrack(ctx, work.ID, 2, 1001, api.TrackPatch{Score: &eight})); up.DisplayScore != "8" {
		t.Fatalf("updated = %+v", up)
	}

	// A member bound elsewhere is reported, and blocks work writes.
	must[api.Track](t)(reader.BindTrack(ctx, c, api.TrackBind{TrackerID: 2, RemoteID: 1002}))
	work = must[api.Work](t)(reader.ReplaceWork(ctx, work.ID, api.SaveWork{Revision: work.Revision, PrimaryMangaID: a, MangaIDs: []int64{a, b, c}}))
	got := must[[]api.WorkTrack](t)(reader.WorkTracks(ctx, work.ID))
	if len(got) != 2 || got[1].RemoteID != 1002 || !slices.Equal(got[1].MangaIDs, []int64{c}) {
		t.Fatalf("work tracks = %+v", got)
	}
	if _, err := reader.RefreshWorkTrack(ctx, work.ID, 2, 1001); !client.IsCode(err, api.CodeConflict) {
		t.Fatalf("refresh in conflict: %v", err)
	}
	if err := reader.UnbindWorkTrack(ctx, work.ID, 2, 1002, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := al.Entry(1002); ok {
		t.Fatal("the remote entry stayed")
	}
	if up := must[api.WorkTrack](t)(reader.RefreshWorkTrack(ctx, work.ID, 2, 1001)); !slices.Equal(up.MangaIDs, []int64{a, b, c}) {
		t.Fatalf("refreshed = %+v", up)
	}
	if _, err := reader.WorkTracks(ctx, work.ID+100); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("another work: %v", err)
	}
}
