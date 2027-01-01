package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/tracking"
)

func (s *server) trackingRoutes(user route) {
	user("GET /api/v1/trackers", s.trackers)
	user("POST /api/v1/trackers/{id}/authorize", s.trackerAuthorize)
	user("POST /api/v1/trackers/{id}/login", s.trackerLogin)
	user("POST /api/v1/trackers/{id}/logout", s.trackerLogout)
	user("GET /api/v1/trackers/{id}/search", s.trackerSearch)
	user("GET /api/v1/tracks", s.tracks)
	user("POST /api/v1/manga/{id}/tracks", s.bindTrack)
	user("PATCH /api/v1/tracks/{id}", s.patchTrack)
	user("POST /api/v1/tracks/{id}/refresh", s.refreshTrack)
	user("DELETE /api/v1/tracks/{id}", s.unbindTrack)
	s.workTrackingRoutes(user)
}

func (s *server) trackers(w http.ResponseWriter, r *http.Request) error {
	states, err := s.Tracking.Trackers(r.Context(), currentUser(r).ID)
	if err != nil {
		return err
	}
	out := make([]api.Tracker, 0, len(states))
	for _, st := range states {
		out = append(out, toAPITracker(st))
	}
	return writeJSON(w, http.StatusOK, out)
}

func toAPITracker(st tracking.State) api.Tracker {
	t := api.Tracker{ID: int64(st.ID), Name: st.Name, AuthURL: st.AuthURL, LoggedIn: st.LoggedIn,
		TokenExpired: st.Expired, Username: st.Username, Scores: st.Scores, Statuses: []api.TrackerStatus{},
		SupportsPrivate: st.Private, SupportsReadingDates: st.ReadingDates, SupportsDeletion: st.Delete}
	for _, s := range st.Statuses {
		t.Statuses = append(t.Statuses, api.TrackerStatus{Value: s.Value, Name: s.Name})
	}
	if t.Scores == nil {
		t.Scores = []string{}
	}
	return t
}

func (s *server) trackerAuthorize(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	if err := decodeOptionalEmptyJSON(w, r); err != nil {
		return err
	}
	authURL, requireState, err := s.Tracking.Authorize(r.Context(), currentUser(r).ID, model.TrackerID(id))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, api.TrackerAuth{AuthURL: authURL, RequireState: requireState})
}

func (s *server) trackerLogin(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.TrackerLogin
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	st, err := s.Tracking.LoginWithOptions(r.Context(), currentUser(r).ID, model.TrackerID(id), req.CallbackURL, req.Token, tracking.LoginOptions{
		RequireState: req.RequireState,
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toAPITracker(st))
}

func (s *server) trackerLogout(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	if err := s.Tracking.Logout(r.Context(), currentUser(r).ID, model.TrackerID(id)); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) trackerSearch(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	res, err := s.Tracking.Search(r.Context(), currentUser(r).ID, model.TrackerID(id), r.URL.Query().Get("q"))
	if err != nil {
		return err
	}
	out := api.TrackSearchResults{Results: make([]api.TrackSearchResult, 0, len(res))}
	for _, x := range res {
		out.Results = append(out.Results, api.TrackSearchResult{RemoteID: x.RemoteID, Title: x.Title, CoverURL: x.CoverURL,
			Summary: x.Summary, PublishingStatus: x.PublishingStatus, PublishingType: x.PublishingType,
			StartDate: x.StartDate, URL: x.URL, TotalChapters: x.TotalChapters, Score: x.Score})
	}
	return writeJSON(w, http.StatusOK, out)
}

func toAPITrack(r tracking.Record) api.Track {
	return api.Track{ID: int64(r.ID), MangaID: int64(r.MangaID), TrackerID: int64(r.Tracker), RemoteID: r.RemoteID,
		Title: r.Title, URL: r.URL, Status: r.Status, LastChapterRead: r.LastChapterRead, TotalChapters: r.TotalChapters,
		Score: r.Score, DisplayScore: r.DisplayScore, StartDate: day(r.StartedAt), FinishDate: day(r.FinishedAt),
		Private: r.Private}
}

func day(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.DateOnly)
}

// parseDay reads a YYYY-MM-DD day; "" is the zero time, which clears.
func parseDay(name string, s *string) (*time.Time, error) {
	if s == nil {
		return nil, nil
	}
	var t time.Time
	if *s != "" {
		var err error
		if t, err = time.Parse(time.DateOnly, *s); err != nil {
			return nil, badRequest("%s must be YYYY-MM-DD", name)
		}
	}
	return &t, nil
}

