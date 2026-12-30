package httpapi

import (
	"net/http"
	"net/url"
	"regexp"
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
	clockSkew     = 5 * time.Minute
	maxTop        = 100
	maxPageCount  = 10_000
	maxPageRanges = 256
)

var readingSessionID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func (s *server) statsRoutes(user route) {
	user("POST /api/v1/reading/sessions", s.recordReading)
	user("GET /api/v1/reading/sessions", s.readingSessions)
	user("POST /api/v1/reading/samples", s.readingSamples)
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
		return writeJSON(w, http.StatusOK, api.ReadingRecorded{})
	}
	latest := time.Now().Add(clockSkew)
	out := make([]store.ReadSession, len(req.Sessions))
	chapterIDs := make([]model.ChapterID, len(req.Sessions))
	for i, rs := range req.Sessions {
		record, err := readingReport(rs, i, latest)
		if err != nil {
			return err
		}
		out[i] = record
		chapterIDs[i] = record.Chapter
	}
	if err := s.checkLocalChapters(r, chapterIDs); err != nil {
		return err
	}
	skipped, err := s.DB.RecordReading(r.Context(), currentUser(r).ID, out)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, api.ReadingRecorded{Skipped: skipped})
}

func readingReport(rs api.ReadingSession, i int, latest time.Time) (store.ReadSession, error) {
	var out store.ReadSession
	start := rs.StartedAt.UnixMilli()
	if start <= 0 || rs.StartedAt.After(latest) {
		return out, badRequest("session %d: startedAt must be after the Unix epoch and at most five minutes ahead", i)
	}
	if rs.DurationMs < 0 || rs.DurationMs > maxSession.Milliseconds() {
		return out, badRequest("session %d: durationMs must be 0 to %d", i, maxSession.Milliseconds())
	}
	if rs.SessionID != "" && !readingSessionID.MatchString(rs.SessionID) {
		return out, badRequest("session %d: invalid sessionId", i)
	}
	if rs.SessionID == "" && (rs.EndedAt != nil || rs.CompletedAt != nil || rs.PageCount != nil || rs.Pages != nil) {
		return out, badRequest("session %d: sessionId is required for session details", i)
	}
	out = store.ReadSession{
		Chapter: model.ChapterID(rs.ChapterID), StartedAt: rs.StartedAt, SessionID: rs.SessionID,
		Duration: time.Duration(rs.DurationMs) * time.Millisecond,
	}
	if end := rs.EndedAt; end != nil {
		if end.UnixMilli()-start < rs.DurationMs || end.After(latest) {
			return out, badRequest("session %d: endedAt must allow for the active duration and be at most five minutes ahead", i)
		}
		out.EndedAt = *end
	}
	if completed := rs.CompletedAt; completed != nil {
		if completed.UnixMilli() < start || completed.After(latest) ||
			(rs.EndedAt != nil && completed.UnixMilli() > rs.EndedAt.UnixMilli()) {
			return out, badRequest("session %d: completedAt must be within the session and at most five minutes ahead", i)
		}
		out.CompletedAt = *completed
	}
	pageLimit := maxPageCount
	if rs.PageCount != nil {
		if *rs.PageCount < 1 || *rs.PageCount > maxPageCount {
			return out, badRequest("session %d: pageCount must be 1 to %d", i, maxPageCount)
		}
		out.PageCount = *rs.PageCount
		pageLimit = out.PageCount
	}
	if rs.Pages != nil {
		if len(*rs.Pages) > maxPageRanges {
			return out, badRequest("session %d: pages must list at most %d ranges", i, maxPageRanges)
		}
		out.Pages = make([]store.PageRange, 0, len(*rs.Pages))
		for _, p := range *rs.Pages {
			if p.Start < 0 || p.Start >= p.End || p.End > pageLimit {
				return out, badRequest("session %d: each page range must satisfy 0 <= start < end <= %d", i, pageLimit)
			}
			out.Pages = append(out.Pages, store.PageRange{Start: p.Start, End: p.End})
		}
	}
	return out, nil
}

func readingQuery(q url.Values) (store.ReadingQuery, error) {
	var rq store.ReadingQuery
	for _, b := range []struct {
		name string
		dst  *time.Time
	}{{"since", &rq.Since}, {"until", &rq.Until}} {
		if v := q.Get(b.name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return rq, badRequest("%s must be an RFC 3339 time", b.name)
			}
			*b.dst = t
		}
	}
	for _, b := range []struct {
		name string
		dst  *int64
	}{{"workId", (*int64)(&rq.Work)}, {"mangaId", (*int64)(&rq.Manga)}, {"chapterId", (*int64)(&rq.Chapter)}} {
		id, err := optionalPositiveID(q, b.name)
		if err != nil {
			return rq, err
		}
		*b.dst = id
	}
	return rq, nil
}

func optionalPositiveID(q url.Values, name string) (int64, error) {
	v := q.Get(name)
	if v == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id <= 0 {
		return 0, badRequest("%s must be a positive ID", name)
	}
	return id, nil
}

