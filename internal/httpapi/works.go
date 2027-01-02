package httpapi

import (
	"net/http"
	"slices"
	"strconv"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func (s *server) workRoutes(user route) {
	user("GET /api/v1/shelves", s.shelves)
	user("POST /api/v1/shelves", s.saveShelf)
	user("POST /api/v1/shelves/evaluate", s.shelves)
	user("POST /api/v1/shelves/preview", s.previewShelf)
	user("PUT /api/v1/shelves/{id}", s.saveShelf)
	user("DELETE /api/v1/shelves/{id}", s.deleteShelf)
	user("PUT /api/v1/shelves/{id}/overrides", s.setShelfOverrides)
	user("GET /api/v1/library/works", s.libraryWorks)
	user("POST /api/v1/library/works", s.editWorkLibrary)
	user("GET /api/v1/works", s.workForManga)
	user("POST /api/v1/works", s.createWork)
	user("GET /api/v1/works/{id}", s.work)
	user("PUT /api/v1/works/{id}", s.replaceWork)
	user("DELETE /api/v1/works/{id}", s.deleteWork)
	user("POST /api/v1/works/{id}/merge", s.mergeWorks)
	user("POST /api/v1/works/{id}/undo-link", s.undoWorkLink)
	user("GET /api/v1/work-marks", s.workMarks)
	user("PUT /api/v1/work-marks", s.setWorkMarks)
}

func (s *server) libraryWorks(w http.ResponseWriter, r *http.Request) error {
	uid := currentUser(r).ID
	cats, err := s.DB.Categories(r.Context(), uid)
	if err != nil {
		return err
	}
	items, err := s.DB.LibraryWorks(r.Context(), uid)
	if err != nil {
		return err
	}
	var hiddenWorks map[model.WorkID]bool
	if excluded := s.excludedSource(r); excluded != 0 {
		workIDs := make([]model.WorkID, 0, len(items))
		for _, it := range items {
			if it.Work.ID != 0 && !s.hiddenSource(r, it.MangaSummary.Manga.SourceID) {
				workIDs = append(workIDs, it.Work.ID)
			}
		}
		hiddenWorks, err = s.DB.WorksInSource(r.Context(), uid, workIDs, excluded)
		if err != nil {
			return err
		}
	}
	out := api.WorkLibrary{Categories: toAPICategories(cats), Entries: make([]api.WorkLibraryEntry, 0, len(items))}
	for _, it := range items {
		if s.hiddenSource(r, it.MangaSummary.Manga.SourceID) || hiddenWorks[it.Work.ID] {
			continue
		}
		out.Entries = append(out.Entries, api.WorkLibraryEntry{
			Work: toAPIWork(it.Work),
			LibraryEntry: api.LibraryEntry{
				MangaSummary: toAPISummary(it.MangaSummary),
				AddedAt:      it.AddedAt,
				Categories:   ids(it.Categories),
			},
		})
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) workForManga(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.URL.Query().Get("mangaId"), 10, 64)
	if err != nil || id <= 0 {
		return badRequest("mangaId must be a positive ID")
	}
	mid := model.MangaID(id)
	if err := s.checkLocalManga(r, []model.MangaID{mid}); err != nil {
		return err
	}
	work, err := s.DB.WorkForManga(r.Context(), currentUser(r).ID, mid)
	if err != nil {
		return err
	}
	if err := s.checkLocalManga(r, work.MangaIDs); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toAPIWork(work))
}

func (s *server) work(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	work, err := s.DB.Work(r.Context(), currentUser(r).ID, model.WorkID(id))
	if err != nil {
		return err
	}
	if err := s.checkLocalManga(r, work.MangaIDs); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toAPIWork(work))
}

func (s *server) createWork(w http.ResponseWriter, r *http.Request) error {
	return s.saveWork(w, r, 0)
}

func (s *server) replaceWork(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	return s.saveWork(w, r, model.WorkID(id))
}

