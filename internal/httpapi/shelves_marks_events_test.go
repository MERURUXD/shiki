package httpapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

type sseHarness struct {
	t      *testing.T
	e      *env
	reader string
	other  string
	// Two concurrent SSE subscribers for the same reader account plus one for an unrelated user.
	peerA   <-chan api.Event
	peerB   <-chan api.Event
	otherCh <-chan api.Event
}

func newSSEHarness(t *testing.T) *sseHarness {
	t.Helper()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	subscribe := func(name, pass string) <-chan api.Event {
		t.Helper()
		c := client.NewInProcess(e.h)
		if _, err := c.Login(ctx, name, pass); err != nil {
			t.Fatalf("login %s: %v", name, err)
		}
		ch, err := c.Events(ctx)
		if err != nil {
			t.Fatalf("subscribe %s: %v", name, err)
		}
		return ch
	}

	return &sseHarness{
		t:       t,
		e:       e,
		reader:  reader,
		other:   admin,
		peerA:   subscribe("reader", "reader-pass"),
		peerB:   subscribe("reader", "reader-pass"),
		otherCh: subscribe("admin", "admin-pass-1"),
	}
}

func (h *sseHarness) nextEvent(name string, ch <-chan api.Event) api.Event {
	h.t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			h.t.Fatalf("%s: event stream closed unexpectedly", name)
		}
		return ev
	case <-time.After(3 * time.Second):
		h.t.Fatalf("%s: timed out waiting for SSE event", name)
		return api.Event{}
	}
}

// expectEvents asserts that both same-user peers receive the exact ordered
// change events (verified with a sentinel event to catch stray/extra events),
// and that the unrelated user receives nothing.
func (h *sseHarness) expectEvents(label string, want ...api.Event) {
	h.t.Helper()
	// Emit a sentinel meta write on an unrelated key so we can deterministically
	// detect both missing events and unexpected extra events without sleeping.
	h.e.want(204, "PUT", "/api/v1/meta", h.reader, api.MetaList{
		Entries: []api.MetaEntry{{MetaKey: api.MetaKey{Scope: "global", Key: "test.sentinel"}, Value: label}},
	}, nil)

	expected := append(slices.Clone(want), api.Event{Type: api.EventMeta, Changed: &api.Changed{}})
	for _, peer := range []struct {
		name string
		ch   <-chan api.Event
	}{{"peerA", h.peerA}, {"peerB", h.peerB}} {
		var got []api.Event
		for range len(expected) {
			got = append(got, h.nextEvent(label+"/"+peer.name, peer.ch))
		}
		for i, w := range expected {
			g := got[i]
			if g.Type != w.Type {
				h.t.Fatalf("%s (%s): event[%d] type = %q, want %q (all got: %+v)", label, peer.name, i, g.Type, w.Type, got)
			}
			if w.Changed != nil {
				if g.Changed == nil {
					h.t.Fatalf("%s (%s): event[%d] Changed is nil", label, peer.name, i)
				}
				if !slices.Equal(g.Changed.MangaIDs, w.Changed.MangaIDs) {
					h.t.Fatalf("%s (%s): event[%d] MangaIDs = %v, want %v", label, peer.name, i, g.Changed.MangaIDs, w.Changed.MangaIDs)
				}
			}
		}
	}

	// Verify strict per-user isolation: unrelated user must not receive any event.
	select {
	case leaked, ok := <-h.otherCh:
		if ok {
			h.t.Fatalf("%s: cross-user SSE leak to unrelated user: %+v", label, leaked)
		}
	default:
	}
}

func (h *sseHarness) presetIDs() map[string]int64 {
	h.t.Helper()
	var cats []api.Category
	h.e.want(200, "GET", "/api/v1/categories", h.reader, nil, &cats)
	out := make(map[string]int64, len(cats))
	for _, c := range cats {
		if c.Preset != "" {
			out[c.Preset] = c.ID
		}
	}
	return out
}

func ev(typ string, mangaIDs ...int64) api.Event {
	return api.Event{Type: typ, Changed: &api.Changed{MangaIDs: mangaIDs}}
}

