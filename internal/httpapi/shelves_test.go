package httpapi

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/model"
)

func TestSetShelfOverridesBatchContract(t *testing.T) {
	t.Parallel()
	h := newSSEHarness(t)
	m1, _ := h.e.seedManga("fictional-shelf-batch-1", 1)

	h.e.want(http.StatusNoContent, "PUT", fmt.Sprintf("/api/v1/library/%d", m1), h.reader, nil, nil)
	h.expectEvents("add to library", ev(api.EventLibrary, m1))

	var shelf api.Shelf
	h.e.want(http.StatusOK, "POST", "/api/v1/shelves", h.reader, api.SaveShelf{
		Name:  "Fictional Batch Shelf",
		Match: "all",
		Rules: []api.ShelfRule{{Field: "unread", Op: "gte", Number: 100000}},
	}, &shelf)
	h.expectEvents("create shelf", ev(api.EventLibrary))

	overridesPath := fmt.Sprintf("/api/v1/shelves/%d/overrides", shelf.ID)
	h.e.want(http.StatusNoContent, "PUT", overridesPath, h.reader, api.ShelfOverrides{
		MangaIDs: []int64{m1},
		Mode:     "include",
	}, nil)
	h.expectEvents("seed include override", ev(api.EventLibrary), ev(api.EventMeta))

	findShelf := func() api.ShelfResult {
		t.Helper()
		var all []api.ShelfResult
		h.e.want(http.StatusOK, "GET", "/api/v1/shelves", h.reader, nil, &all)
		for _, s := range all {
			if s.ID == shelf.ID {
				return s
			}
		}
		t.Fatalf("shelf %d not found in %+v", shelf.ID, all)
		return api.ShelfResult{}
	}

	// Empty mangaIds with valid modes returns 204, leaves overrides unchanged, and emits no SSE events.
	for _, ids := range [][]int64{{}, nil} {
		for _, mode := range []string{"include", "exclude", "clear"} {
			h.e.want(http.StatusNoContent, "PUT", overridesPath, h.reader, api.ShelfOverrides{
				MangaIDs: ids,
				Mode:     mode,
			}, nil)
			h.expectEvents(fmt.Sprintf("empty mangaIds len=%d mode=%s", len(ids), mode))
		}
	}
	if got := findShelf(); !slices.Equal(got.Included, []int64{m1}) || len(got.Excluded) != 0 {
		t.Fatalf("empty batch altered overrides = %+v", got)
	}

	// Empty mangaIds with invalid mode still returns 400 invalid.
	var apiErr api.Error
	h.e.want(http.StatusBadRequest, "PUT", overridesPath, h.reader, api.ShelfOverrides{
		MangaIDs: []int64{},
		Mode:     "pin",
	}, &apiErr)
	if apiErr.Code != api.CodeInvalid {
		t.Fatalf("empty mangaIds + bad mode code = %q, want %q", apiErr.Code, api.CodeInvalid)
	}

	// Invalid path id with empty mangaIds still returns 400 invalid.
	for _, badID := range []string{"0", "-1", "abc"} {
		apiErr = api.Error{}
		h.e.want(http.StatusBadRequest, "PUT", fmt.Sprintf("/api/v1/shelves/%s/overrides", badID), h.reader, api.ShelfOverrides{
			MangaIDs: []int64{},
			Mode:     "include",
		}, &apiErr)
		if apiErr.Code != api.CodeInvalid {
			t.Fatalf("bad path id %q + empty mangaIds code = %q, want %q", badID, apiErr.Code, api.CodeInvalid)
		}
	}

	// Non-empty list with non-positive manga IDs returns 400 invalid.
	for _, badBatch := range [][]int64{{0}, {-1}, {m1, 0}} {
		apiErr = api.Error{}
		h.e.want(http.StatusBadRequest, "PUT", overridesPath, h.reader, api.ShelfOverrides{
			MangaIDs: badBatch,
			Mode:     "include",
		}, &apiErr)
		if apiErr.Code != api.CodeInvalid {
			t.Fatalf("non-positive batch %v code = %q, want %q", badBatch, apiErr.Code, api.CodeInvalid)
		}
	}

	// Exactly api.MaxBatch positive IDs succeeds with 204.
	exactBatch := make([]int64, api.MaxBatch)
	for i := range exactBatch {
		exactBatch[i] = int64(i + 1)
	}
	h.e.want(http.StatusNoContent, "PUT", overridesPath, h.reader, api.ShelfOverrides{
		MangaIDs: exactBatch,
		Mode:     "include",
	}, nil)
	h.expectEvents("maxBatch exact", ev(api.EventLibrary), ev(api.EventMeta))

	// api.MaxBatch + 1 positive IDs fails with 400 invalid and emits no SSE events.
	overBatch := append(exactBatch, int64(api.MaxBatch+1))
	apiErr = api.Error{}
	h.e.want(http.StatusBadRequest, "PUT", overridesPath, h.reader, api.ShelfOverrides{
		MangaIDs: overBatch,
		Mode:     "include",
	}, &apiErr)
	if apiErr.Code != api.CodeInvalid {
		t.Fatalf("maxBatch+1 code = %q, want %q", apiErr.Code, api.CodeInvalid)
	}
	h.expectEvents("maxBatch+1 rejected")
}

