package httpapi

import (
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/api"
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