func TestSymmetricSSEWorkMarks(t *testing.T) {
	t.Parallel()
	h := newSSEHarness(t)
	m1, _ := h.e.seedManga("fictional-marks-1", 1)

	h.e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", m1), h.reader, nil, nil)
	h.expectEvents("add to library", ev(api.EventLibrary, m1))

	// 1. favorite, later, nsfw, tags all emit both EventMeta and EventLibrary.
	cases := []struct {
		name  string
		edits []api.WorkMarkEdit
	}{
		{"set favorite", []api.WorkMarkEdit{{MangaID: m1, Feature: "favorite", Value: "1001"}}},
		{"set later", []api.WorkMarkEdit{{MangaID: m1, Feature: "later", Value: "1002"}}},
		{"set nsfw", []api.WorkMarkEdit{{MangaID: m1, Feature: "nsfw", Value: "1"}}},
		{"set tags", []api.WorkMarkEdit{{MangaID: m1, Feature: "tags", Value: `{"add":["sci-fi"]}`}}},
	}
	for _, tc := range cases {
		h.e.want(204, "PUT", "/api/v1/work-marks", h.reader, tc.edits, nil)
		h.expectEvents(tc.name, ev(api.EventMeta), ev(api.EventLibrary))
	}

	// 2. Idempotent no-op must emit nothing.
	h.e.want(204, "PUT", "/api/v1/work-marks", h.reader, []api.WorkMarkEdit{
		{MangaID: m1, Feature: "nsfw", Previous: "1", Value: "1"},
	}, nil)
	h.expectEvents("idempotent setWorkMarks")

	// 3. Conflict error must emit nothing.
	h.e.want(409, "PUT", "/api/v1/work-marks", h.reader, []api.WorkMarkEdit{
		{MangaID: m1, Feature: "nsfw", Previous: "0", Value: ""},
	}, nil)
	h.expectEvents("conflict setWorkMarks")

	// 4. Dismissed preset skipped write must emit nothing.
	presets := h.presetIDs()
	h.e.want(204, "DELETE", fmt.Sprintf("/api/v1/categories/%d", presets["later"]), h.reader, nil, nil)
	h.expectEvents("delete later preset", ev(api.EventLibrary), ev(api.EventMeta))

	h.e.want(204, "PUT", "/api/v1/work-marks", h.reader, []api.WorkMarkEdit{
		{MangaID: m1, Feature: "later", Value: "2000"},
	}, nil)
	h.expectEvents("dismissed later preset no-op")
}

