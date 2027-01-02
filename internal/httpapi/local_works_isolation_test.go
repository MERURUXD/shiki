package httpapi

import (
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestLocalWorksIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fix := newLocalBatchFixture(t, false, 6, 1)

	localSrc := fix.lc.SourceID()
	// Add two additional synthetic local books under the local source.
	extraLocal, err := fix.env.db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{
		{URL: "/local/iso/2", Title: "Synthetic Local Book 2"},
		{URL: "/local/iso/3", Title: "Synthetic Local Book 3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	lm1 := fix.localManga
	lm2, lm3 := extraLocal[0].ID, extraLocal[1].ID
	rm1, rm2, rm3, rm4, rm5, rm6 := fix.remoteManga[0], fix.remoteManga[1], fix.remoteManga[2], fix.remoteManga[3], fix.remoteManga[4], fix.remoteManga[5]

	type userFixture struct {
		uid           model.UserID
		mixedWork     store.Work // [rm1 (primary), lm1]
		localOnlyWork store.Work // [lm2 (primary), lm3]
		remoteWorkA   store.Work // [rm2 (primary), rm3]
		remoteWorkB   store.Work // [rm4 (primary), rm5]
		catID         model.CategoryID
		customShelfID int64
		nsfwShelfID   int64
	}

	seedUser := func(uid model.UserID, tok string) userFixture {
		t.Helper()
		// Add manga to library so libraryWorks / editWorkLibrary / shelves have state.
		for _, mid := range []model.MangaID{lm1, lm2, lm3, rm1, rm2, rm3, rm4, rm5, rm6} {
			if err := fix.env.db.AddToLibrary(ctx, uid, mid); err != nil {
				t.Fatalf("AddToLibrary(%d): %v", mid, err)
			}
		}
		cat, err := fix.env.db.CreateCategory(ctx, uid, "IsoCat")
		if err != nil {
			t.Fatal(err)
		}
		// Seed a mixed work (remote primary + local member), a local-only work, and two pure-remote works.
		mixedWork, _, err := fix.env.db.SaveWork(ctx, uid, 0, 0, rm1, []model.MangaID{rm1, lm1})
		if err != nil {
			t.Fatal(err)
		}
		localOnlyWork, _, err := fix.env.db.SaveWork(ctx, uid, 0, 0, lm2, []model.MangaID{lm2, lm3})
		if err != nil {
			t.Fatal(err)
		}
		remoteWorkA, _, err := fix.env.db.SaveWork(ctx, uid, 0, 0, rm2, []model.MangaID{rm2, rm3})
		if err != nil {
			t.Fatal(err)
		}
		remoteWorkB, _, err := fix.env.db.SaveWork(ctx, uid, 0, 0, rm4, []model.MangaID{rm4, rm5})
		if err != nil {
			t.Fatal(err)
		}
		// Seed work marks and a legacy local mark.
		if _, err := fix.env.db.SetWorkMarks(ctx, uid, []store.WorkMarkEdit{
			{MangaID: rm1, WorkID: mixedWork.ID, Feature: "nsfw", Value: "1"},
			{MangaID: lm2, WorkID: localOnlyWork.ID, Feature: "nsfw", Value: "1"},
			{MangaID: rm2, WorkID: remoteWorkA.ID, Feature: "favorite", Value: "1001"},
		}); err != nil {
			t.Fatal(err)
		}
		// Re-seed link undo record for mixedWork by merging/creating another or saving with undo;
		// SetWorkMarks invalidates workLinkKey, so create a fresh link undo via SaveWork (adding a member)
		// or re-create a link undo record directly on mixedWork after SetWorkMarks.
		// Specifically, test both mixedWork and remoteWorkA having active undo records:
		mixedWork, err = fix.env.db.Work(ctx, uid, mixedWork.ID)
		if err != nil {
			t.Fatal(err)
		}
		// Create a custom smart shelf and locate the built-in nsfw shelf.
		var customShelf api.Shelf
		fix.env.want(http.StatusOK, http.MethodPost, "/api/v1/shelves", tok, api.SaveShelf{
			Name:  "LocalWorkIsoShelf",
			Match: "all",
			Rules: []api.ShelfRule{{Field: "unread", Op: "gte", Number: 99999}},
		}, &customShelf)
		var shelves []api.ShelfResult
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/shelves", tok, nil, &shelves)
		var nsfwShelfID int64
		for _, sh := range shelves {
			if sh.Shelf.System == "nsfw" {
				nsfwShelfID = sh.Shelf.ID
				break
			}
		}
		if nsfwShelfID == 0 {
			t.Fatal("nsfw system shelf not found")
		}
		return userFixture{
			uid:           uid,
			mixedWork:     mixedWork,
			localOnlyWork: localOnlyWork,
			remoteWorkA:   remoteWorkA,
			remoteWorkB:   remoteWorkB,
			catID:         cat.ID,
			customShelfID: customShelf.ID,
			nsfwShelfID:   nsfwShelfID,
		}
	}

	uf := seedUser(fix.regularUser.ID, fix.userToken)
	af := seedUser(fix.adminUser.ID, fix.adminToken)

	// Re-establish an undo-link record for uf.mixedWork and uf.remoteWorkA by merging/creating fresh works
	// so undoWorkLink and sukimi.work.link.<id> are both exercised with real store-generated undo records.
	extraRemote, err := fix.env.db.AddBrowsedManga(ctx, func() model.SourceID {
		m, err := fix.env.db.Manga(ctx, rm1)
		if err != nil {
			t.Fatal(err)
		}
		return m.SourceID
	}(), []model.MangaInfo{
		{URL: "/remote/iso/extra1", Title: "Extra Remote 1"},
		{URL: "/remote/iso/extra2", Title: "Extra Remote 2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rmExtra1, rmExtra2 := extraRemote[0].ID, extraRemote[1].ID

	// Add rmExtra1 to uf.mixedWork so uf.mixedWork has a real workLinkUndo containing Previous=[rm1, lm1].
	uf.mixedWork, _, err = fix.env.db.SaveWork(ctx, uf.uid, uf.mixedWork.ID, uf.mixedWork.Revision, rm1, []model.MangaID{rm1, lm1, rmExtra1})
	if err != nil {
		t.Fatal(err)
	}
	// Add rmExtra2 to uf.remoteWorkA so uf.remoteWorkA has a pure-remote workLinkUndo.
	uf.remoteWorkA, _, err = fix.env.db.SaveWork(ctx, uf.uid, uf.remoteWorkA.ID, uf.remoteWorkA.Revision, rm2, []model.MangaID{rm2, rm3, rmExtra2})
	if err != nil {
		t.Fatal(err)
	}

	// Same for admin so admin can exercise undo-link on a mixed work.
	af.mixedWork, _, err = fix.env.db.SaveWork(ctx, af.uid, af.mixedWork.ID, af.mixedWork.Revision, rm1, []model.MangaID{rm1, lm1, rmExtra1})
	if err != nil {
		t.Fatal(err)
	}

	// Also seed a legacy local mark for uf to ensure GET /api/v1/work-marks doesn't leak it in Values.
	if err := fix.env.db.SetMeta(ctx, uf.uid, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: fmt.Sprintf("sukimi.nsfw.m.%d", lm1)}: "1",
	}); err != nil {
		t.Fatal(err)
	}

	wantNotFound := func(t *testing.T, method, path, tok string, body any) {
		t.Helper()
		var apiErr api.Error
		fix.env.want(http.StatusNotFound, method, path, tok, body, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("%s %s code = %q, want %q", method, path, apiErr.Code, api.CodeNotFound)
		}
	}

	// 1. Read endpoints: libraryWorks, workForManga, work, workMarks.
	t.Run("read_isolation", func(t *testing.T) {
		// GET /api/v1/library/works must omit pure-local and mixed works for non-admin.
		var lib api.WorkLibrary
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/library/works", fix.userToken, nil, &lib)
		for _, entry := range lib.Entries {
			if entry.Work.ID == int64(uf.mixedWork.ID) || entry.Work.ID == int64(uf.localOnlyWork.ID) {
				t.Fatalf("libraryWorks leaked hidden work %d: %+v", entry.Work.ID, entry)
			}
			for _, mid := range entry.Work.MangaIDs {
				if mid == int64(lm1) || mid == int64(lm2) || mid == int64(lm3) {
					t.Fatalf("libraryWorks leaked local manga %d in entry %+v", mid, entry)
				}
			}
		}
		if !slices.ContainsFunc(lib.Entries, func(e api.WorkLibraryEntry) bool { return e.Work.ID == int64(uf.remoteWorkA.ID) }) {
			t.Fatalf("libraryWorks missing pure remote work %d", uf.remoteWorkA.ID)
		}

		// GET /api/v1/works?mangaId= returns 404 for local manga AND remote member of mixed work.
		wantNotFound(t, http.MethodGet, fmt.Sprintf("/api/v1/works?mangaId=%d", lm1), fix.userToken, nil)
		wantNotFound(t, http.MethodGet, fmt.Sprintf("/api/v1/works?mangaId=%d", rm1), fix.userToken, nil)
		var gotRemoteWork api.Work
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/works?mangaId=%d", rm2), fix.userToken, nil, &gotRemoteWork)
		if gotRemoteWork.ID != int64(uf.remoteWorkA.ID) {
			t.Fatalf("workForManga(rm2) = %+v, want work %d", gotRemoteWork, uf.remoteWorkA.ID)
		}

		// GET /api/v1/works/{id} returns 404 for mixed and local-only works; 200 for pure remote.
		wantNotFound(t, http.MethodGet, fmt.Sprintf("/api/v1/works/%d", uf.mixedWork.ID), fix.userToken, nil)
		wantNotFound(t, http.MethodGet, fmt.Sprintf("/api/v1/works/%d", uf.localOnlyWork.ID), fix.userToken, nil)
		var gotByID api.Work
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/works/%d", uf.remoteWorkA.ID), fix.userToken, nil, &gotByID)
		if gotByID.ID != int64(uf.remoteWorkA.ID) {
			t.Fatalf("work(remoteWorkA) = %+v", gotByID)
		}

		// GET /api/v1/work-marks omits mixed & local-only works, local source IDs, and local legacy keys.
		var marks api.WorkMarks
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/work-marks", fix.userToken, nil, &marks)
		for _, g := range marks.Works {
			if g.Work.ID == int64(uf.mixedWork.ID) || g.Work.ID == int64(uf.localOnlyWork.ID) {
				t.Fatalf("workMarks leaked hidden work %d: %+v", g.Work.ID, g)
			}
			if slices.Contains(g.SourceIDs, int64(localSrc)) {
				t.Fatalf("workMarks leaked local source %d in %+v", localSrc, g)
			}
			for _, mid := range g.Work.MangaIDs {
				if mid == int64(lm1) || mid == int64(lm2) || mid == int64(lm3) {
					t.Fatalf("workMarks leaked local manga %d in %+v", mid, g)
				}
			}
		}
		if _, leaked := marks.Values[fmt.Sprintf("sukimi.nsfw.m.%d", lm1)]; leaked {
			t.Fatalf("workMarks leaked local legacy key in Values: %+v", marks.Values)
		}
		if !slices.ContainsFunc(marks.Works, func(g api.WorkMarkGroup) bool { return g.Work.ID == int64(uf.remoteWorkA.ID) }) {
			t.Fatalf("workMarks missing pure remote work %d", uf.remoteWorkA.ID)
		}
	})

	// 2. Write endpoints: saveWork (create & replace), deleteWork, mergeWorks, undoWorkLink.
	t.Run("write_isolation", func(t *testing.T) {
		beforeMixed, err := fix.env.db.Work(ctx, uf.uid, uf.mixedWork.ID)
		if err != nil {
			t.Fatal(err)
		}
		beforeLocal, err := fix.env.db.Work(ctx, uf.uid, uf.localOnlyWork.ID)
		if err != nil {
			t.Fatal(err)
		}

		// POST /api/v1/works using rm1 (primary of existing mixed work) -> 404.
		wantNotFound(t, http.MethodPost, "/api/v1/works", fix.userToken, api.SaveWork{
			PrimaryMangaID: int64(rm1),
			MangaIDs:       []int64{int64(rm1), int64(rm6)},
		})

		// PUT /api/v1/works/{mixedWork} with only remote mangaIds (attempt to strip lm1) -> 404.
		wantNotFound(t, http.MethodPut, fmt.Sprintf("/api/v1/works/%d", uf.mixedWork.ID), fix.userToken, api.SaveWork{
			Revision:       uf.mixedWork.Revision,
			PrimaryMangaID: int64(rm1),
			MangaIDs:       []int64{int64(rm1), int64(rmExtra1)},
		})

		// DELETE /api/v1/works/{mixedWork} and {localOnlyWork} -> 404.
		wantNotFound(t, http.MethodDelete, fmt.Sprintf("/api/v1/works/%d?revision=%d", uf.mixedWork.ID, uf.mixedWork.Revision), fix.userToken, nil)
		wantNotFound(t, http.MethodDelete, fmt.Sprintf("/api/v1/works/%d?revision=%d", uf.localOnlyWork.ID, uf.localOnlyWork.Revision), fix.userToken, nil)

		// POST /api/v1/works/{id}/merge when either target or other is mixed/local -> 404.
		wantNotFound(t, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/merge", uf.mixedWork.ID), fix.userToken, api.MergeWorks{
			Revision:      uf.mixedWork.Revision,
			OtherID:       int64(uf.remoteWorkB.ID),
			OtherRevision: uf.remoteWorkB.Revision,
		})
		wantNotFound(t, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/merge", uf.remoteWorkB.ID), fix.userToken, api.MergeWorks{
			Revision:      uf.remoteWorkB.Revision,
			OtherID:       int64(uf.mixedWork.ID),
			OtherRevision: uf.mixedWork.Revision,
		})

		// POST /api/v1/works/{mixedWork}/undo-link -> 404.
		wantNotFound(t, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/undo-link?revision=%d", uf.mixedWork.ID, uf.mixedWork.Revision), fix.userToken, nil)

		// Verify DB state of mixedWork and localOnlyWork is completely unchanged.
		afterMixed, err := fix.env.db.Work(ctx, uf.uid, uf.mixedWork.ID)
		if err != nil {
			t.Fatalf("mixedWork disappeared: %v", err)
		}
		if afterMixed.Revision != beforeMixed.Revision || !slices.Equal(afterMixed.MangaIDs, beforeMixed.MangaIDs) {
			t.Fatalf("mixedWork mutated: before=%+v after=%+v", beforeMixed, afterMixed)
		}
		afterLocal, err := fix.env.db.Work(ctx, uf.uid, uf.localOnlyWork.ID)
		if err != nil {
			t.Fatalf("localOnlyWork disappeared: %v", err)
		}
		if afterLocal.Revision != beforeLocal.Revision || !slices.Equal(afterLocal.MangaIDs, beforeLocal.MangaIDs) {
			t.Fatalf("localOnlyWork mutated: before=%+v after=%+v", beforeLocal, afterLocal)
		}
	})

	// 3. Fan-out write endpoints: setWorkMarks, editWorkLibrary, setShelfOverrides.
	t.Run("fanout_write_isolation", func(t *testing.T) {
		// PUT /api/v1/work-marks targeting rm1 (remote member of mixedWork) -> 404.
		wantNotFound(t, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{
			{MangaID: int64(rm1), WorkID: int64(uf.mixedWork.ID), Feature: "later", Value: "5001"},
		})
		// Also reject when only WorkID is mixedWork (even with unrelated remote MangaID).
		wantNotFound(t, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{
			{MangaID: int64(rm6), WorkID: int64(uf.mixedWork.ID), Feature: "later", Value: "5002"},
		})

		// POST /api/v1/library/works targeting rm1 (remove & add category) -> 404 and lm1 stays in library.
		wantNotFound(t, http.MethodPost, "/api/v1/library/works", fix.userToken, api.WorkLibraryEdit{
			Action: "remove",
			Targets: []api.WorkLibraryTarget{
				{MangaID: int64(rm1), WorkID: int64(uf.mixedWork.ID), Revision: uf.mixedWork.Revision},
			},
		})
		wantNotFound(t, http.MethodPost, "/api/v1/library/works", fix.userToken, api.WorkLibraryEdit{
			Action:     "add",
			Categories: []int64{int64(uf.catID)},
			Targets: []api.WorkLibraryTarget{
				{MangaID: int64(rm1), WorkID: int64(uf.mixedWork.ID), Revision: uf.mixedWork.Revision},
			},
		})
		// Verify lm1 is still in library and not added to catID.
		entries, err := fix.env.db.Library(ctx, uf.uid)
		if err != nil {
			t.Fatal(err)
		}
		var foundLM1 bool
		for _, e := range entries {
			if e.MangaID == lm1 {
				foundLM1 = true
				if slices.Contains(e.Categories, uf.catID) {
					t.Fatalf("lm1 unexpectedly added to category %d via mixed work fan-out", uf.catID)
				}
			}
		}
		if !foundLM1 {
			t.Fatalf("lm1 was removed from library via mixed work fan-out")
		}

		// PUT /api/v1/shelves/{customShelf}/overrides targeting rm1 -> 404, no override written for lm1.
		wantNotFound(t, http.MethodPut, fmt.Sprintf("/api/v1/shelves/%d/overrides", uf.customShelfID), fix.userToken, api.ShelfOverrides{
			MangaIDs: []int64{int64(rm1)},
			Mode:     store.ShelfInclude,
		})
		// PUT /api/v1/shelves/{nsfwShelf}/overrides targeting rm1 -> 404.
		wantNotFound(t, http.MethodPut, fmt.Sprintf("/api/v1/shelves/%d/overrides", uf.nsfwShelfID), fix.userToken, api.ShelfOverrides{
			MangaIDs: []int64{int64(rm1)},
			Mode:     store.ShelfExclude,
		})
		// Verify smart_shelf_override has no row for lm1.
		shelves, err := fix.env.db.ShelvesForDevice(ctx, uf.uid, store.ShelfScope{})
		if err != nil {
			t.Fatal(err)
		}
		for _, sh := range shelves {
			if sh.Shelf.ID == uf.customShelfID && slices.Contains(sh.Included, lm1) {
				t.Fatalf("lm1 received custom shelf override via mixed work fan-out")
			}
		}
	})

	// 4. Global link undo metadata filtering via HTTP.
	t.Run("link_undo_meta_isolation", func(t *testing.T) {
		var linkMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta?scope=global&prefix=sukimi.work.link.", fix.userToken, nil, &linkMeta)
		mixedKey := fmt.Sprintf("sukimi.work.link.%d", uf.mixedWork.ID)
		localOnlyKey := fmt.Sprintf("sukimi.work.link.%d", uf.localOnlyWork.ID)
		remoteKey := fmt.Sprintf("sukimi.work.link.%d", uf.remoteWorkA.ID)
		var sawRemote bool
		for _, e := range linkMeta.Entries {
			if e.Key == mixedKey || e.Key == localOnlyKey {
				t.Fatalf("non-admin link undo meta leaked hidden record: %+v", e)
			}
			if e.Key == remoteKey {
				sawRemote = true
			}
		}
		if !sawRemote {
			t.Fatalf("non-admin link undo meta missing pure remote record %q: %+v", remoteKey, linkMeta.Entries)
		}
	})

	// 5. Regression: pure-remote operations for non-admin still work normally.
	t.Run("non_admin_pure_remote_regression", func(t *testing.T) {
		fix.env.want(http.StatusNoContent, http.MethodPut, "/api/v1/work-marks", fix.userToken, []api.WorkMarkEdit{
			{MangaID: int64(rm2), WorkID: int64(uf.remoteWorkA.ID), Feature: "later", Value: "6001"},
		}, nil)
		fix.env.want(http.StatusNoContent, http.MethodPut, fmt.Sprintf("/api/v1/shelves/%d/overrides", uf.customShelfID), fix.userToken, api.ShelfOverrides{
			MangaIDs: []int64{int64(rm2)},
			Mode:     store.ShelfInclude,
		}, nil)
		fix.env.want(http.StatusNoContent, http.MethodPost, "/api/v1/library/works", fix.userToken, api.WorkLibraryEdit{
			Action:     "add",
			Categories: []int64{int64(uf.catID)},
			Targets: []api.WorkLibraryTarget{
				{MangaID: int64(rm2), WorkID: int64(uf.remoteWorkA.ID), Revision: uf.remoteWorkA.Revision},
			},
		}, nil)
		var curA api.Work
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/works/%d", uf.remoteWorkA.ID), fix.userToken, nil, &curA)
		var merged api.Work
		fix.env.want(http.StatusOK, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/merge", curA.ID), fix.userToken, api.MergeWorks{
			Revision:      curA.Revision,
			OtherID:       int64(uf.remoteWorkB.ID),
			OtherRevision: uf.remoteWorkB.Revision,
		}, &merged)
		fix.env.want(http.StatusNoContent, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/undo-link?revision=%d", merged.ID, merged.Revision), fix.userToken, nil, nil)
	})

	// 6. Regression: admin can read, mutate, undo, override, and list link-undo meta for mixed & local works.
	t.Run("admin_mixed_and_local_regression", func(t *testing.T) {
		var w api.Work
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/works/%d", af.mixedWork.ID), fix.adminToken, nil, &w)
		fix.env.want(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/works?mangaId=%d", lm1), fix.adminToken, nil, &w)
		var lib api.WorkLibrary
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/library/works", fix.adminToken, nil, &lib)
		if !slices.ContainsFunc(lib.Entries, func(e api.WorkLibraryEntry) bool { return e.Work.ID == int64(af.mixedWork.ID) }) {
			t.Fatalf("admin libraryWorks missing mixedWork %d", af.mixedWork.ID)
		}
		var marks api.WorkMarks
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/work-marks", fix.adminToken, nil, &marks)
		if !slices.ContainsFunc(marks.Works, func(g api.WorkMarkGroup) bool { return g.Work.ID == int64(af.mixedWork.ID) }) {
			t.Fatalf("admin workMarks missing mixedWork %d", af.mixedWork.ID)
		}
		var linkMeta api.MetaList
		fix.env.want(http.StatusOK, http.MethodGet, "/api/v1/meta?scope=global&prefix=sukimi.work.link.", fix.adminToken, nil, &linkMeta)
		mixedKey := fmt.Sprintf("sukimi.work.link.%d", af.mixedWork.ID)
		if !slices.ContainsFunc(linkMeta.Entries, func(e api.MetaEntry) bool { return e.Key == mixedKey }) {
			t.Fatalf("admin link undo meta missing %q", mixedKey)
		}
		fix.env.want(http.StatusNoContent, http.MethodPut, fmt.Sprintf("/api/v1/shelves/%d/overrides", af.customShelfID), fix.adminToken, api.ShelfOverrides{
			MangaIDs: []int64{int64(rm1)},
			Mode:     store.ShelfInclude,
		}, nil)
		fix.env.want(http.StatusNoContent, http.MethodPost, fmt.Sprintf("/api/v1/works/%d/undo-link?revision=%d", af.mixedWork.ID, af.mixedWork.Revision), fix.adminToken, nil, nil)
		fix.env.want(http.StatusNoContent, http.MethodDelete, fmt.Sprintf("/api/v1/works/%d?revision=%d", af.localOnlyWork.ID, af.localOnlyWork.Revision), fix.adminToken, nil, nil)
	})
}
