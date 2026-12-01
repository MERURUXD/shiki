package httpapi

import (
	"net/http"
	"strconv"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

const (
	// maxSession bounds one reported session; longer is a stuck timer.
	maxSession = 24 * time.Hour
	// clockSkew is how far ahead of the server a client clock may run.
	clockSkew = 5 * time.Minute
	maxTop    = 100
)

func (s *server) statsRoutes(user route) {
	user("POST /api/v1/reading/sessions", s.recordReading)
	user("GET /api/v1/stats", s.stats)
}

func (s *server) recordReading(w http.ResponseWriter, r *http.Request) error {
	var req api.ReadingSessions
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.Sessions) > maxBatch {
		return badRequest("sessions must list at most %d sessions", maxBatch)
	}
	if len(req.Sessions) == 0 {
		writeJSON(w, http.StatusOK, api.ReadingRecorded{})
		return nil
	}
	latest := time.Now().Add(clockSkew)
	out := make([]store.ReadSession, len(req.Sessions))
	for i, rs := range req.Sessions {
		d := time.Duration(rs.DurationMs) * time.Millisecond
		if rs.StartedAt.IsZero() || rs.StartedAt.Unix() <= 0 || rs.StartedAt.After(latest) {
			return badRequest("session %d: startedAt must be a past time", i)
		}
		if d < 0 || d > maxSession {
			return badRequest("session %d: durationMs must be 0 to %d", i, maxSession.Milliseconds())
		}
		out[i] = store.ReadSession{Chapter: model.ChapterID(rs.ChapterID), StartedAt: rs.StartedAt, Duration: d}
	}
	skipped, err := s.DB.RecordReading(r.Context(), currentUser(r).ID, out)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, api.ReadingRecorded{Skipped: skipped})
	return nil
}

// stats takes since and until (RFC 3339, each optional), utcOffset in
// minutes for day boundaries, and top, how many manga to rank.
func (s *server) stats(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	var sq store.StatsQuery
	for _, b := range []struct {
		name string
		dst  *time.Time
	}{{"since", &sq.Since}, {"until", &sq.Until}} {
		if v := q.Get(b.name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return badRequest("%s must be an RFC 3339 time", b.name)
			}
			*b.dst = t
		}
	}
	if v := q.Get("utcOffset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < -14*60 || n > 14*60 {
			return badRequest("utcOffset must be minutes from -840 to 840")
		}
		sq.Offset = time.Duration(n) * time.Minute
	}
	sq.Top = 10
	if v := q.Get("top"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > maxTop {
			return badRequest("top must be 0 to %d", maxTop)
		}
		sq.Top = n
	}
	st, err := s.DB.Stats(r.Context(), currentUser(r).ID, sq)
	if err != nil {
		return err
	}
	l := st.Library
	out := api.Stats{
		Library:    api.LibraryStats{Manga: l.Manga, Finished: l.Finished, Chapters: l.Chapters, Read: l.Read, Downloaded: l.Downloaded},
		DurationMs: st.Duration.Milliseconds(), Sessions: st.Sessions, ChaptersRead: st.ChaptersRead,
		Days: make([]api.DayStats, len(st.Days)), TopManga: make([]api.MangaTime, len(st.TopManga)),
	}
	for i, d := range st.Days {
		out.Days[i] = api.DayStats{Date: d.Date, DurationMs: d.Duration.Milliseconds(), ChaptersRead: d.ChaptersRead}
	}
	for i, m := range st.TopManga {
		out.TopManga[i] = api.MangaTime{Manga: toAPIManga(m.Manga), DurationMs: m.Duration.Milliseconds()}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