func TestSymmetricSSEMetaWrites(t *testing.T) {
	t.Parallel()
	h := newSSEHarness(t)
	m1, _ := h.e.seedManga("fictional-meta-1", 1)

	var custom api.Category
	h.e.want(201, "POST", "/api/v1/categories", h.reader, api.CategoryRequest{Name: "CustomShelf"}, &custom)
	h.expectEvents("create custom category", ev(api.EventLibrary))

	// Global legacy mark keys and NSFW override keys trigger EventMeta + EventLibrary on both set and delete.
	crossDomainGlobalKeys := []struct {
		name string
		key  string
		val  string
	}{
		{"legacy favorite", fmt.Sprintf("sukimi.favorite.%d", m1), "111"},
		{"legacy later", fmt.Sprintf("sukimi.later.%d", m1), "222"},
		{"legacy nsfw manga", fmt.Sprintf("sukimi.nsfw.m.%d", m1), "1"},
		{"legacy nsfw category", fmt.Sprintf("sukimi.nsfw.c.%d", custom.ID), "1"},
		{"legacy nsfw source", "sukimi.nsfw.s.1", "1"},
		{"legacy tags", fmt.Sprintf("sukimi.tags.%d", m1), `{"add":["action"]}`},
	}
	for _, tc := range crossDomainGlobalKeys {
		k := api.MetaKey{Scope: "global", Key: tc.key}
		h.e.want(204, "PUT", "/api/v1/meta", h.reader, api.MetaList{
			Entries: []api.MetaEntry{{MetaKey: k, Value: tc.val}},
		}, nil)
		h.expectEvents("setMeta "+tc.name, ev(api.EventMeta), ev(api.EventLibrary))

		h.e.want(204, "POST", "/api/v1/meta/delete", h.reader, api.MetaDelete{Keys: []api.MetaKey{k}}, nil)
		h.expectEvents("deleteMeta "+tc.name, ev(api.EventMeta), ev(api.EventLibrary))
	}

	// MetaCategory + sukimi.shelf promotes a category to discarded preset on setMeta.
	shelfKey := api.MetaKey{Scope: "category", Target: custom.ID, Key: "sukimi.shelf"}
	h.e.want(204, "PUT", "/api/v1/meta", h.reader, api.MetaList{
		Entries: []api.MetaEntry{{MetaKey: shelfKey, Value: "1"}},
	}, nil)
	h.expectEvents("setMeta category sukimi.shelf", ev(api.EventMeta), ev(api.EventLibrary))

	// Ordinary unrelated meta keys must only emit EventMeta (no library reload noise).
	ordinaryKey := api.MetaKey{Scope: "global", Key: "sukimi.pref.theme"}
	h.e.want(204, "PUT", "/api/v1/meta", h.reader, api.MetaList{
		Entries: []api.MetaEntry{{MetaKey: ordinaryKey, Value: "dark"}},
	}, nil)
	h.expectEvents("setMeta ordinary key", ev(api.EventMeta))

	h.e.want(204, "POST", "/api/v1/meta/delete", h.reader, api.MetaDelete{Keys: []api.MetaKey{ordinaryKey}}, nil)
	h.expectEvents("deleteMeta ordinary key", ev(api.EventMeta))
}

