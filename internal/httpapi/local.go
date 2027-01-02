package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/localcomic"
	"github.com/MERURUXD/shiki/internal/model"
)

func (s *server) localRoutes(admin route) {
	admin("GET /api/v1/local/roots", s.localRoots)
	admin("POST /api/v1/local/roots", s.addLocalRoot)
	admin("DELETE /api/v1/local/roots/{root}", s.removeLocalRoot)
	admin("POST /api/v1/local/roots/{root}/scan", s.scanLocalRoot)
}

func toLocalRoot(r localcomic.Root) api.LocalRoot {
	return api.LocalRoot{ID: r.ID, Path: r.Path, Offline: r.Offline, Books: r.Books}
}

func (s *server) localRoots(w http.ResponseWriter, r *http.Request) error {
	roots := s.LocalComics.Roots()
	out := make([]api.LocalRoot, len(roots))
	for i, v := range roots {
		out[i] = toLocalRoot(v)
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) adminMangaChanged() {
	s.bus.PublishAdmins(changeEvent(api.EventLibrary, nil))
	s.bus.PublishAdmins(changeEvent(api.EventManga, nil))
}

func (s *server) addLocalRoot(w http.ResponseWriter, r *http.Request) error {
	var req api.AddLocalRoot
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	root, err := s.LocalComics.Add(req.Path)
	if root.SourceCreated {
		s.bus.PublishAdmins(changeEvent(api.EventSources, nil))
	}
	if err != nil {
		if errors.Is(err, localcomic.ErrRoot) {
			return badRequest("directory unavailable or not authorized")
		}
		return err
	}
	return writeJSON(w, http.StatusCreated, toLocalRoot(root))
}

func (s *server) removeLocalRoot(w http.ResponseWriter, r *http.Request) error {
	if err := s.LocalComics.Remove(r.PathValue("root")); err != nil {
		return err
	}
	s.adminMangaChanged()
	w.WriteHeader(http.StatusNoContent)
	return nil
}

const jobLocalScan = "local.scan"

func (s *server) scanLocalRoot(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("root")
	j, err := s.jobs.Start(jobs.Admins, jobLocalScan, func(ctx context.Context, progress func(int, int)) (any, error) {
		res, err := s.LocalComics.Rescan(ctx, id, func(done, failed int) { progress(done+failed, 0) })
		if err == nil || res.Changed {
			// Local books are admin-only, so invalidate admin library and detail
			// streams without broadcasting to ordinary accounts.
			s.adminMangaChanged()
		}
		if err != nil {
			return nil, err
		}
		return api.LocalScanResult{Books: res.Books, Failed: res.Failed}, nil
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusAccepted, s.toAPIJob(j))
}

func (s *server) localSource(id model.SourceID) bool {
	return s.LocalComics != nil && id > 0 && s.LocalComics.SourceID() == id
}

func (s *server) localMedia(r *http.Request, mid model.MangaID, cid model.ChapterID) (bool, error) {
	local, err := s.isLocalContent(r, mid, cid)
	if local && currentUser(r).Role != model.RoleAdmin {
		return false, model.ErrNotFound
	}
	return local, err
}

func (s *server) isLocalContent(r *http.Request, mid model.MangaID, cid model.ChapterID) (bool, error) {
	if s.LocalComics == nil || s.LocalComics.SourceID() == 0 {
		return false, nil
	}
	if cid != 0 {
		ch, err := s.DB.Chapter(r.Context(), cid)
		if err != nil {
			return false, err
		}
		mid = ch.MangaID
	}
	m, err := s.DB.Manga(r.Context(), mid)
	if err != nil {
		return false, err
	}
	return s.localSource(m.SourceID), nil
}

func (s *server) hiddenSource(r *http.Request, id model.SourceID) bool {
	return currentUser(r).Role != model.RoleAdmin && s.localSource(id)
}

func (s *server) excludedSource(r *http.Request) model.SourceID {
	if currentUser(r).Role != model.RoleAdmin && s.LocalComics != nil {
		return s.LocalComics.SourceID()
	}
	return 0
}

// Preserve each endpoint's handling of unknown IDs (for example skipped
// reading reports), but never create state for a hidden catalog entry.
func (s *server) checkLocalState(r *http.Request, mid model.MangaID, cid model.ChapterID) error {
	if currentUser(r).Role == model.RoleAdmin {
		return nil
	}
	local, err := s.isLocalContent(r, mid, cid)
	if errors.Is(err, model.ErrNotFound) {
		return nil
	}
	if local {
		return model.ErrNotFound
	}
	return err
}

func (s *server) checkLocalChapters(r *http.Request, ids []model.ChapterID) error {
	if len(ids) == 0 || currentUser(r).Role == model.RoleAdmin || s.LocalComics == nil {
		return nil
	}
	src := s.LocalComics.SourceID()
	if src == 0 {
		return nil
	}
	local, err := s.DB.HasChaptersInSource(r.Context(), ids, src)
	if err != nil {
		return err
	}
	if local {
		return model.ErrNotFound
	}
	return nil
}

func (s *server) checkLocalManga(r *http.Request, ids []model.MangaID) error {
	if len(ids) == 0 || currentUser(r).Role == model.RoleAdmin || s.LocalComics == nil {
		return nil
	}
	src := s.LocalComics.SourceID()
	if src == 0 {
		return nil
	}
	local, err := s.DB.HasMangaInSource(r.Context(), ids, src)
	if err != nil {
		return err
	}
	if local {
		return model.ErrNotFound
	}
	return nil
}

func (s *server) checkLocalWork(r *http.Request, uid model.UserID, id model.WorkID) error {
	if s.excludedSource(r) == 0 {
		return nil
	}
	work, err := s.DB.Work(r.Context(), uid, id)
	if err != nil {
		return err
	}
	return s.checkLocalManga(r, work.MangaIDs)
}

// checkLocalWorks rejects any work ID belonging to uid that contains a hidden
// local member. Unknown work IDs are ignored so callers preserve their own
// validation and conflict semantics.
func (s *server) checkLocalWorks(r *http.Request, uid model.UserID, ids []model.WorkID) error {
	src := s.excludedSource(r)
	if len(ids) == 0 || src == 0 {
		return nil
	}
	local, err := s.DB.HasWorksInSource(r.Context(), uid, ids, src)
	if err != nil {
		return err
	}
	if local {
		return model.ErrNotFound
	}
	return nil
}

// checkLocalMangaWorks rejects any manga ID that belongs to the hidden local
// source or shares a work (for uid) with a hidden local manga.
func (s *server) checkLocalMangaWorks(r *http.Request, uid model.UserID, ids []model.MangaID) error {
	src := s.excludedSource(r)
	if len(ids) == 0 || src == 0 {
		return nil
	}
	local, err := s.DB.HasMangaOrWorkMembersInSource(r.Context(), uid, ids, src)
	if err != nil {
		return err
	}
	if local {
		return model.ErrNotFound
	}
	return nil
}
