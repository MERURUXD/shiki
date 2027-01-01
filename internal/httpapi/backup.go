package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/backup"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// Backup limits: the upload as sent, and the memory a backup may take
// decompressed and decoded (see mihon.Decode). Real Mihon backups are a few
// MB to some tens of MB and take about six times their decompressed size,
// so this admits backups up to some 85 MiB decompressed.
// Tests lower them.
var (
	maxBackupUpload      int64 = 256 << 20
	maxBackupMemory      int64 = 512 << 20
	maxBackupExport      int64 = 512 << 20 // estimated before loading the export snapshot
	maxConcurrentExports       = 4
	maxExportTempBytes   int64 = 512 << 20
	// An upload is read in the server's one backup slot, so it must keep
	// coming: after the grace, at least 32 KiB/s on average, as exports are
	// sent.
	backupUploadGrace = time.Minute
)

// pacedBody reads a request body under a read deadline that moves on as
// the bytes arrive, so a client that stops sending, or trickles, cannot
// hold the backup slot. Without a network connection underneath
// (in-process transport) there is no deadline.
type pacedBody struct {
	r     io.Reader
	rc    *http.ResponseController
	start time.Time
	n     int64
	off   bool
}

func newPacedBody(w http.ResponseWriter, r io.Reader) *pacedBody {
	return &pacedBody{r: r, rc: http.NewResponseController(w), start: time.Now()}
}

func (p *pacedBody) Read(b []byte) (int, error) {
	if !p.off {
		p.off = p.rc.SetReadDeadline(p.start.Add(backupUploadGrace+time.Duration(p.n>>15)*time.Second)) != nil
	}
	n, err := p.r.Read(b)
	p.n += int64(n)
	return n, err
}

// done reads what is left of the body and lifts the deadline, which
// would otherwise fire in net/http's background read and cancel the
// request. A body not read to its end keeps the deadline, so net/http
// gives up on the rest and closes the connection.
func (p *pacedBody) done() {
	if _, err := io.Copy(io.Discard, p); err == nil && !p.off {
		_ = p.rc.SetReadDeadline(time.Time{})
	}
}

const jobBackupImport = "backup.import"