func TestSymmetricSSECategoryAndWorkLibraryWrites(t *testing.T) {
	t.Parallel()
	h := newSSEHarness(t)
	m1, _ := h.e.seedManga("fictional-cat-1", 1)
	m2, _ := h.e.seedManga("fictional-cat-2", 1)

	h.e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", m1), h.reader, nil, nil)
	h.expectEvents("add m1", ev(api.EventLibrary, m1))
	h.e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", m2), h.reader, nil, nil)
	h.expectEvents("add m2", ev(api.EventLibrary, m2))

	presets := h.presetIDs()
	favID := presets["favorite"]

	var customA, customB api.Category
	h.e.want(201, "POST", "/api/v1/categories", h.reader, api.CategoryRequest{Name: "CustomA"}, &customA)
	h.expectEvents("create CustomA", ev(api.EventLibrary))
	h.e.want(201, "POST", "/api/v1/categories", h.reader, api.CategoryRequest{Name: "CustomB"}, &customB)
	h.expectEvents("create CustomB", ev(api.EventLibrary))

	// setMangaCategories: pure custom category -> only EventLibrary.
	h.e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", m1), h.reader, api.SetCategories{
		CategoryIDs: []int64{customA.ID},
	}, nil)
	h.expectEvents("setMangaCategories custom only", ev(api.EventLibrary, m1))

	// setMangaCategories: adding favorite preset -> EventLibrary + EventMeta.
	h.e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", m1), h.reader, api.SetCategories{
		CategoryIDs: []int64{customA.ID, favID},
	}, nil)
	h.expectEvents("setMangaCategories add preset", ev(api.EventLibrary, m1), ev(api.EventMeta))

	// setMangaCategories: replacing with customA (removing existing favorite preset) -> EventLibrary + EventMeta.
	h.e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", m1), h.reader, api.SetCategories{
		CategoryIDs: []int64{customA.ID},
	}, nil)
	h.expectEvents("setMangaCategories remove existing preset", ev(api.EventLibrary, m1), ev(api.EventMeta))

	// changeCategories: pure custom -> only EventLibrary.
	h.e.want(204, "POST", "/api/v1/library/categories", h.reader, api.ChangeCategories{
		MangaIDs: []int64{m1}, Add: []int64{customB.ID}, Remove: []int64{customA.ID},
	}, nil)
	h.expectEvents("changeCategories custom only", ev(api.EventLibrary, m1))

	// changeCategories: add preset -> EventLibrary + EventMeta.
	h.e.want(204, "POST", "/api/v1/library/categories", h.reader, api.ChangeCategories{
		MangaIDs: []int64{m1}, Add: []int64{favID},
	}, nil)
	h.expectEvents("changeCategories add preset", ev(api.EventLibrary, m1), ev(api.EventMeta))

	// changeCategories: remove preset -> EventLibrary + EventMeta.
	h.e.want(204, "POST", "/api/v1/library/categories", h.reader, api.ChangeCategories{
		MangaIDs: []int64{m1}, Remove: []int64{favID},
	}, nil)
	h.expectEvents("changeCategories remove preset", ev(api.EventLibrary, m1), ev(api.EventMeta))

	// editWorkLibrary: custom only -> only EventLibrary.
	h.e.want(204, "POST", "/api/v1/library/works", h.reader, api.WorkLibraryEdit{
		Action:     "set",
		Targets:    []api.WorkLibraryTarget{{MangaID: m2}},
		Categories: []int64{customA.ID},
	}, nil)
	h.expectEvents("editWorkLibrary set custom only", ev(api.EventLibrary, m2))

	// editWorkLibrary: add preset -> EventLibrary + EventMeta.
	h.e.want(204, "POST", "/api/v1/library/works", h.reader, api.WorkLibraryEdit{
		Action:     "change",
		Targets:    []api.WorkLibraryTarget{{MangaID: m2}},
		Categories: []int64{favID},
	}, nil)
	h.expectEvents("editWorkLibrary change add preset", ev(api.EventLibrary, m2), ev(api.EventMeta))

	// editWorkLibrary: set replacing existing preset with custom only -> EventLibrary + EventMeta.
	h.e.want(204, "POST", "/api/v1/library/works", h.reader, api.WorkLibraryEdit{
		Action:     "set",
		Targets:    []api.WorkLibraryTarget{{MangaID: m2}},
		Categories: []int64{customB.ID},
	}, nil)
	h.expectEvents("editWorkLibrary set remove existing preset", ev(api.EventLibrary, m2), ev(api.EventMeta))

	// deleteCategory: custom without category meta -> only EventLibrary.
	h.e.want(204, "DELETE", fmt.Sprintf("/api/v1/categories/%d", customA.ID), h.reader, nil, nil)
	h.expectEvents("deleteCategory custom without meta", ev(api.EventLibrary))

	// deleteCategory: custom with category meta -> EventLibrary + EventMeta.
	h.e.want(204, "PUT", "/api/v1/meta", h.reader, api.MetaList{
		Entries: []api.MetaEntry{{MetaKey: api.MetaKey{Scope: "category", Target: customB.ID, Key: "note"}, Value: "v"}},
	}, nil)
	h.expectEvents("set category meta on CustomB", ev(api.EventMeta))

	h.e.want(204, "DELETE", fmt.Sprintf("/api/v1/categories/%d", customB.ID), h.reader, nil, nil)
	h.expectEvents("deleteCategory custom with meta", ev(api.EventLibrary), ev(api.EventMeta))

	// deleteCategory: preset -> EventLibrary + EventMeta.
	h.e.want(204, "DELETE", fmt.Sprintf("/api/v1/categories/%d", favID), h.reader, nil, nil)
	h.expectEvents("deleteCategory preset", ev(api.EventLibrary), ev(api.EventMeta))

	// restorePresets -> EventLibrary + EventMeta.
	h.e.want(200, "POST", "/api/v1/categories/presets/restore", h.reader, nil, nil)
	h.expectEvents("restorePresets", ev(api.EventLibrary), ev(api.EventMeta))
}

