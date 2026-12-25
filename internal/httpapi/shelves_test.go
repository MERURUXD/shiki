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