func (s *server) backupRoutes(user route) {
	user("POST /api/v1/backup/validate", s.validateBackup)
	user("POST /api/v1/backup/import", s.importBackup)
	user("GET /api/v1/backup/export", s.exportBackup)
	user("GET /api/v1/backup/export/preview", s.previewExport)
	user("GET /api/v1/jobs", s.listJobs)
	user("GET /api/v1/jobs/{id}", s.getJob)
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

// readBackup decodes a backup sent as the raw request body in a backup
// turn; release ends the turn once the backup is dropped.
func (s *server) readBackup(w http.ResponseWriter, r *http.Request) (b *mihon.Backup, release func(), err error) {
	if release, err = s.backupTurn(r.Context()); err != nil {
		return nil, nil, err
	}
	body := newPacedBody(w, http.MaxBytesReader(w, r.Body, maxBackupUpload))
	b, err = mihon.Decode(body, maxBackupMemory)
	if err == nil {
		body.done()
		return b, release, nil
	}
	release()
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe), errors.Is(err, mihon.ErrTooLarge):
		return nil, nil, &httpError{http.StatusRequestEntityTooLarge, api.CodeTooLarge, "backup too large"}
	case errors.Is(err, os.ErrDeadlineExceeded):
		return nil, nil, &httpError{http.StatusRequestTimeout, api.CodeInvalid, "backup upload too slow"}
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
	out := api.BackupValidation{MissingSources: make([]api.MissingSource, len(missing)), MissingTrackers: []api.MissingTracker{}, MetaAccounts: []int64{}}
	if ids := backup.MetaAccounts(b); ids != nil {
		out.MetaAccounts = ids
	}
	for i, m := range missing {
		out.MissingSources[i] = api.MissingSource{MihonID: m.MihonID, Name: m.Name, MangaCount: m.MangaCount}
	}
	if s.Tracking != nil {
		if out.MissingTrackers, err = s.missingTrackers(r.Context(), currentUser(r).ID, b); err != nil {
			return err
		}
	}
	return writeJSON(w, http.StatusOK, out)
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
	var opts backup.Options
	if v := r.URL.Query().Get(api.ImportMetaAccountParam); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return badRequest("%s must be an account number from 0", api.ImportMetaAccountParam)
		}
		opts.MetaAccount = &n
	}
	switch v := r.URL.Query().Get(api.ImportPreferParam); v {
	case "", api.ImportPreferCurrent:
	case api.ImportPreferBackup:
		opts.PreferBackup = true
	default:
		return badRequest("%s must be %s or %s", api.ImportPreferParam, api.ImportPreferCurrent, api.ImportPreferBackup)
	}
	b, release, err := s.readBackup(w, r)
	if err != nil {
		return err
	}
	uid := currentUser(r).ID
	j, err := s.startUserJob(r, jobBackupImport, func(ctx context.Context, progress func(int, int)) (any, error) {
		defer release()
		rep, err := backup.Import(ctx, s.DB, uid, b, opts, progress)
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
	return writeJSON(w, http.StatusAccepted, s.toAPIJob(j))
}

func toAPIImportResult(rep backup.Report) api.ImportResult {
	out := api.ImportResult{Manga: rep.Manga, Chapters: rep.Chapters, OrphanHistory: rep.OrphanHistory, MetaAccounts: rep.MetaAccounts,
		UnknownCategory: rep.UnknownCategory, Failed: make([]api.ImportFailure, len(rep.Failed)), MetaAccountWarning: rep.MetaAccountWarning}
	for i, f := range rep.Failed {
		out.Failed[i] = api.ImportFailure{Title: f.Title, URL: f.URL, Error: f.Err}
	}
	return out
}

// exportBackup sends a Mihon-compatible backup from a temporary compressed
// file. The memory budget applies during the backup turn, before sending.
// Manga that Mihon could not place are counted in X-Shiki-Skipped.
func (s *server) exportBackup(w http.ResponseWriter, r *http.Request) error {
	select {
	case <-s.stopping:
		return errStopping
	default:
	}
	uid := currentUser(r).ID
	s.exportMu.Lock()
	if s.exporting[uid] {
		s.exportMu.Unlock()
		return &httpError{http.StatusConflict, api.CodeConflict, "an export is already running"}
	}
	if len(s.exporting) >= maxConcurrentExports {
		s.exportMu.Unlock()
		return &httpError{http.StatusTooManyRequests, api.CodeTooManyRequests, "too many exports in progress"}
	}
	s.exporting[uid] = true
	s.exportMu.Unlock()
	defer func() {
		s.exportMu.Lock()
		delete(s.exporting, uid)
		s.exportMu.Unlock()
	}()
	file, size, skipped, err := s.encodeExport(r.Context(), uid, s.excludedSource(r))
	if err != nil {
		return err
	}
	s.exportMu.Lock()
	if s.exportTempBytes+size > maxExportTempBytes {
		s.exportMu.Unlock()
		removeExport(file)
		return &httpError{http.StatusTooManyRequests, api.CodeTooManyRequests, "too many exports in progress"}
	}
	s.exportTempBytes += size
	s.exportMu.Unlock()
	defer func() {
		removeExport(file)
		s.exportMu.Lock()
		s.exportTempBytes -= size
		s.exportMu.Unlock()
	}()
	select {
	case <-s.stopping:
		return errStopping
	case <-r.Context().Done():
		return r.Context().Err()
	default:
	}
	// At least 32 KiB/s, as a client that stops reading would otherwise
	// hold the bytes for good. The deadline is the connection's, so it is
	// cleared for whatever request comes next on it. An in-process response
	// takes none: CloseOnContextDone ends a blocked write on shutdown or cancel.
	send := time.Minute + time.Duration(size>>15)*time.Second
	rc := http.NewResponseController(w)
	hasDeadline := rc.SetWriteDeadline(time.Now().Add(send)) == nil

	streamCtx, stopStream := context.WithCancel(r.Context())
	defer stopStream()
	if pipe, ok := w.(interface {
		CloseOnContextDone(context.Context) func() bool
	}); ok {
		defer pipe.CloseOnContextDone(streamCtx)()
	}
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-s.stopping:
			stopStream()
			if hasDeadline {
				_ = rc.SetWriteDeadline(time.Unix(1, 0))
			}
		case <-streamCtx.Done():
		}
	}()

	name := fmt.Sprintf("shiki_%s.tachibk", time.Now().UTC().Format("2006-01-02_15-04"))
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	h.Set("X-Shiki-Skipped", strconv.Itoa(skipped))
	// Once headers are out a failed write cannot be reported; the client sees
	// a short body.
	copyErr := copyContext(streamCtx, w, file)
	stopStream()
	<-watchDone
	if copyErr == nil && hasDeadline {
		// net/http writes the buffered tail once the handler returns, so
		// it goes out first, while the deadline holds.
		_ = rc.Flush()
		_ = rc.SetWriteDeadline(time.Time{})
	}
	return nil
}

