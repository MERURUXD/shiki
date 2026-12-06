package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/sources"
)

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