func (s *server) saveWork(w http.ResponseWriter, r *http.Request, id model.WorkID) error {
	var req api.SaveWork
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if id == 0 && req.Revision != 0 {
		return badRequest("omit revision when creating a work")
	}
	if id != 0 && req.Revision <= 0 {
		return badRequest("revision must be positive")
	}
	uid := currentUser(r).ID
	if len(req.MangaIDs) > store.MaxWorkMembers {
		return badRequest("too many members")
	}
	mangaIDs := make([]model.MangaID, 0, len(req.MangaIDs)+1)
	if req.PrimaryMangaID > 0 {
		mangaIDs = append(mangaIDs, model.MangaID(req.PrimaryMangaID))
	}
	for _, mid := range req.MangaIDs {
		if mid > 0 {
			mangaIDs = append(mangaIDs, model.MangaID(mid))
		}
	}
	if id != 0 {
		if err := s.checkLocalWork(r, uid, id); err != nil {
			return err
		}
	}
	if err := s.checkLocalMangaWorks(r, uid, mangaIDs); err != nil {
		return err
	}
	work, changed, err := s.DB.SaveWork(r.Context(), uid, id, req.Revision, model.MangaID(req.PrimaryMangaID), typed[model.MangaID](req.MangaIDs))
	if err != nil {
		return err
	}
	if changed {
		s.changed(uid, nil, api.EventLibrary, api.EventMeta)
	}
	return writeJSON(w, http.StatusOK, toAPIWork(work))
}

