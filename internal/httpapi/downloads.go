package httpapi

import (
	"maps"
	"net/http"
	"slices"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/sources"
)

// Downloads are shared like the chapters, so any user may queue and cancel
// them; deleting a finished download takes it from everyone and is an
// admin's call.
func (s *server) downloadRoutes(user, admin route) {
	user("GET /api/v1/downloads", s.downloadQueue)
	user("POST /api/v1/downloads", s.enqueueDownloads)
	user("POST /api/v1/downloads/cancel", s.cancelDownloads)
	admin("POST /api/v1/downloads/delete", s.deleteDownloads)
	user("POST /api/v1/downloads/move", s.moveDownload)
	user("GET /api/v1/downloader", s.downloaderState)
	user("PUT /api/v1/downloader", s.setDownloader)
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
	writeJSON(w, http.StatusOK, api.Downloader{Paused: m.DownloadsPaused()})
	return nil
}

func (s *server) setDownloader(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	var req api.Downloader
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
	s.bus.Broadcast(api.Event{Type: api.EventDownloader, Downloader: &req})
	writeJSON(w, http.StatusOK, req)
	return nil
}

func (s *server) publishDownload(p sources.DownloadProgress) {
	s.bus.Broadcast(api.Event{Type: api.EventDownload, Download: &api.DownloadProgress{
		ChapterID: int64(p.ChapterID), State: string(p.State), Done: p.Done, Total: p.Total, Error: p.Error}})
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
	out := make([]api.Download, len(q))
	for i, d := range q {
		out[i] = api.Download{ChapterID: int64(d.ChapterID), MangaID: int64(d.MangaID), SourceID: int64(d.SourceID),
			MangaTitle: d.MangaTitle, ChapterName: d.ChapterName, State: string(d.State), Done: d.Done, Pages: d.Pages,
			Tries: d.Tries, Error: d.Error, QueuedAt: d.QueuedAt}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func downloadIDs(w http.ResponseWriter, r *http.Request) ([]model.ChapterID, error) {
	var req api.DownloadRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return nil, err
	}
	if len(req.ChapterIDs) > maxBatch {
		return nil, badRequest("chapterIds must list at most %d chapters", maxBatch)
	}
	return typed[model.ChapterID](req.ChapterIDs), nil
}

func (s *server) enqueueDownloads(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	ids, err := downloadIDs(w, r)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusOK, api.DownloadEnqueued{})
		return nil
	}
	n, err := m.EnqueueDownloads(r.Context(), ids)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, api.DownloadEnqueued{Queued: n})
	return nil
}

func (s *server) cancelDownloads(w http.ResponseWriter, r *http.Request) error {
	m, err := s.manager()
	if err != nil {
		return err
	}
	ids, err := downloadIDs(w, r)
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
	chapters, err := downloadIDs(w, r)
	if err != nil {
		return err
	}
	out := api.DownloadsDeleted{Manga: []api.MangaDownloads{}}
	if len(chapters) == 0 {
		writeJSON(w, http.StatusOK, out)
		return nil
	}
	if err := m.RemoveDownloads(r.Context(), chapters, true); err != nil {
		return err
	}
	byManga, err := s.DB.ChapterManga(r.Context(), chapters)
	if err != nil {
		return err
	}
	sums, err := s.DB.MangaSummaries(r.Context(), currentUser(r).ID, slices.Sorted(maps.Keys(byManga)))
	if err != nil {
		return err
	}
	for _, sum := range sums {
		out.Manga = append(out.Manga, api.MangaDownloads{ID: int64(sum.Manga.ID),
			ChapterIDs: ids(byManga[sum.Manga.ID]), DownloadedCount: sum.DownloadedCount})
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
