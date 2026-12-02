package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/backup"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/model"
)

// Backup limits: the upload as sent, and the memory a backup may take
// decompressed and decoded (see mihon.Decode). Real Mihon backups are a few
// MB to some tens of MB and take about six times their decompressed size,
// so this admits backups up to some 85 MiB decompressed.
// Tests lower them.
var (
	maxBackupUpload int64 = 256 << 20
	maxBackupMemory int64 = 512 << 20
)

const jobBackupImport = "backup.import"

func (s *server) backupRoutes(user route) {
	user("POST /api/v1/backup/validate", s.validateBackup)
	user("POST /api/v1/backup/import", s.importBackup)
	user("GET /api/v1/backup/export", s.exportBackup)
	user("GET /api/v1/jobs", s.listJobs)
	user("GET /api/v1/jobs/{id}", s.getJob)
	user("GET /api/v1/events", s.events)
}

// backupTurn waits for the server's one backup slot, so concurrent imports
// and exports cannot each hold a whole backup in memory; release frees it.
// A server shutting down turns waiting requests away, since
// http.Server.Shutdown does not end their contexts.
func (s *server) backupTurn(ctx context.Context) (release func(), err error) {
	// select picks among ready cases at random, so a free slot would
	// otherwise still admit a request after shutdown began.
	select {
	case <-s.stopping:
		return nil, errStopping
	default:
	}
	select {
	case s.backupSlot <- struct{}{}:
		return func() { <-s.backupSlot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.stopping:
		return nil, errStopping
	}
}

var errStopping = &httpError{http.StatusServiceUnavailable, api.CodeInternal, "server is shutting down"}

// readBackup decodes a backup sent as the raw request body in a backup
// turn; release ends the turn once the backup is dropped.
func (s *server) readBackup(w http.ResponseWriter, r *http.Request) (b *mihon.Backup, release func(), err error) {
	if release, err = s.backupTurn(r.Context()); err != nil {
		return nil, nil, err
	}
	b, err = mihon.Decode(http.MaxBytesReader(w, r.Body, maxBackupUpload), maxBackupMemory)
	if err == nil {
		return b, release, nil
	}
	release()
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe), errors.Is(err, mihon.ErrTooLarge):
		return nil, nil, &httpError{http.StatusRequestEntityTooLarge, api.CodeTooLarge, "backup too large"}
	case r.Context().Err() != nil:
		return nil, nil, r.Context().Err()
	}
	return nil, nil, badRequest("not a readable backup: %v", err)
}

