package httpapi

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
)

// Downloads are shared like the chapters, so any user may queue and cancel
// them; deleting a finished download takes it from everyone and is an
// admin's call.
func (s *server) downloadRoutes(user, admin route) {
	user("GET /api/v1/downloads", s.downloadQueue)
	user("GET /api/v1/downloads/completed", s.completedDownloads)
	user("GET /api/v1/downloads/completed/{id}/pages", s.completedDownloadPages)
	user("GET /api/v1/downloads/completed/{id}/pages/{index}", s.completedDownloadPages)
	user("POST /api/v1/downloads", s.enqueueDownloads)
	user("POST /api/v1/downloads/keep", s.keepDownloads)
	user("PUT /api/v1/downloads/ahead", s.downloadAhead)
	user("POST /api/v1/downloads/cancel", s.cancelDownloads)
	admin("POST /api/v1/downloads/delete", s.deleteDownloads)
	admin("POST /api/v1/downloads/completed/delete", s.deleteCompletedDownload)
	admin("POST /api/v1/downloads/verify", s.verifyDownloads)
	admin("POST /api/v1/downloads/forget-missing", s.forgetMissingDownloads)
	user("POST /api/v1/downloads/move", s.moveDownload)
	user("GET /api/v1/downloader", s.downloaderState)
	user("PUT /api/v1/downloader", s.setDownloader)
}

const jobDownloadsVerify = "downloads.verify"

// verifyDownloads checks every finished download as a job; see
// api.DownloadsVerified.
func (s *server) verifyDownloads(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	if err := decodeOptionalEmptyJSON(w, r); err != nil {
		return err
	}
	j, err := s.jobs.Start(jobs.Admins, jobDownloadsVerify, func(ctx context.Context, progress func(int, int)) (any, error) {
		rep, err := m.VerifyDownloads(ctx, progress)
		if err != nil {
			return nil, err
		}
		out := api.DownloadsVerified{Checked: rep.Checked, Requeued: rep.Requeued, Kept: make([]int64, len(rep.Kept)), Unreadable: rep.Unreadable}
		for i, id := range rep.Kept {
			out.Kept[i] = int64(id)
		}
		return out, nil
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusAccepted, s.toAPIJob(j))
}

// forgetMissingDownloads drops the finished downloads whose files are gone,
// which the server otherwise keeps while it holds downloads for them.
func (s *server) forgetMissingDownloads(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	if err := decodeOptionalEmptyJSON(w, r); err != nil {
		return err
	}
	n, manga, err := m.ForgetMissingDownloads(r.Context())
	if err != nil {
		return err
	}
	if len(manga) > 0 {
		s.sharedMangaChanged(manga)
	}
	return writeJSON(w, http.StatusOK, api.DownloadsForgotten{Forgotten: n})
}

func (s *server) moveDownload(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	var req api.DownloadMove
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if err := s.checkLocalState(r, 0, model.ChapterID(req.ChapterID)); err != nil {
		return err
	}
	if err := m.MoveDownload(r.Context(), model.ChapterID(req.ChapterID), req.To); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) downloaderState(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, downloaderState(m))
}

func (s *server) setDownloader(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	var req api.DownloaderChange
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	s.downloader.Lock()
	defer s.downloader.Unlock()
	if req.Paused {
		err = m.PauseDownloads()
	} else {
		err = m.ResumeDownloads()
	}
	if err != nil {
		return err
	}
	state := downloaderState(m)
	s.bus.Broadcast(api.Event{Type: api.EventDownloader, Downloader: &state})
	return writeJSON(w, http.StatusOK, state)
}

func downloaderState(m *sources.Manager) api.Downloader {
	missing := m.DownloadsMissing()
	return api.Downloader{Paused: m.DownloadsPaused() || missing, Full: m.DownloadsFull(), FilesMissing: missing}
}

// publishDownloader tells everyone the queue stopped or resumed for lack
// of space or of the downloaded files. It holds the lock pause and resume hold, so each event carries
// the state as of its turn.
func (s *server) publishDownloader() {
	s.downloader.Lock()
	defer s.downloader.Unlock()
	state := downloaderState(s.Sources)
	s.bus.Broadcast(api.Event{Type: api.EventDownloader, Downloader: &state})
}

func (s *server) publishDownload(p sources.DownloadProgress) {
	s.bus.Broadcast(api.Event{Type: api.EventDownload, Download: &api.DownloadProgress{
		ChapterID: int64(p.ChapterID), State: string(p.State), Done: p.Done, Total: p.Total, Error: p.Error,
		RetryAt: optTime(p.RetryAt)}})
}

