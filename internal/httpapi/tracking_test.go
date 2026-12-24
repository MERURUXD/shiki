package httpapi

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/tracking"
	"github.com/MERURUXD/shiki/internal/tracking/trackingtest"
)

func TestMangaTrackEndpointsNotifyAllWorkMembers(t *testing.T) {
	t.Parallel()
	al := trackingtest.NewAniList(t)
	e := newEnv(t, func(cfg *Config) {
		cfg.Tracking = tracking.New(cfg.DB, nil, tracking.NewAniList(al.Config()))
	})
	login := e.setupAdmin()
	tok := login.AccessToken
	uid := model.UserID(login.User.ID)

	a, _ := e.seedManga("alpha", 3)
	b, _ := e.seedManga("beta", 2)
	if _, _, err := e.db.SaveWork(t.Context(), uid, 0, 0, model.MangaID(a), []model.MangaID{model.MangaID(a), model.MangaID(b)}); err != nil {
		t.Fatal(err)
	}
	e.want(200, "POST", fmt.Sprintf("/api/v1/trackers/%d/login", model.TrackerAniList), tok, api.TrackerLogin{Token: "al-token"}, nil)

	ch, unsub := e.s.bus.Subscribe(uid)
	defer unsub()

	nextMangaEvent := func(label string) []int64 {
		t.Helper()
		for {
			select {
			case ev := <-ch:
				if ev.Type == api.EventManga && ev.Changed != nil {
					return ev.Changed.MangaIDs
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: timed out waiting for manga change event", label)
			}
		}
	}

	wantMembers := []int64{a, b}

	// Bind via manga-level endpoint returns api.Track and notifies all work members.
	var bound api.Track
	e.want(200, "POST", fmt.Sprintf("/api/v1/manga/%d/tracks", a), tok, api.TrackBind{
		TrackerID: int64(model.TrackerAniList), RemoteID: 1001,
	}, &bound)
	if bound.MangaID != a || bound.RemoteID != 1001 {
		t.Fatalf("bind response = %+v", bound)
	}
	if got := nextMangaEvent("bind"); !slices.Equal(got, wantMembers) {
		t.Fatalf("bind event manga IDs = %v, want %v", got, wantMembers)
	}

	// Conflicting bind on member B returns HTTP 409.
	e.want(409, "POST", fmt.Sprintf("/api/v1/manga/%d/tracks", b), tok, api.TrackBind{
		TrackerID: int64(model.TrackerAniList), RemoteID: 1002,
	}, nil)

	// Patch via manga-level endpoint returns api.Track and notifies all work members.
	var patched api.Track
	e.want(200, "PATCH", fmt.Sprintf("/api/v1/tracks/%d", bound.ID), tok, api.TrackPatch{
		LastChapterRead: ptr(10.0),
	}, &patched)
	if patched.MangaID != a || patched.LastChapterRead != 10 {
		t.Fatalf("patch response = %+v", patched)
	}
	if got := nextMangaEvent("patch"); !slices.Equal(got, wantMembers) {
		t.Fatalf("patch event manga IDs = %v, want %v", got, wantMembers)
	}

	// Refresh via manga-level endpoint returns api.Track and notifies all work members.
	var refreshed api.Track
	e.want(200, "POST", fmt.Sprintf("/api/v1/tracks/%d/refresh", bound.ID), tok, nil, &refreshed)
	if refreshed.MangaID != a || refreshed.LastChapterRead != 10 {
		t.Fatalf("refresh response = %+v", refreshed)
	}
	if got := nextMangaEvent("refresh"); !slices.Equal(got, wantMembers) {
		t.Fatalf("refresh event manga IDs = %v, want %v", got, wantMembers)
	}

	// Unbind via manga-level endpoint notifies all work members.
	e.want(204, "DELETE", fmt.Sprintf("/api/v1/tracks/%d?remote=true", bound.ID), tok, nil, nil)
	if got := nextMangaEvent("unbind"); !slices.Equal(got, wantMembers) {
		t.Fatalf("unbind event manga IDs = %v, want %v", got, wantMembers)
	}
}