func (s *server) readingSessions(w http.ResponseWriter, r *http.Request) error {
	rq, err := readingQuery(r.URL.Query())
	if err != nil {
		return err
	}
	limit, at, id, err := pageQuery(r)
	if err != nil {
		return err
	}
	if !at.IsZero() && id <= 0 {
		return badRequest("bad cursor")
	}
	if rq.Manga != 0 {
		if err := s.checkLocalState(r, rq.Manga, 0); err != nil {
			return err
		}
	}
	if rq.Chapter != 0 {
		if err := s.checkLocalState(r, 0, rq.Chapter); err != nil {
			return err
		}
	}
	rq.Limit = limit
	rq.Before = store.ReadingCursor{StartedAt: at, ID: id}
	rq.ExcludeSource = s.excludedSource(r)
	entries, next, err := s.DB.ReadingSessions(r.Context(), currentUser(r).ID, rq)
	if err != nil {
		return err
	}
	out := api.ReadingPage{Entries: make([]api.ReadingEntry, len(entries)), Next: cursor(next.StartedAt, next.ID)}
	for i, entry := range entries {
		rs := api.ReadingSession{
			ChapterID: int64(entry.Chapter), StartedAt: entry.StartedAt.UTC(),
			DurationMs: entry.Duration.Milliseconds(), SessionID: entry.SessionID,
		}
		if !entry.EndedAt.IsZero() {
			rs.EndedAt = new(entry.EndedAt.UTC())
		}
		if !entry.CompletedAt.IsZero() {
			rs.CompletedAt = new(entry.CompletedAt.UTC())
		}
		if entry.PageCount != 0 {
			rs.PageCount = new(entry.PageCount)
		}
		if entry.Pages != nil {
			pages := make([]api.PageRange, len(entry.Pages))
			for i, p := range entry.Pages {
				pages[i] = api.PageRange(p)
			}
			rs.Pages = &pages
		}
		out.Entries[i] = api.ReadingEntry{ReadingSession: rs, MangaID: int64(entry.Manga), SourceID: int64(entry.Source)}
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) readingSamples(w http.ResponseWriter, r *http.Request) error {
	var req api.MangaIDs
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if len(req.IDs) > api.MaxSampleManga {
		return badRequest("ids must list at most %d manga", api.MaxSampleManga)
	}
	for _, id := range req.IDs {
		if id <= 0 {
			return badRequest("manga IDs must be positive")
		}
	}
	entries, err := s.DB.ReadingSamplesExcludingSource(r.Context(), currentUser(r).ID, req.IDs, s.excludedSource(r))
	if err != nil {
		return err
	}
	out := make([]api.ReadingSample, len(entries))
	for i, e := range entries {
		sample := api.ReadingSample{MangaID: int64(e.Manga), SourceID: int64(e.Source), ChapterID: int64(e.Chapter),
			SessionID: e.SessionID, StartedAt: e.StartedAt.UTC(), DurationMs: e.Duration.Milliseconds()}
		if e.PageCount != 0 {
			sample.PageCount = new(e.PageCount)
		}
		for _, p := range e.Pages {
			sample.ObservedPages += p.End - p.Start
		}
		out[i] = sample
	}
	return writeJSON(w, http.StatusOK, out)
}

// Stats also accepts utcOffset in minutes and top, how many entries to rank.
func (s *server) stats(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	rq, err := readingQuery(q)
	if err != nil {
		return err
	}
	sq := store.StatsQuery{Since: rq.Since, Until: rq.Until, Work: rq.Work, Manga: rq.Manga, Chapter: rq.Chapter}
	switch q.Get("groupBy") {
	case "":
	case "work":
		sq.GroupByWork = true
	default:
		return badRequest("groupBy must be work")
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
	if rq.Manga != 0 {
		if err := s.checkLocalState(r, rq.Manga, 0); err != nil {
			return err
		}
	}
	if rq.Chapter != 0 {
		if err := s.checkLocalState(r, 0, rq.Chapter); err != nil {
			return err
		}
	}
	sq.ExcludeSource = s.excludedSource(r)
	st, err := s.DB.Stats(r.Context(), currentUser(r).ID, sq)
	if err != nil {
		return err
	}
	l := st.Library
	out := api.Stats{
		Library:    api.LibraryStats{Manga: l.Manga, Finished: l.Finished, Chapters: l.Chapters, Read: l.Read, Downloaded: l.Downloaded},
		DurationMs: st.Duration.Milliseconds(), Sessions: st.Sessions, ChaptersRead: st.ChaptersRead,
		Days: make([]api.DayStats, len(st.Days)), TopManga: make([]api.MangaTime, len(st.TopManga)),
		Reading: api.ReadingTotals{ReadingActivity: api.ReadingActivity(st.Reading), UniquePages: st.UniquePages},
	}
	if !st.FirstCompletedAt.IsZero() {
		out.Reading.FirstCompletedAt = new(st.FirstCompletedAt)
	}
	for i, d := range st.Days {
		out.Days[i] = api.DayStats{
			Date: d.Date, DurationMs: d.Duration.Milliseconds(), ChaptersRead: d.ChaptersRead,
			Reading: api.ReadingActivity(d.Reading),
		}
	}
	for i, m := range st.TopManga {
		out.TopManga[i] = api.MangaTime{Manga: toAPIManga(m.Manga), DurationMs: m.Duration.Milliseconds()}
	}
	for _, work := range st.TopWorks {
		out.TopWorks = append(out.TopWorks, api.WorkTime{
			WorkID: int64(work.Work), Manga: toAPIManga(work.Manga), DurationMs: work.Duration.Milliseconds(),
		})
	}
	return writeJSON(w, http.StatusOK, out)
}