func (s *server) deleteWork(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	revision, err := strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
	if err != nil || revision <= 0 {
		return badRequest("revision must be positive")
	}
	uid := currentUser(r).ID
	if err := s.checkLocalWork(r, uid, model.WorkID(id)); err != nil {
		return err
	}
	changed, err := s.DB.DeleteWork(r.Context(), uid, model.WorkID(id), revision)
	if err != nil {
		return err
	}
	if changed {
		s.changed(uid, nil, api.EventLibrary, api.EventMeta)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func toAPIWork(w store.Work) api.Work {
	return api.Work{
		ID:             int64(w.ID),
		Revision:       w.Revision,
		PrimaryMangaID: int64(w.PrimaryMangaID),
		MangaIDs:       ids(w.MangaIDs),
	}
}

func (s *server) workMarks(w http.ResponseWriter, r *http.Request) error {
	groups, values, err := s.DB.WorkMarks(r.Context(), currentUser(r).ID)
	if err != nil {
		return err
	}
	sources, err := s.DB.Sources(r.Context())
	if err != nil {
		return err
	}
	excluded := s.excludedSource(r)
	if excluded != 0 && len(values) > 0 {
		var legacyMangaIDs []model.MangaID
		seenManga := make(map[model.MangaID]bool)
		keyManga := make(map[string]model.MangaID)
		for k := range values {
			if mid, ok := store.LegacyWorkMarkMangaID(model.MetaKey{Scope: model.MetaGlobal, Key: k}); ok {
				keyManga[k] = mid
				if !seenManga[mid] {
					seenManga[mid] = true
					legacyMangaIDs = append(legacyMangaIDs, mid)
				}
			}
		}
		if len(legacyMangaIDs) > 0 {
			hiddenManga, err := s.DB.MangaInSource(r.Context(), legacyMangaIDs, excluded)
			if err != nil {
				return err
			}
			for k, mid := range keyManga {
				if hiddenManga[mid] {
					delete(values, k)
				}
			}
		}
	}
	out := api.WorkMarks{
		Works:         make([]api.WorkMarkGroup, 0, len(groups)),
		Values:        values,
		SourceRatings: make(map[string]string, len(sources)),
		AdultSources:  []int64{},
	}
	for _, source := range sources {
		if s.hiddenSource(r, source.ID) {
			continue
		}
		rating := source.ContentRating
		out.SourceRatings[strconv.FormatInt(int64(source.ID), 10)] = rating
		if rating == model.RatingAdult {
			out.AdultSources = append(out.AdultSources, int64(source.ID))
		}
	}
	for _, g := range groups {
		if excluded != 0 && slices.Contains(g.SourceIDs, excluded) {
			continue
		}
		out.Works = append(out.Works, api.WorkMarkGroup{
			Work: toAPIWork(g.Work), SourceIDs: ids(g.SourceIDs), Values: g.Values,
			HiddenCoverMangaIDs: ids(g.HiddenCoverMangaIDs),
		})
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) setWorkMarks(w http.ResponseWriter, r *http.Request) error {
	var req []api.WorkMarkEdit
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req) > api.MaxBatch {
		return badRequest("too many work marks")
	}
	uid := currentUser(r).ID
	edits := make([]store.WorkMarkEdit, len(req))
	var mangaIDs []model.MangaID
	var workIDs []model.WorkID
	for i, e := range req {
		if e.MangaID > 0 {
			mangaIDs = append(mangaIDs, model.MangaID(e.MangaID))
		}
		if e.WorkID > 0 {
			workIDs = append(workIDs, model.WorkID(e.WorkID))
		}
		edits[i] = store.WorkMarkEdit{MangaID: model.MangaID(e.MangaID), WorkID: model.WorkID(e.WorkID),
			Feature: e.Feature, Previous: e.Previous, Value: e.Value, RequireUnset: e.RequireUnset}
	}
	if err := s.checkLocalMangaWorks(r, uid, mangaIDs); err != nil {
		return err
	}
	if err := s.checkLocalWorks(r, uid, workIDs); err != nil {
		return err
	}
	changed, err := s.DB.SetWorkMarks(r.Context(), uid, edits)
	if err != nil {
		return err
	}
	if changed {
		s.changed(uid, nil, api.EventMeta, api.EventLibrary)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) mergeWorks(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.MergeWorks
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if req.Revision <= 0 || req.OtherID <= 0 || req.OtherRevision <= 0 || id == req.OtherID {
		return badRequest("two distinct works with positive revisions are required")
	}
	uid := currentUser(r).ID
	if err := s.checkLocalWork(r, uid, model.WorkID(id)); err != nil {
		return err
	}
	if err := s.checkLocalWork(r, uid, model.WorkID(req.OtherID)); err != nil {
		return err
	}
	work, err := s.DB.MergeWorks(r.Context(), uid, model.WorkID(id), req.Revision, model.WorkID(req.OtherID), req.OtherRevision)
	if err != nil {
		return err
	}
	s.changed(uid, nil, api.EventLibrary, api.EventMeta)
	return writeJSON(w, http.StatusOK, toAPIWork(work))
}

func (s *server) undoWorkLink(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	revision, err := strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
	if err != nil || revision <= 0 {
		return badRequest("revision must be positive")
	}
	uid := currentUser(r).ID
	if err := s.checkLocalWork(r, uid, model.WorkID(id)); err != nil {
		return err
	}
	if err := s.DB.UndoWorkLink(r.Context(), uid, model.WorkID(id), revision); err != nil {
		return err
	}
	s.changed(uid, nil, api.EventLibrary, api.EventMeta)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) editWorkLibrary(w http.ResponseWriter, r *http.Request) error {
	var req api.WorkLibraryEdit
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.Targets) > maxBatch || len(req.Categories)+len(req.Remove) > maxBatch {
		return badRequest("at most %d library targets and %d category IDs", maxBatch, maxBatch)
	}
	edit := store.WorkLibraryEdit{
		Action:     req.Action,
		Targets:    make([]store.WorkLibraryTarget, len(req.Targets)),
		Categories: typed[model.CategoryID](req.Categories),
		Remove:     typed[model.CategoryID](req.Remove),
	}
	mangaIDs := make([]model.MangaID, 0, len(req.Targets))
	var workIDs []model.WorkID
	for i, target := range req.Targets {
		if target.MangaID > 0 {
			mangaIDs = append(mangaIDs, model.MangaID(target.MangaID))
		}
		if target.WorkID > 0 {
			workIDs = append(workIDs, model.WorkID(target.WorkID))
		}
		edit.Targets[i] = store.WorkLibraryTarget{
			MangaID:  model.MangaID(target.MangaID),
			WorkID:   model.WorkID(target.WorkID),
			Revision: target.Revision,
		}
	}
	uid := currentUser(r).ID
	if err := s.checkLocalMangaWorks(r, uid, mangaIDs); err != nil {
		return err
	}
	if err := s.checkLocalWorks(r, uid, workIDs); err != nil {
		return err
	}
	changed, metaChanged, err := s.DB.EditWorkLibraryWithMeta(r.Context(), uid, edit)
	if err != nil {
		return err
	}
	if len(changed) != 0 {
		s.changed(uid, changed, api.EventLibrary)
		if metaChanged {
			s.changed(uid, nil, api.EventMeta)
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