func TestPresetRestoreRevalidatesShelvesHTTP(t *testing.T) {
	t.Parallel()
	h := newSSEHarness(t)
	m1, _ := h.e.seedManga("fictional-preset-http-1", 1)

	h.e.want(http.StatusNoContent, "PUT", fmt.Sprintf("/api/v1/library/%d", m1), h.reader, nil, nil)

	var favShelf api.Shelf
	h.e.want(http.StatusOK, "POST", "/api/v1/shelves", h.reader, api.SaveShelf{
		Name:  "Fictional Fav HTTP",
		Match: "all",
		Rules: []api.ShelfRule{{Field: "favorite", Op: "is"}},
	}, &favShelf)

	var laterShelf api.Shelf
	h.e.want(http.StatusOK, "POST", "/api/v1/shelves", h.reader, api.SaveShelf{
		Name:  "Fictional Later IsNot HTTP",
		Match: "all",
		Rules: []api.ShelfRule{{Field: "later", Op: "isNot"}},
	}, &laterShelf)

	var cats []api.Category
	h.e.want(http.StatusOK, "GET", "/api/v1/categories", h.reader, nil, &cats)
	for _, c := range cats {
		if c.Preset == "favorite" || c.Preset == "later" {
			h.e.want(http.StatusNoContent, "DELETE", fmt.Sprintf("/api/v1/categories/%d", c.ID), h.reader, nil, nil)
		}
	}

	findShelf := func(id int64) api.ShelfResult {
		t.Helper()
		var all []api.ShelfResult
		h.e.want(http.StatusOK, "GET", "/api/v1/shelves", h.reader, nil, &all)
		for _, s := range all {
			if s.ID == id {
				return s
			}
		}
		t.Fatalf("shelf %d not found in %+v", id, all)
		return api.ShelfResult{}
	}

	blockedFav := findShelf(favShelf.ID)
	blockedLater := findShelf(laterShelf.ID)
	if blockedFav.BackgroundBlock != "missingCategory" || len(blockedFav.Matched) != 0 || blockedFav.Revision != favShelf.Revision+1 {
		t.Fatalf("blocked fav shelf = %+v, want missingCategory and rev %d", blockedFav, favShelf.Revision+1)
	}
	if blockedLater.BackgroundBlock != "missingCategory" || len(blockedLater.Matched) != 0 || blockedLater.Revision != laterShelf.Revision+1 {
		t.Fatalf("blocked later shelf = %+v, want missingCategory and rev %d", blockedLater, laterShelf.Revision+1)
	}

	var restored []api.Category
	h.e.want(http.StatusOK, "POST", "/api/v1/categories/presets/restore", h.reader, nil, &restored)
	var restoredFavID int64
	for _, c := range restored {
		if c.Preset == "favorite" {
			restoredFavID = c.ID
		}
	}
	if restoredFavID == 0 {
		t.Fatalf("restored categories missing favorite: %+v", restored)
	}

	h.e.want(http.StatusNoContent, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", m1), h.reader, api.SetCategories{
		CategoryIDs: []int64{restoredFavID},
	}, nil)

	gotFav := findShelf(favShelf.ID)
	gotLater := findShelf(laterShelf.ID)
	if gotFav.BackgroundBlock != "" || gotFav.Revision != blockedFav.Revision+1 || !slices.Equal(gotFav.Matched, []int64{m1}) || len(gotFav.Unknown) != 0 {
		t.Fatalf("restored fav shelf = %+v, want unblocked rev %d matched [%d]", gotFav, blockedFav.Revision+1, m1)
	}
	if gotLater.BackgroundBlock != "" || gotLater.Revision != blockedLater.Revision+1 || !slices.Equal(gotLater.Matched, []int64{m1}) || len(gotLater.Unknown) != 0 {
		t.Fatalf("restored later shelf = %+v, want unblocked rev %d matched [%d]", gotLater, blockedLater.Revision+1, m1)
	}

	// GET /api/v1/shelves and POST /api/v1/shelves/preview must agree.
	for _, s := range []api.ShelfResult{gotFav, gotLater} {
		var preview api.ShelfPreview
		h.e.want(http.StatusOK, "POST", "/api/v1/shelves/preview", h.reader, api.PreviewShelf{
			ID:    s.ID,
			Match: s.Match,
			Rules: s.Rules,
		}, &preview)
		if !slices.Equal(s.Matched, preview.Matched) || !slices.Equal(s.Unknown, preview.Unknown) {
			t.Fatalf("shelf %q GET/preview mismatch: get=(%v,%v) preview=(%v,%v)", s.Name, s.Matched, s.Unknown, preview.Matched, preview.Unknown)
		}
		if len(preview.Rules) != 1 || preview.Rules[0].Missing {
			t.Fatalf("shelf %q preview rules = %+v, want missing=false", s.Name, preview.Rules)
		}
	}

	// Stale pre-restore revision must return 409 Conflict; refreshed revision succeeds with 200 OK.
	staleReq := blockedFav.SaveShelf
	staleReq.Name = "Stale Client Save"
	var apiErr api.Error
	h.e.want(http.StatusConflict, "PUT", fmt.Sprintf("/api/v1/shelves/%d", favShelf.ID), h.reader, staleReq, &apiErr)
	if apiErr.Code != api.CodeConflict {
		t.Fatalf("stale save code = %q, want %q", apiErr.Code, api.CodeConflict)
	}

	freshReq := gotFav.SaveShelf
	freshReq.Name = "Refreshed Client Save"
	var saved api.Shelf
	h.e.want(http.StatusOK, "PUT", fmt.Sprintf("/api/v1/shelves/%d", favShelf.ID), h.reader, freshReq, &saved)
	if saved.Revision != gotFav.Revision+1 {
		t.Fatalf("saved revision = %d, want %d", saved.Revision, gotFav.Revision+1)
	}
}