// copyContext streams r to w in chunks, stopping promptly if ctx is cancelled.
// It avoids io.ReaderFrom/sendfile so cancellation is checked between chunks.
func copyContext(ctx context.Context, w io.Writer, r io.Reader) error {
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return nil
			}
			return rerr
		}
	}
}

func removeExport(file *os.File) {
	file.Close()
	os.Remove(file.Name())
}

// previewExport estimates what an export would leave out, without taking a
// backup turn or building the archive. The count is advisory; the export
// file's X-Shiki-Skipped header counts what it actually skipped.
func (s *server) previewExport(w http.ResponseWriter, r *http.Request) error {
	estimate, err := s.DB.MihonExportPreviewExcludingSource(r.Context(), currentUser(r).ID, s.excludedSource(r))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, api.BackupExportPreview{
		Skipped:               estimate.Skipped,
		SkippedTitles:         estimate.SkippedTitles,
		Truncated:             estimate.Skipped > len(estimate.SkippedTitles),
		WorksOmitted:          estimate.WorksOmitted,
		WorkMarksOmitted:      estimate.WorkMarksOmitted,
		OutsideLibraryOmitted: estimate.OutsideLibraryOmitted,
	})
}

func (s *server) encodeExport(ctx context.Context, uid model.UserID, excludeSource model.SourceID) (_ *os.File, _ int64, _ int, err error) {
	release, err := s.backupTurn(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	defer release()
	b, rep, err := backup.ExportWithinExcludingSource(ctx, s.DB, uid, maxBackupExport, excludeSource)
	if errors.Is(err, store.ErrExportTooLarge) {
		return nil, 0, 0, &httpError{http.StatusRequestEntityTooLarge, api.CodeTooLarge, err.Error()}
	}
	if err != nil {
		return nil, 0, 0, err
	}
	if s.ExportTempDir != "" {
		if err := os.MkdirAll(s.ExportTempDir, 0o700); err != nil {
			return nil, 0, 0, err
		}
	}
	file, err := os.CreateTemp(s.ExportTempDir, "shiki-export-*.tachibk")
	if err != nil {
		return nil, 0, 0, err
	}
	defer func() {
		if err != nil {
			removeExport(file)
		}
	}()
	if err := mihon.Encode(file, b); err != nil {
		return nil, 0, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, 0, 0, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, 0, 0, err
	}
	return file, info.Size(), len(rep.NoMihonSource), nil
}

func (s *server) listJobs(w http.ResponseWriter, r *http.Request) error {
	u := currentUser(r)
	js := s.jobs.ListFor(u.ID, u.Role == model.RoleAdmin)
	out := make([]api.Job, len(js))
	for i, j := range js {
		out[i] = s.toAPIJob(j)
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) getJob(w http.ResponseWriter, r *http.Request) error {
	u := currentUser(r)
	j, err := s.jobs.GetFor(u.ID, u.Role == model.RoleAdmin, r.PathValue("id"))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, s.toAPIJob(j))
}

func (s *server) toAPIJob(j jobs.Job) api.Job {
	out := api.Job{ID: j.ID, Kind: j.Kind, State: string(j.State), Shared: j.Owner == jobs.Everyone || j.Owner == jobs.Admins,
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