func (s *server) validateBackup(w http.ResponseWriter, r *http.Request) error {
	b, release, err := s.readBackup(w, r)
	if err != nil {
		return err
	}
	defer release()
	missing, err := backup.Validate(r.Context(), s.DB, b)
	if err != nil {
		return err
	}
	out := api.BackupValidation{MissingSources: make([]api.MissingSource, len(missing)), MissingTrackers: []api.MissingTracker{}}
	for i, m := range missing {
		out.MissingSources[i] = api.MissingSource{MihonID: m.MihonID, Name: m.Name, MangaCount: m.MangaCount}
	}
	if s.Tracking != nil {
		if out.MissingTrackers, err = s.missingTrackers(r.Context(), currentUser(r).ID, b); err != nil {
			return err
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// missingTrackers lists the trackers with entries in the backup that the
// user cannot sync to now.
func (s *server) missingTrackers(ctx context.Context, uid model.UserID, b *mihon.Backup) ([]api.MissingTracker, error) {
	ids, err := backup.Trackers(b)
	if err != nil {
		return nil, badRequest("not a readable backup: %v", err)
	}
	states, err := s.Tracking.Trackers(ctx, uid)
	if err != nil {
		return nil, err
	}
	out := []api.MissingTracker{}
	for _, st := range states {
		if slices.Contains(ids, st.ID) && (!st.LoggedIn || st.Expired) {
			out = append(out, api.MissingTracker{ID: int64(st.ID), Name: st.Name})
		}
	}
	return out, nil
}

// importBackup decodes the upload before answering, so a bad file fails the
// request itself; the merge then runs as a job, which keeps the backup slot.
func (s *server) importBackup(w http.ResponseWriter, r *http.Request) error {
	b, release, err := s.readBackup(w, r)
	if err != nil {
		return err
	}
	uid := currentUser(r).ID
	j, err := s.jobs.Start(uid, jobBackupImport, func(ctx context.Context, progress func(int, int)) (any, error) {
		defer release()
		rep, err := backup.Import(ctx, s.DB, uid, b, progress)
		// Even a failed import may have merged some manga.
		s.changed(uid, nil, api.EventLibrary, api.EventManga, api.EventMeta)
		if err != nil {
			return nil, err
		}
		return toAPIImportResult(rep), nil
	})
	if err != nil {
		release()
		return err
	}
	writeJSON(w, http.StatusAccepted, s.toAPIJob(j))
	return nil
}

func toAPIImportResult(rep backup.Report) api.ImportResult {
	out := api.ImportResult{Manga: rep.Manga, Chapters: rep.Chapters, OrphanHistory: rep.OrphanHistory,
		UnknownCategory: rep.UnknownCategory, Failed: make([]api.ImportFailure, len(rep.Failed))}
	for i, f := range rep.Failed {
		out.Failed[i] = api.ImportFailure{Title: f.Title, URL: f.URL, Error: f.Err}
	}
	return out
}

// exportBackup sends a Mihon-compatible backup, built whole in a backup
// turn to send its length. The turn ends before sending, which a client
// may draw out; what is held then, the compressed bytes, is bounded by
// one export per user at a time and a deadline on sending. Manga that
// Mihon could not place are counted in the X-Shiki-Skipped header.
func (s *server) exportBackup(w http.ResponseWriter, r *http.Request) error {
	uid := currentUser(r).ID
	s.exportMu.Lock()
	busy := s.exporting[uid]
	s.exporting[uid] = true
	s.exportMu.Unlock()
	if busy {
		return &httpError{http.StatusConflict, api.CodeConflict, "an export is already running"}
	}
	defer func() {
		s.exportMu.Lock()
		delete(s.exporting, uid)
		s.exportMu.Unlock()
	}()
	buf, rep, err := s.encodeExport(r.Context(), uid)
	if err != nil {
		return err
	}
	// At least 32 KiB/s, as a client that stops reading would otherwise
	// hold the bytes for good. The deadline is the connection's, so it is
	// cleared for whatever request comes next on it. An in-process response
	// takes none: its reader is the host, whose cancelling ends the write.
	send := time.Minute + time.Duration(buf.Len()>>15)*time.Second
	rc := http.NewResponseController(w)
	if rc.SetWriteDeadline(time.Now().Add(send)) == nil {
		// net/http writes the buffered tail once the handler returns, so
		// it goes out first, while the deadline holds.
		defer func() {
			_ = rc.Flush()
			_ = rc.SetWriteDeadline(time.Time{})
		}()
	}
	name := fmt.Sprintf("shiki_%s.tachibk", time.Now().UTC().Format("2006-01-02_15-04"))
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	h.Set("X-Shiki-Skipped", strconv.Itoa(len(rep.NoMihonSource)))
	// Once headers are out a failed write cannot be reported; the client sees
	// a short body.
	_, _ = io.Copy(w, buf)
	return nil
}

func (s *server) encodeExport(ctx context.Context, uid model.UserID) (*bytes.Buffer, backup.ExportReport, error) {
	release, err := s.backupTurn(ctx)
	if err != nil {
		return nil, backup.ExportReport{}, err
	}
	defer release()
	b, rep, err := backup.Export(ctx, s.DB, uid)
	if err != nil {
		return nil, rep, err
	}
	var buf bytes.Buffer
	if err := mihon.Encode(&buf, b); err != nil {
		return nil, rep, err
	}
	return &buf, rep, nil
}

func (s *server) listJobs(w http.ResponseWriter, r *http.Request) error {
	js := s.jobs.List(currentUser(r).ID)
	out := make([]api.Job, len(js))
	for i, j := range js {
		out[i] = s.toAPIJob(j)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *server) getJob(w http.ResponseWriter, r *http.Request) error {
	j, err := s.jobs.Get(currentUser(r).ID, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, s.toAPIJob(j))
	return nil
}

func (s *server) toAPIJob(j jobs.Job) api.Job {
	out := api.Job{ID: j.ID, Kind: j.Kind, State: string(j.State), Shared: j.Owner == jobs.Everyone,
		Done: j.Done, Total: j.Total, Error: j.Err, StartedAt: j.Started.UTC()}
	if !j.Finished.IsZero() {
		at := j.Finished.UTC()
		out.FinishedAt = &at
	}
	if j.Result != nil {
		raw, err := json.Marshal(j.Result)
		if err != nil {
			s.log.Error("job result not encodable", "kind", j.Kind, "err", err)
		}
		out.Result = raw
	}
	return out
}

const heartbeat = 25 * time.Second

// events streams the user's events as server-sent events. When the stream
// ends, the client should reconnect and reload what it shows: events missed
// in between are not replayed.
func (s *server) events(w http.ResponseWriter, r *http.Request) error {
	ch, stop := s.bus.Subscribe(currentUser(r).ID)
	defer stop()
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	// The first comment tells the client the subscription is live.
	if !send(w, rc, ": ok\n\n") {
		return nil
	}
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		var msg string
		select {
		case <-r.Context().Done():
			return nil
		case <-tick.C:
			msg = ": ping\n\n"
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			data, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			msg = "event: " + ev.Type + "\ndata: " + string(data) + "\n\n"
		}
		if !send(w, rc, msg) {
			return nil
		}
	}
}

// send writes and flushes one SSE message, reporting whether the client is
// still there.
func send(w io.Writer, rc *http.ResponseController, msg string) bool {
	if _, err := io.WriteString(w, msg); err != nil {
		return false
	}
	return rc.Flush() == nil
}