func TestShelfDeviceRequest(t *testing.T) {
	t.Parallel()
	f := newLocalBatchFixture(t, false, 1, 1)
	e := f.env
	remote := int64(f.remoteChaps[0])
	hidden := int64(f.localChapters[0])
	rules := []api.ShelfRule{{Field: "downloaded", Op: "gte", Number: 1}}
	for _, path := range []string{"/api/v1/shelves/evaluate", "/api/v1/shelves/preview"} {
		t.Run(path, func(t *testing.T) {
			body := map[string]any{}
			if path == "/api/v1/shelves/preview" {
				body["match"], body["rules"] = "all", rules
			}
			request := func(status int, token string, chapters []int64) {
				t.Helper()
				body["deviceChapterIds"] = chapters
				if got := e.call("POST", path, token, body, nil); got != status {
					t.Fatalf("%s with %d chapters: status=%d, want %d", path, len(chapters), got, status)
				}
			}
			request(401, "", []int64{remote})
			request(200, f.userToken, nil)
			request(200, f.userToken, []int64{})
			request(400, f.userToken, []int64{remote, 0})
			request(400, f.userToken, []int64{-1})
			request(200, f.userToken, slices.Repeat([]int64{remote}, api.MaxBatch))
			request(400, f.userToken, slices.Repeat([]int64{remote}, api.MaxBatch+1))
			request(404, f.userToken, []int64{remote, hidden})
			request(200, f.adminToken, []int64{remote, hidden})
		})
	}
	e.want(400, "POST", "/api/v1/shelves", f.userToken, map[string]any{
		"name": "No device state", "match": "all", "rules": rules, "deviceChapterIds": []int64{remote},
	}, nil)
}

func TestShelfDeviceHiddenMembers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newLocalBatchFixture(t, false, 1, 1)
	e := f.env
	uid, remote := f.regularUser.ID, f.remoteManga[0]
	// Simulate membership saved before the local source became hidden.
	for _, mid := range []model.MangaID{remote, f.localManga} {
		if err := e.db.AddToLibrary(ctx, uid, mid); err != nil {
			t.Fatal(err)
		}
	}
	req := api.PreviewShelf{Match: "all", Rules: []api.ShelfRule{{Field: "downloaded", Op: "eq", Number: 1}},
		DeviceChapterIDs: []int64{int64(f.remoteChaps[0])}}
	var saved api.Shelf
	e.want(200, "POST", "/api/v1/shelves", f.userToken, api.SaveShelf{Name: "Visible", Match: req.Match, Rules: req.Rules}, &saved)
	check := func(want []int64) {
		t.Helper()
		var draft api.ShelfPreview
		e.want(200, "POST", "/api/v1/shelves/preview", f.userToken, req, &draft)
		if !slices.Equal(draft.Matched, want) || len(draft.Unknown) != 0 || draft.Rules[0].Matched != len(want) {
			t.Fatalf("preview = %+v, want %v", draft, want)
		}
		var results []api.ShelfResult
		e.want(200, "POST", "/api/v1/shelves/evaluate", f.userToken, api.EvaluateShelves{DeviceChapterIDs: req.DeviceChapterIDs}, &results)
		i := slices.IndexFunc(results, func(r api.ShelfResult) bool { return r.ID == saved.ID })
		if i < 0 || !slices.Equal(results[i].Matched, want) || len(results[i].Unknown) != 0 {
			t.Fatalf("shelves = %+v, want %v", results, want)
		}
	}
	members := []model.MangaID{remote, f.localManga}
	w, _, err := e.db.SaveWork(ctx, uid, 0, 0, remote, members)
	if err != nil {
		t.Fatal(err)
	}
	check([]int64{int64(remote)})
	if _, _, err := e.db.SaveWork(ctx, uid, w.ID, w.Revision, f.localManga, members); err != nil {
		t.Fatal(err)
	}
	check(nil)
}

