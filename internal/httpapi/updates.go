package httpapi

import (
	"context"
	"net/http"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

const jobLibraryUpdate = "library.update"

func (s *server) updateRoutes(user route) {
	user("POST /api/v1/library/update", s.updateLibrary)
	user("GET /api/v1/updates", s.updates)
	user("POST /api/v1/manga/{id}/migrate", s.migrate)
}

// migrate refreshes the target, outside the write transaction, and then
// copies the caller's data over in one.
func (s *server) migrate(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.MigrateRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	from, to := model.MangaID(id), model.MangaID(req.TargetID)
	if from == to {
		return badRequest("targetId must be another manga")
	}
	if _, err := s.DB.Manga(r.Context(), from); err != nil {
		return err
	}
	if _, err := m.Refresh(r.Context(), to); err != nil {
		return err
	}
	res, err := s.DB.MigrateManga(r.Context(), currentUser(r).ID, from, to, req.RemoveOld)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, api.MigrateResult{MangaID: int64(from), TargetID: int64(to),
		Matched: res.Matched, MarkedRead: res.MarkedRead, Unmatched: res.Unmatched})
	return nil
}

// updateLibrary refreshes the caller's library, or one category of it, as
// a job. The manga are shared, so the new chapters reach every user who
// follows them.
func (s *server) updateLibrary(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	var req api.LibraryUpdateRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	uid := currentUser(r).ID
	ids, skipped, err := s.Settings.LibraryUpdateTargets(r.Context(), uid, (*model.CategoryID)(req.CategoryID))
	if err != nil {
		return err
	}
	j, err := s.jobs.Start(uid, jobLibraryUpdate, func(ctx context.Context, progress func(int, int)) (any, error) {
		rep, err := m.UpdateManga(ctx, ids, progress)
		if err != nil {
			return nil, err
		}
		out := api.LibraryUpdateResult{Refreshed: rep.Refreshed, NewChapters: rep.NewChapters, Skipped: skipped,
			Unavailable: rep.Unavailable, Failed: make([]api.LibraryUpdateFailure, len(rep.Failed))}
		for i, f := range rep.Failed {
			out.Failed[i] = api.LibraryUpdateFailure{MangaID: int64(f.Manga.ID), Title: f.Manga.Title, Error: f.Err}
		}
		return out, nil
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, s.toAPIJob(j))
	return nil
}

func (s *server) updates(w http.ResponseWriter, r *http.Request) error {
	limit, at, ch, err := pageQuery(r)
	if err != nil {
		return err
	}
	entries, next, err := s.DB.Updates(r.Context(), currentUser(r).ID, store.UpdateCursor{FetchedAt: at, Chapter: ch}, limit)
	if err != nil {
		return err
	}
	out := api.UpdatesPage{Entries: make([]api.UpdateEntry, len(entries)), Next: cursor(next.FetchedAt, next.Chapter)}
	for i, e := range entries {
		out.Entries[i] = api.UpdateEntry{Manga: toAPIManga(e.Manga), Chapter: toAPIChapter(e.Chapter, e.State)}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