func (s *server) downloadQueue(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	q, err := m.Queue(r.Context())
	if err != nil {
		return err
	}
	out := make([]api.Download, 0, len(q))
	for _, d := range q {
		if s.hiddenSource(r, d.SourceID) {
			continue
		}
		out = append(out, api.Download{ChapterID: int64(d.ChapterID), MangaID: int64(d.MangaID), SourceID: int64(d.SourceID),
			MangaTitle: d.MangaTitle, ChapterName: d.ChapterName, State: string(d.State), Done: d.Done, Pages: d.Pages,
			Tries: d.Tries, Error: d.Error, RetryAt: optTime(d.RetryAt), QueuedAt: d.QueuedAt, TaskID: d.TaskID})
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) completedDownloads(w http.ResponseWriter, r *http.Request) error {
	// URL.Query silently drops malformed pairs, which could restart a page walk.
	if q, err := url.ParseQuery(r.URL.RawQuery); err != nil || len(q["cursor"]) > 1 || len(q["limit"]) > 1 {
		return badRequest("invalid pagination parameters")
	}
	limit, at, id, err := pageQueryFrom(r, 0)
	if err != nil {
		return err
	}
	if !at.IsZero() && id <= 0 {
		return badRequest("bad cursor")
	}
	m, err := s.manager()
	if err != nil {
		return err
	}
	if err := m.CheckDownloadVolume(r.Context()); err != nil {
		return err
	}
	before := store.DownloadCursor{At: at, Chapter: model.ChapterID(id)}
	items, next, err := s.DB.CompletedDownloads(r.Context(), before, limit, s.excludedSource(r))
	if err != nil {
		return err
	}
	out := api.CompletedDownloadPage{Items: make([]api.CompletedDownload, 0, len(items)), Next: cursor(next.At, int64(next.Chapter))}
	for _, d := range items {
		if s.hiddenSource(r, d.Manga.SourceID) {
			continue
		}
		out.Items = append(out.Items, api.CompletedDownload{
			ChapterID: int64(d.ChapterID), MangaID: int64(d.Manga.ID), SourceID: int64(d.Manga.SourceID),
			MangaTitle: d.Manga.Title, Cover: coverPath(d.Manga), ChapterName: d.ChapterName, Scanlator: d.Scanlator,
			Number: d.Number, SourceOrder: d.SourceOrder, Pages: d.Pages, Size: d.Size,
			TaskID: d.TaskID, CompletedAt: d.CompletedAt, FetchedAt: d.FetchedAt, Retained: d.Retained, Missing: d.Missing,
			Unavailable: !m.DownloadFileAvailable(d.File, d.Size),
		})
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) completedDownloadPages(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["taskId"]) != 1 {
		return badRequest("expected one taskId")
	}
	// ParseQuery treats a bare key as an empty value. Only an explicit
	// taskId= may select a download that predates task receipts.
	for pair := range strings.SplitSeq(r.URL.RawQuery, "&") {
		if !strings.Contains(pair, "=") {
			return badRequest("missing download parameter value")
		}
	}
	task := store.DownloadTask{Chapter: model.ChapterID(id), TaskID: q.Get("taskId")}
	if !utf8.ValidString(task.TaskID) || strings.IndexFunc(task.TaskID, unicode.IsControl) >= 0 || strings.TrimSpace(task.TaskID) != task.TaskID {
		return badRequest("invalid taskId")
	}
	page := r.PathValue("index")
	var index int
	var snapshot sources.DownloadSnapshot
	if page != "" {
		index, err = strconv.Atoi(page)
		if err != nil || index < 0 {
			return badRequest("bad page index")
		}
		if len(q) != 2 || len(q["snapshot"]) != 1 || len(q.Get("snapshot")) != hex.EncodedLen(len(snapshot)) {
			return badRequest("expected one download snapshot")
		}
		if _, err := hex.Decode(snapshot[:], []byte(q.Get("snapshot"))); err != nil {
			return badRequest("invalid download snapshot")
		}
	} else if len(q) != 1 {
		return badRequest("unexpected download parameter")
	}
	if err := s.checkLocalState(r, 0, task.Chapter); err != nil {
		return err
	}
	m, err := s.manager()
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if page != "" {
		im, err := m.CompletedDownloadPage(r.Context(), task, index, snapshot)
		if err != nil {
			return err
		}
		w.Header().Set("ETag", im.ETag)
		serveLocalImage(w, r, im)
		return nil
	}
	n, snapshot, err := m.CompletedDownloadPages(r.Context(), task)
	if err != nil {
		return err
	}
	out := make([]api.Page, n)
	query := "?taskId=" + url.QueryEscape(task.TaskID) + "&snapshot=" + hex.EncodeToString(snapshot[:])
	for i := range out {
		out[i] = api.Page{Index: i, URL: fmt.Sprintf("/api/v1/downloads/completed/%d/pages/%d%s", id, i, query)}
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) downloadIDs(w http.ResponseWriter, r *http.Request) ([]model.ChapterID, error) {
	var req api.DownloadRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return nil, err
	}
	if len(req.ChapterIDs) > maxBatch {
		return nil, badRequest("chapterIds must list at most %d chapters", maxBatch)
	}
	ids := typed[model.ChapterID](req.ChapterIDs)
	if err := s.checkLocalChapters(r, ids); err != nil {
		return nil, err
	}
	return ids, nil
}

func (s *server) enqueueDownloads(w http.ResponseWriter, r *http.Request) error {
	return s.queueDownloads(w, r, false)
}

func (s *server) queueDownloads(w http.ResponseWriter, r *http.Request, keep bool) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	ids, err := s.downloadIDs(w, r)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return writeJSON(w, http.StatusOK, api.DownloadEnqueued{})
	}
	tasks, err := m.QueueDownloads(r.Context(), ids, keep)
	if err != nil {
		return err
	}
	out := api.DownloadEnqueued{Queued: len(tasks)}
	for _, task := range tasks {
		out.Tasks = append(out.Tasks, api.DownloadTask{ChapterID: int64(task.Chapter), TaskID: task.TaskID})
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) cancelDownloads(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	ids, err := s.downloadIDs(w, r)
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		if err := m.RemoveDownloads(r.Context(), ids, false); err != nil {
			return err
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// deleteDownloads answers with what stays downloaded, so that a client can
// show it without reloading every manga the chapters belong to.
func (s *server) deleteDownloads(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	chapters, err := s.downloadIDs(w, r)
	if err != nil {
		return err
	}
	if len(chapters) == 0 {
		return s.writeDownloadsDeleted(w, nil, nil)
	}
	manga, changed, err := m.DeleteDownloads(r.Context(), chapters)
	if err != nil {
		return err
	}
	return s.writeDownloadsDeleted(w, manga, changed)
}

func (s *server) deleteCompletedDownload(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	var req api.DownloadTask
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if req.ChapterID <= 0 {
		return badRequest("chapterId must be positive")
	}
	task := store.DownloadTask{Chapter: model.ChapterID(req.ChapterID), TaskID: req.TaskID}
	manga, changed, err := m.DeleteCompletedDownload(r.Context(), task)
	if err != nil {
		return err
	}
	return s.writeDownloadsDeleted(w, manga, changed)
}

func (s *server) writeDownloadsDeleted(w http.ResponseWriter, manga []store.MangaDownloads, changed []model.MangaID) error {
	out := api.DownloadsDeleted{Manga: []api.MangaDownloads{}}
	if len(changed) > 0 {
		s.sharedMangaChanged(changed)
	}
	for _, m := range manga {
		out.Manga = append(out.Manga, api.MangaDownloads{ID: int64(m.ID),
			ChapterIDs: ids(m.Chapters), DownloadedCount: m.Downloaded})
	}
	return writeJSON(w, http.StatusOK, out)
}

// deleteReadDownloads deletes the downloads of chapters the user just
// finished reading, when the user asked for that and nobody else following
// the manga wants them kept. The read is stored already, so a failure is
// only logged.
func (s *server) deleteReadDownloads(ctx context.Context, uid model.UserID, chapters []model.ChapterID) {
	if s.Sources == nil || s.Settings == nil {
		return
	}
	// Only a fast way out: the store checks everyone's setting, the
	// reader's too, as it deletes.
	u, err := s.Settings.User(ctx, uid)
	if err != nil || !u.DeleteAfterRead {
		if err != nil {
			s.log.Warn("could not read settings to delete read downloads", "err", err)
		}
		return
	}
	manga, err := s.Sources.DeleteReadDownloads(ctx, uid, chapters, settings.DeleteAfterReadKey)
	if err != nil {
		s.log.Warn("deleting read downloads failed", "err", err)
		return
	}
	if len(manga) == 0 {
		return
	}
	// The reader hears of its manga from the read itself.
	byUser, err := s.DB.CatalogMangaAudience(ctx, manga)
	if err != nil {
		s.log.Warn("could not tell followers about deleted downloads", "err", err)
		s.bus.Broadcast(changeEvent(api.EventManga, nil))
		return
	}
	for other, ids := range byUser {
		if other != uid {
			s.changed(other, ids, api.EventManga)
		}
	}
}

func (s *server) keepDownloads(w http.ResponseWriter, r *http.Request) error {
	return s.queueDownloads(w, r, true)
}

func (s *server) downloadAhead(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	var req api.DownloadAhead
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if req.Anchor < 0 || len(req.ChapterIDs) > 50 || len(req.ChapterIDs) > 0 && req.Anchor <= 0 {
		return badRequest("expected a current chapter and up to 50 successors")
	}
	uid := currentUser(r).ID
	anchor := model.ChapterID(req.Anchor)
	var choices []store.DownloadChoice
	if len(req.ChapterIDs) > 0 {
		chapters := typed[model.ChapterID](req.ChapterIDs)
		checkIDs := make([]model.ChapterID, len(chapters)+1)
		copy(checkIDs, chapters)
		checkIDs[len(chapters)] = anchor
		if err := s.checkLocalChapters(r, checkIDs); err != nil {
			return err
		}
		choices, err = s.Settings.PlanAhead(r.Context(), uid, anchor, chapters)
		if err != nil {
			return err
		}
	} else if anchor > 0 {
		if err := s.checkLocalChapters(r, []model.ChapterID{anchor}); err != nil {
			return err
		}
	}
	n, selected, err := m.SetDownloadAhead(r.Context(), uid, anchor, choices)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, api.DownloadWindow{Queued: n, ChapterIDs: ids(selected)})
}