func TestShelvesForDevice(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, nil)
	admin, _ := e.twoUsers()
	login := func() *client.Client {
		t.Helper()
		c := client.NewInProcess(e.h)
		if _, err := c.Login(ctx, "reader", "reader-pass"); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c, peer := login(), login()
	primary, _ := e.seedManga("primary", 1)
	alt, versions := e.seedManga("alternate", 1)
	started, read := e.seedManga("started", 1)
	excluded, blocked := e.seedManga("excluded", 1)
	empty, _ := e.seedManga("empty", 0)
	for _, mid := range []int64{primary, started, excluded, empty} {
		if err := c.AddToLibrary(ctx, mid); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.CreateWork(ctx, api.SaveWork{PrimaryMangaID: primary, MangaIDs: []int64{primary, alt}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PatchChapters(ctx, api.PatchChapters{ChapterIDs: read, Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	req := api.PreviewShelf{Match: "all", Rules: []api.ShelfRule{
		{Field: "downloaded", Op: "gte", Number: 1}, {Field: "started", Op: "isNot"},
	}, DeviceChapterIDs: []int64{versions[0], read[0], blocked[0], 999999}}
	draft, err := c.PreviewShelf(ctx, req)
	if err != nil || !slices.Equal(draft.Matched, []int64{excluded, primary}) || !slices.Equal(draft.Unknown, []int64{empty}) {
		t.Fatalf("new shelf: %+v, %v", draft, err)
	}
	saved, err := c.CreateShelf(ctx, api.SaveShelf{Name: "Device", Match: req.Match, Rules: req.Rules})
	if err != nil || saved.BackgroundBlock != "downloadDependent" {
		t.Fatalf("save: %+v, %v", saved, err)
	}
	if err := c.SetShelfOverrides(ctx, saved.ID, api.ShelfOverrides{Mode: "exclude", MangaIDs: []int64{excluded}}); err != nil {
		t.Fatal(err)
	}
	req.ID = saved.ID
	preview, err := c.PreviewShelf(ctx, req)
	want := api.ShelfPreview{UnverifiedDownloads: []int64{}, Matched: []int64{primary}, Unknown: []int64{empty}, Excluded: []int64{excluded},
		Rules: []api.ShelfRulePreview{{Matched: 3, Unknown: 1, Without: ptr(1)}, {Matched: 2, Unknown: 1, Without: ptr(2)}}}
	if err != nil || !reflect.DeepEqual(preview, want) {
		t.Fatalf("edit preview: %+v, %v, want %+v", preview, err, want)
	}
	check := func(session *client.Client, chapters, matched []int64) {
		t.Helper()
		results, err := session.ShelvesForDevice(ctx, chapters)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(results, func(r api.ShelfResult) bool { return r.ID == saved.ID })
		if i < 0 || !slices.Equal(results[i].Matched, matched) || !slices.Equal(results[i].Unknown, want.Unknown) ||
			!slices.Equal(results[i].Excluded, want.Excluded) || results[i].Revision != saved.Revision {
			t.Fatalf("device %v: %+v, want matched=%v unknown=%v", chapters, results, matched, want.Unknown)
		}
	}
	check(c, req.DeviceChapterIDs, want.Matched)
	check(peer, blocked, nil)
	check(c, nil, nil)
	check(peer, []int64{}, nil)
	e.want(404, "POST", "/api/v1/shelves/preview", admin, req, nil)
	if downloads, err := e.db.Downloads(ctx); err != nil || len(downloads) != 0 {
		t.Fatalf("evaluation persisted downloads: %+v, %v", downloads, err)
	}
}
