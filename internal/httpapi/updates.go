package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
)

const jobLibraryUpdate = "library.update"

func (s *server) updateRoutes(user route) {
	user("POST /api/v1/library/update", s.updateLibrary)
	user("GET /api/v1/library/update", s.libraryUpdateStatus)
	user("GET /api/v1/updates", s.updates)
	user("GET /api/v1/updates/forecasts", s.updateForecasts)
	user("POST /api/v1/manga/{id}/migrate", s.migrate)
}

// migrate refreshes a non-local target outside the write transaction, and then
// copies the caller's data over in one.
func (s *server) migrate(w http.ResponseWriter, r *http.Request) error {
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
	if err := s.checkLocalManga(r, []model.MangaID{from, to}); err != nil {
		return err
	}
	if _, err := s.DB.Manga(r.Context(), from); err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.DB.CheckWorkMigration(r.Context(), uid, from, to); err != nil {
		return err
	}
	toLocal, err := s.localMedia(r, to, 0)
	if err != nil {
		return err
	}
	if !toLocal {
		m, err := s.manager()
		if err != nil {
			return err
		}
		if _, err := m.Refresh(r.Context(), to); err != nil {
			return err
		}
	}
	res, err := s.DB.MigrateManga(r.Context(), uid, from, to, req.RemoveOld)
	if err != nil {
		return err
	}
	s.changed(uid, []model.MangaID{from, to}, api.EventLibrary, api.EventManga)
	s.changed(uid, nil, api.EventMeta)
	return writeJSON(w, http.StatusOK, api.MigrateResult{MangaID: int64(from), TargetID: int64(to),
		Matched: res.Matched, MarkedRead: res.MarkedRead, Unmatched: res.Unmatched})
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
		rep, err := s.updateManga(ctx, m, ids, progress, req.CategoryID == nil, uid)
		if err != nil {
			return nil, err
		}
		return updateResult(rep, skipped), nil
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusAccepted, s.toAPIJob(j))
}

// UpdateEveryLibrary runs the scheduled update of ids as a "library.update"
// job every user sees, records that every library was checked, and returns
// when the update ends.
func (h *Handler) UpdateEveryLibrary(ctx context.Context, ids []model.MangaID) (sources.UpdateReport, error) {
	s := h.s
	m, err := s.manager()
	if err != nil {
		return sources.UpdateReport{}, err
	}
	var rep sources.UpdateReport
	j, err := s.jobs.Run(ctx, jobs.Everyone, jobLibraryUpdate, func(ctx context.Context, progress func(int, int)) (any, error) {
		var err error
		if rep, err = s.updateManga(ctx, m, ids, progress, true); err != nil {
			return nil, err
		}
		// Every user sees this job, and the manga are all users' libraries
		// together: which failed is for the log, not for each user.
		out := updateResult(rep, 0)
		out.Failed = []api.LibraryUpdateFailure{}
		return out, nil
	})
	if err == nil && j.State != jobs.Succeeded {
		err = errors.New(j.Err)
	}
	return rep, err
}

// updateManga is a library update, scheduled or asked for. When it covered
// whole libraries and checked every manga, it records the libraries of
// users, every user when none, as checked.
func (s *server) updateManga(ctx context.Context, m *sources.Manager, ids []model.MangaID, progress func(int, int),
	whole bool, users ...model.UserID) (sources.UpdateReport, error) {
	rep, err := m.UpdateManga(ctx, ids, progress)
	if err == nil && whole && len(rep.Failed) == 0 && rep.Unavailable == 0 {
		err = s.DB.SetLibraryUpdated(ctx, time.Now(), users...)
	}
	return rep, err
}

func updateResult(rep sources.UpdateReport, skipped int) api.LibraryUpdateResult {
	out := api.LibraryUpdateResult{Refreshed: rep.Refreshed, NewChapters: rep.NewChapters, Skipped: skipped,
		Unavailable: rep.Unavailable, FailedCount: len(rep.Failed), Failed: make([]api.LibraryUpdateFailure, len(rep.Failed))}
	for i, f := range rep.Failed {
		out.Failed[i] = api.LibraryUpdateFailure{MangaID: int64(f.Manga.ID), Title: f.Manga.Title, Error: f.Err}
	}
	return out
}

// libraryUpdateStatus tells when the caller's library was last checked and
// which library updates the caller sees running: their own and the
// scheduled one.
func (s *server) libraryUpdateStatus(w http.ResponseWriter, r *http.Request) error {
	u := currentUser(r)
	uid := u.ID
	at, err := s.DB.LibraryUpdated(r.Context(), uid)
	if err != nil {
		return err
	}
	out := api.LibraryUpdateStatus{Running: []api.Job{}}
	if !at.IsZero() {
		at = at.UTC()
		out.LastUpdatedAt = &at
	}
	for _, j := range s.jobs.ListFor(uid, u.Role == model.RoleAdmin) {
		if j.Kind == jobLibraryUpdate && j.State == jobs.Running {
			out.Running = append(out.Running, s.toAPIJob(j))
		}
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) updates(w http.ResponseWriter, r *http.Request) error {
	limit, at, ch, err := pageQuery(r)
	if err != nil {
		return err
	}
	entries, next, err := s.DB.UpdatesExcludingSource(r.Context(), currentUser(r).ID, store.UpdateCursor{FetchedAt: at, Chapter: model.ChapterID(ch)}, limit, s.excludedSource(r))
	if err != nil {
		return err
	}
	out := api.UpdatesPage{Entries: make([]api.UpdateEntry, 0, len(entries)), Next: cursor(next.FetchedAt, int64(next.Chapter))}
	for _, e := range entries {
		if s.hiddenSource(r, e.Manga.SourceID) {
			continue
		}
		out.Entries = append(out.Entries, api.UpdateEntry{Manga: toAPIManga(e.Manga), Chapter: toAPIChapter(e.Chapter, e.State)})
	}
	return writeJSON(w, http.StatusOK, out)
}
