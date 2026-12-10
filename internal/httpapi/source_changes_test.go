package httpapi

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/sources"
)

func TestSharedMangaChangeIncludesUnfavoritedWorkMembers(t *testing.T) {
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	var adminUser, readerUser api.User
	e.want(200, "GET", "/api/v1/me", admin, nil, &adminUser)
	e.want(200, "GET", "/api/v1/me", reader, nil, &readerUser)
	favorite, _ := e.seedManga("shared favorite", 0)
	linked, _ := e.seedManga("unfavorited edition", 0)
	unrelated, _ := e.seedManga("another edition", 0)
	for _, token := range []string{admin, reader} {
		e.want(204, "PUT", "/api/v1/library/"+itoa(favorite), token, nil, nil)
	}
	e.want(200, "POST", "/api/v1/works", admin, api.SaveWork{
		PrimaryMangaID: favorite, MangaIDs: []int64{favorite, linked},
	}, nil)
	e.want(200, "POST", "/api/v1/works", reader, api.SaveWork{
		PrimaryMangaID: favorite, MangaIDs: []int64{favorite, unrelated},
	}, nil)
	adminEvents, readerEvents := e.sse(admin), e.sse(reader)
	changed := []model.MangaID{model.MangaID(linked), model.MangaID(favorite), model.MangaID(favorite)}
	e.s.sharedMangaChanged(changed)

	for _, sub := range []struct {
		events <-chan api.Event
		user   api.User
		want   []int64
	}{
		{adminEvents, adminUser, []int64{favorite, linked}},
		{readerEvents, readerUser, []int64{favorite}},
	} {
		const marker = "test-catalog-changes-complete"
		e.s.bus.Publish(model.UserID(sub.user.ID), api.Event{Type: marker})
		select {
		case ev := <-sub.events:
			if ev.Type != api.EventManga || ev.Changed == nil || !slices.Equal(ev.Changed.MangaIDs, sub.want) {
				t.Fatalf("%s change = %+v, want changed manga %v", sub.user.Name, ev, sub.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not receive a manga change", sub.user.Name)
		}
		select {
		case ev := <-sub.events:
			if ev.Type != marker {
				t.Fatalf("%s received an extra event: %+v", sub.user.Name, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not receive the marker event", sub.user.Name)
		}
	}

	byUser, err := e.db.FollowedManga(t.Context(), changed)
	if err != nil {
		t.Fatal(err)
	}
	if len(byUser) != 2 || !slices.Equal(byUser[model.UserID(adminUser.ID)], []model.MangaID{model.MangaID(favorite)}) {
		t.Fatalf("read-download change recipients = %v", byUser)
	}
}

func requireGenericChange(t *testing.T, stream <-chan api.Event, typ string) {
	t.Helper()
	select {
	case ev := <-stream:
		if ev.Type != typ || ev.Changed == nil || len(ev.Changed.MangaIDs) != 0 {
			t.Fatalf("event = %+v, want a generic %s change", ev, typ)
		}
	default:
		t.Fatalf("missing %s change", typ)
	}
}

func TestSharedMangaChangeLookupFailureInvalidatesWithoutIDs(t *testing.T) {
	e := newEnv(t, nil)
	first, dropFirst := e.s.bus.Subscribe(1)
	second, dropSecond := e.s.bus.Subscribe(2)
	defer dropFirst()
	defer dropSecond()
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	e.s.sharedMangaChanged([]model.MangaID{12})
	requireGenericChange(t, first, api.EventManga)
	requireGenericChange(t, second, api.EventManga)
}

func TestInstalledPluginInvalidatesSourceCatalog(t *testing.T) {
	e := newEnv(t, nil)
	first, dropFirst := e.s.bus.Subscribe(1)
	second, dropSecond := e.s.bus.Subscribe(2)
	defer dropFirst()
	defer dropSecond()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/upload", nil)
	w := httptest.NewRecorder()
	if err := e.s.writeInstalled(w, req, http.StatusCreated, sources.Installed{}); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d", w.Code)
	}
	requireGenericChange(t, first, api.EventSources)
	requireGenericChange(t, second, api.EventSources)
}