func writeTracks(w http.ResponseWriter, recs []tracking.Record) error {
	out := api.Tracks{Tracks: make([]api.Track, 0, len(recs))}
	for _, r := range recs {
		out.Tracks = append(out.Tracks, toAPITrack(r))
	}
	return writeJSON(w, http.StatusOK, out)
}

// tracks lists the caller's records, of the manga named by repeated
// "manga" parameters or of all.
func (s *server) tracks(w http.ResponseWriter, r *http.Request) error {
	raw := r.URL.Query()["manga"]
	if len(raw) > maxBatch {
		return badRequest("at most %d manga", maxBatch)
	}
	ids := make([]model.MangaID, 0, len(raw))
	for _, v := range raw {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			return badRequest("bad manga id %q", v)
		}
		ids = append(ids, model.MangaID(id))
	}
	if len(raw) > 0 && len(ids) == 0 {
		return badRequest("no manga")
	}
	recs, err := s.Tracking.RecordsExcludingSource(r.Context(), currentUser(r).ID, s.excludedSource(r), ids...)
	if err != nil {
		return err
	}
	return writeTracks(w, recs)
}

func (s *server) checkLocalTrackManga(r *http.Request, uid model.UserID, manga model.MangaID) error {
	if s.excludedSource(r) == 0 {
		return nil
	}
	if err := s.checkLocalManga(r, []model.MangaID{manga}); err != nil {
		return err
	}
	work, err := s.DB.WorkForManga(r.Context(), uid, manga)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return nil
		}
		return err
	}
	return s.checkLocalManga(r, work.MangaIDs)
}

func (s *server) checkLocalTrack(r *http.Request, uid model.UserID, id model.TrackID) error {
	if s.excludedSource(r) == 0 {
		return nil
	}
	tr, err := s.DB.Track(r.Context(), uid, id)
	if err != nil {
		return err
	}
	return s.checkLocalTrackManga(r, uid, tr.MangaID)
}

func (s *server) trackChanged(ctx context.Context, uid model.UserID, manga model.MangaID) {
	work, err := s.DB.WorkForManga(context.WithoutCancel(ctx), uid, manga)
	switch {
	case err == nil:
		s.changed(uid, work.MangaIDs, api.EventManga)
	case errors.Is(err, model.ErrNotFound):
		s.changed(uid, []model.MangaID{manga}, api.EventManga)
	default:
		s.log.Warn("could not find work of changed track", "err", err)
		s.changed(uid, nil, api.EventManga)
	}
}

func (s *server) bindTrack(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.TrackBind
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.checkLocalTrackManga(r, uid, model.MangaID(id)); err != nil {
		return err
	}
	rec, err := s.Tracking.Bind(r.Context(), uid, model.MangaID(id), model.TrackerID(req.TrackerID), req.RemoteID, req.Private)
	if err != nil {
		return err
	}
	s.trackChanged(r.Context(), uid, rec.MangaID)
	return writeJSON(w, http.StatusOK, toAPITrack(rec))
}

func (s *server) patchTrack(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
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
	if err := s.checkLocalTrack(r, uid, model.TrackID(id)); err != nil {
		return err
	}
	rec, err := s.Tracking.Update(r.Context(), uid, model.TrackID(id), p)
	if err != nil {
		return err
	}
	s.trackChanged(r.Context(), uid, rec.MangaID)
	return writeJSON(w, http.StatusOK, toAPITrack(rec))
}

func (s *server) refreshTrack(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	uid := currentUser(r).ID
	if err := s.checkLocalTrack(r, uid, model.TrackID(id)); err != nil {
		return err
	}
	rec, err := s.Tracking.Refresh(r.Context(), uid, model.TrackID(id))
	if err != nil {
		return err
	}
	s.trackChanged(r.Context(), uid, rec.MangaID)
	return writeJSON(w, http.StatusOK, toAPITrack(rec))
}

// unbindTrack forgets the record; ?remote=true also removes the entry from
// the caller's list on trackers that allow it.
func (s *server) unbindTrack(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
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
	tr, err := s.DB.Track(r.Context(), uid, model.TrackID(id))
	if err != nil {
		return err
	}
	if err := s.checkLocalTrackManga(r, uid, tr.MangaID); err != nil {
		return err
	}
	if err := s.Tracking.Unbind(r.Context(), uid, model.TrackID(id), remote); err != nil {
		return err
	}
	s.trackChanged(r.Context(), uid, tr.MangaID)
	w.WriteHeader(http.StatusNoContent)
	return nil
}
