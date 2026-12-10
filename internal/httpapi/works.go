package httpapi

import (
	"net/http"
	"strconv"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func (s *server) workRoutes(user route) {
	user("GET /api/v1/library/works", s.libraryWorks)
	user("GET /api/v1/works", s.workForManga)
	user("POST /api/v1/works", s.createWork)
	user("GET /api/v1/works/{id}", s.work)
	user("PUT /api/v1/works/{id}", s.replaceWork)
	user("DELETE /api/v1/works/{id}", s.deleteWork)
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
	out := api.WorkLibrary{Categories: toAPICategories(cats), Entries: make([]api.WorkLibraryEntry, len(items))}
	for i, it := range items {
		out.Entries[i] = api.WorkLibraryEntry{
			Work: toAPIWork(it.Work),
			LibraryEntry: api.LibraryEntry{
				MangaSummary: toAPISummary(it.MangaSummary),
				AddedAt:      it.AddedAt,
				Categories:   ids(it.Categories),
			},
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *server) workForManga(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.URL.Query().Get("mangaId"), 10, 64)
	if err != nil || id <= 0 {
		return badRequest("mangaId must be a positive ID")
	}
	work, err := s.DB.WorkForManga(r.Context(), currentUser(r).ID, model.MangaID(id))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toAPIWork(work))
	return nil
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
	writeJSON(w, http.StatusOK, toAPIWork(work))
	return nil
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
	work, changed, err := s.DB.SaveWork(r.Context(), uid, id, req.Revision, model.MangaID(req.PrimaryMangaID), typed[model.MangaID](req.MangaIDs))
	if err != nil {
		return err
	}
	if changed {
		s.changed(uid, nil, api.EventLibrary)
	}
	writeJSON(w, http.StatusOK, toAPIWork(work))
	return nil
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
	changed, err := s.DB.DeleteWork(r.Context(), uid, model.WorkID(id), revision)
	if err != nil {
		return err
	}
	if changed {
		s.changed(uid, nil, api.EventLibrary)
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
