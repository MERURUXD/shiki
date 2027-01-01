package httpapi

import (
	"net/http"
	"strconv"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/tracking"
)

func (s *server) workTrackingRoutes(user route) {
	user("GET /api/v1/works/{id}/tracks", s.workTracks)
	user("POST /api/v1/works/{id}/tracks", s.bindWorkTrack)
	user("PATCH /api/v1/works/{id}/tracks/{tracker}/{entry}", s.patchWorkTrack)
	user("POST /api/v1/works/{id}/tracks/{tracker}/{entry}/refresh", s.refreshWorkTrack)
	user("POST /api/v1/works/{id}/tracks/{tracker}/{entry}/progress", s.advanceWorkTrack)
	user("DELETE /api/v1/works/{id}/tracks/{tracker}/{entry}", s.unbindWorkTrack)
}

func toAPIWorkTrack(r tracking.WorkRecord) api.WorkTrack {
	return api.WorkTrack{Track: toAPITrack(r.Record), MangaIDs: ids(r.MangaIDs)}
}

// workEntry reads the work, tracker and entry a request names.
func workEntry(r *http.Request) (model.WorkID, model.TrackerID, int64, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return 0, 0, 0, err
	}
	tracker, err := pathID(r, "tracker")
	if err != nil {
		return 0, 0, 0, err
	}
	entry, err := pathID(r, "entry")
	if err != nil {
		return 0, 0, 0, err
	}
	return model.WorkID(id), model.TrackerID(tracker), entry, nil
}

func (s *server) workTracks(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.checkLocalWork(r, uid, model.WorkID(id)); err != nil {
		return err
	}
	recs, err := s.Tracking.WorkRecords(r.Context(), uid, model.WorkID(id))
	if err != nil {
		return err
	}
	out := api.WorkTracks{Tracks: make([]api.WorkTrack, 0, len(recs))}
	for _, rec := range recs {
		out.Tracks = append(out.Tracks, toAPIWorkTrack(rec))
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) writtenWorkTrack(w http.ResponseWriter, uid model.UserID, rec tracking.WorkRecord, err error) error {
	if err != nil {
		return err
	}
	s.changed(uid, rec.MangaIDs, api.EventManga)
	return writeJSON(w, http.StatusOK, toAPIWorkTrack(rec))
}

func (s *server) bindWorkTrack(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.WorkTrackBind
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.checkLocalWork(r, uid, model.WorkID(id)); err != nil {
		return err
	}
	rec, err := s.Tracking.BindWork(r.Context(), uid, model.WorkID(id), model.TrackerID(req.TrackerID), req.RemoteID, req.Private, req.LastChapterRead)
	return s.writtenWorkTrack(w, uid, rec, err)
}

func (s *server) patchWorkTrack(w http.ResponseWriter, r *http.Request) error {
	id, tracker, entry, err := workEntry(r)
	if err != nil {
		return err
	}
	var req api.TrackPatch
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	p := tracking.Patch{Status: req.Status, LastChapterRead: req.LastChapterRead, Score: req.Score, Private: req.Private}
	if p.StartedAt, err = parseDay("startDate", req.StartDate); err != nil {
		return err
	}
	if p.FinishedAt, err = parseDay("finishDate", req.FinishDate); err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.checkLocalWork(r, uid, id); err != nil {
		return err
	}
	rec, err := s.Tracking.UpdateWork(r.Context(), uid, id, tracker, entry, p)
	return s.writtenWorkTrack(w, uid, rec, err)
}

func (s *server) refreshWorkTrack(w http.ResponseWriter, r *http.Request) error {
	id, tracker, entry, err := workEntry(r)
	if err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.checkLocalWork(r, uid, id); err != nil {
		return err
	}
	rec, err := s.Tracking.RefreshWork(r.Context(), uid, id, tracker, entry)
	return s.writtenWorkTrack(w, uid, rec, err)
}

func (s *server) advanceWorkTrack(w http.ResponseWriter, r *http.Request) error {
	id, tracker, entry, err := workEntry(r)
	if err != nil {
		return err
	}
	var req api.TrackProgress
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.checkLocalWork(r, uid, id); err != nil {
		return err
	}
	rec, err := s.Tracking.AdvanceWork(r.Context(), uid, id, tracker, entry, req.LastChapterRead)
	return s.writtenWorkTrack(w, uid, rec, err)
}

// unbindWorkTrack forgets the binding; ?remote=true also removes the entry
// from the caller's list on trackers that allow it.
func (s *server) unbindWorkTrack(w http.ResponseWriter, r *http.Request) error {
	id, tracker, entry, err := workEntry(r)
	if err != nil {
		return err
	}
	remote := false
	if v := r.URL.Query().Get("remote"); v != "" {
		if remote, err = strconv.ParseBool(v); err != nil {
			return badRequest("bad remote")
		}
	}
	uid := currentUser(r).ID
	if err := s.checkLocalWork(r, uid, id); err != nil {
		return err
	}
	members, err := s.Tracking.UnbindWork(r.Context(), uid, id, tracker, entry, remote)
	if err != nil {
		return err
	}
	s.changed(uid, members, api.EventManga)
	w.WriteHeader(http.StatusNoContent)
	return nil
}