func TestSymmetricSSEWorkGroupings(t *testing.T) {
	t.Parallel()
	h := newSSEHarness(t)
	m1, _ := h.e.seedManga("fictional-work-1", 1)
	m2, _ := h.e.seedManga("fictional-work-2", 1)
	m3, _ := h.e.seedManga("fictional-work-3", 1)
	m4, _ := h.e.seedManga("fictional-work-4", 1)

	// saveWork (create) -> EventLibrary + EventMeta.
	var w1 api.Work
	h.e.want(200, "POST", "/api/v1/works", h.reader, api.SaveWork{
		PrimaryMangaID: m1, MangaIDs: []int64{m1, m2},
	}, &w1)
	h.expectEvents("saveWork create w1", ev(api.EventLibrary), ev(api.EventMeta))

	// saveWork (exact retry, changed == false) -> no events.
	h.e.want(200, "POST", "/api/v1/works", h.reader, api.SaveWork{
		PrimaryMangaID: m1, MangaIDs: []int64{m1, m2},
	}, &w1)
	h.expectEvents("saveWork idempotent retry")

	// undoWorkLink -> EventLibrary + EventMeta.
	h.e.want(204, "POST", fmt.Sprintf("/api/v1/works/%d/undo-link?revision=%d", w1.ID, w1.Revision), h.reader, nil, nil)
	h.expectEvents("undoWorkLink", ev(api.EventLibrary), ev(api.EventMeta))

	// Recreate w1 and w2, then mergeWorks -> EventLibrary + EventMeta.
	h.e.want(200, "POST", "/api/v1/works", h.reader, api.SaveWork{
		PrimaryMangaID: m1, MangaIDs: []int64{m1, m2},
	}, &w1)
	h.expectEvents("saveWork recreate w1", ev(api.EventLibrary), ev(api.EventMeta))

	var w2 api.Work
	h.e.want(200, "POST", "/api/v1/works", h.reader, api.SaveWork{
		PrimaryMangaID: m3, MangaIDs: []int64{m3, m4},
	}, &w2)
	h.expectEvents("saveWork create w2", ev(api.EventLibrary), ev(api.EventMeta))

	var merged api.Work
	h.e.want(200, "POST", fmt.Sprintf("/api/v1/works/%d/merge", w1.ID), h.reader, api.MergeWorks{
		Revision: w1.Revision, OtherID: w2.ID, OtherRevision: w2.Revision,
	}, &merged)
	h.expectEvents("mergeWorks", ev(api.EventLibrary), ev(api.EventMeta))

	// saveWork (update primary) -> EventLibrary + EventMeta.
	var updated api.Work
	h.e.want(200, "PUT", fmt.Sprintf("/api/v1/works/%d", merged.ID), h.reader, api.SaveWork{
		Revision: merged.Revision, PrimaryMangaID: m2, MangaIDs: merged.MangaIDs,
	}, &updated)
	h.expectEvents("saveWork update", ev(api.EventLibrary), ev(api.EventMeta))

	// deleteWork -> EventLibrary + EventMeta.
	h.e.want(204, "DELETE", fmt.Sprintf("/api/v1/works/%d?revision=%d", updated.ID, updated.Revision), h.reader, nil, nil)
	h.expectEvents("deleteWork", ev(api.EventLibrary), ev(api.EventMeta))
}

func TestSymmetricSSESlowSubscriberBackpressure(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	_, reader := e.twoUsers()
	m1, _ := e.seedManga("fictional-bp-1", 1)

	done := make(chan struct{})
	transport := client.InProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		e.h.ServeHTTP(w, r)
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://shiki.in-process/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+reader)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// Read opening greeting, then intentionally stop reading to simulate a stalled client.
	const greeting = ": ok\n\n"
	buf := make([]byte, len(greeting))
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != greeting {
		t.Fatalf("greeting = %q, err = %v", buf, err)
	}

	// Trigger > 64 events via cross-domain dual-event writes (35 writes * 2 events = 70 > 64).
	prev := ""
	for i := range 35 {
		val := "1"
		if i%2 == 1 {
			val = "0"
		}
		e.want(204, "PUT", "/api/v1/work-marks", reader, []api.WorkMarkEdit{
			{MangaID: m1, Feature: "nsfw", Previous: prev, Value: val},
		}, nil)
		prev = val
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("slow SSE subscriber was not evicted after exceeding 64-event buffer")
	}
}
