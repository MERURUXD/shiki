package sources

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

const (
	// progressEvery spaces progress reports of one download.
	progressEvery = 250 * time.Millisecond
	retryAfter    = 10 * time.Second
	// pagesAtOnce is how many pages of one chapter download at once.
	pagesAtOnce = 2
)

// defaultDownloadRetries are the waits before a failed download tries
// again, one per retry: a chapter fails for good on its third failed try,
// as in Suwayomi. Pauses, restarts and cancels use up no try.
var defaultDownloadRetries = []time.Duration{30 * time.Second, 2 * time.Minute}

// defaultDiskFullRetry is the wait before a download that failed for a
// full disk tries again. Such a try is not counted: the chapter waits for
// space until it downloads or is cancelled.
const defaultDiskFullRetry = 10 * time.Minute

// DownloadProgress reports a running download's state; Done and Total
// count pages. A zero ChapterID says the queue changed as a whole, so a
// batch of thousands is one report and not thousands.
type DownloadProgress struct {
	ChapterID model.ChapterID
	State     store.DownloadState
	Done      int
	Total     int
	Error     string
	RetryAt   time.Time // a failed download queued to try again then
}

// downloads is the download side of the manager.
type downloads struct {
	dir string
	// syncDir makes a file renamed into dir durable before its download is
	// marked done.
	syncDir func(string) error
	// createTemp creates the file a chapter is written to.
	createTemp func(dir, pattern string) (*os.File, error)
	// statFile stats a download file when checking whether it is gone; nil uses os.Stat.
	statFile func(string) (fs.FileInfo, error)
	// settleRetry spaces the tries to store how a download ended.
	settleRetry time.Duration
	wake        chan struct{}
	// atOnce is how many chapters download at once, never two of one
	// source: with pagesAtOnce, the queue is the only throttle on image
	// requests, at most pagesAtOnce in flight per source.
	atOnce atomic.Int64
	// maxBytes stops new downloads once finished ones take that much; 0
	// for no cap.
	maxBytes atomic.Int64

	// measure is held while deleting download rows and their files and
	// while the dispatcher measures the space downloads take, so it never
	// measures between a row going and its file going or, failing that,
	// joining unremoved: it would count that file nowhere and start a
	// download over the cap.
	measure sync.Mutex

	// claim serializes checking and claiming the directory; see
	// downloadsMarker.
	claim sync.Mutex

	// transitionMu serializes download DB state transitions (StartDownload vs
	// deletions, cancellations, remaps, and damaged requeues) with their
	// corresponding activeGen and running-map updates so a worker started
	// before a deletion is always invalidated and a worker started after a
	// deletion is never wiped by the older deletion.
	// Lock order: {lockSource, measure, claim} -> transitionMu -> {mu, reportMu}.
	transitionMu sync.Mutex

	// reportMu is a leaf mutex that serializes download report queueing and
	// guards reportSeq, activeGen, reportQueue, and reportDraining.
	// It is never held while calling notify or acquiring any other lock.
	reportMu       sync.Mutex
	reportSeq      uint64
	activeGen      map[model.ChapterID]uint64
	reportQueue    []DownloadProgress
	reportDraining bool

	mu sync.Mutex
	// missing holds downloads because the files of finished ones are
	// missing.
	missing bool
	// paused starts no download; it lasts until resumed or a restart.
	paused bool
	// full says finished downloads reached maxBytes when the dispatcher
	// last looked.
	full bool
	// unremoved holds the files of deleted downloads that could not be
	// removed yet, with their sizes: they still take space under maxBytes
	// until a retry removes them.
	unremoved        map[string]int64
	changed          func() // told when full or missing changes
	running          map[model.ChapterID]context.CancelFunc
	runningSource    map[model.ChapterID]model.SourceID
	remapGen         uint64
	progress         map[model.ChapterID][2]int
	notify           func(DownloadProgress)
	beforeStart      func(model.ChapterID)   // for tests, runs before StartDownload
	afterStart       func(model.ChapterID)   // for tests, runs after StartDownload
	beforeReport     func(DownloadProgress)  // for tests, runs before per-chapter report
	beforeInvalidate func([]model.ChapterID) // for tests, runs before invalidateAndReload
}

// OnDownloaderChange sets the function told when the queue as a whole
// stops or resumes for lack of space (DownloadsFull) or of the downloaded
// files (DownloadsMissing). It must not block.
func (m *Manager) OnDownloaderChange(fn func()) {
	m.dl.mu.Lock()
	m.dl.changed = fn
	m.dl.mu.Unlock()
}

// DownloadsFull reports whether finished downloads have reached the cap,
// so queued ones wait.
func (m *Manager) DownloadsFull() bool {
	m.dl.mu.Lock()
	defer m.dl.mu.Unlock()
	return m.dl.full
}

// SetDownloadsMax changes the cap on the space finished downloads take; 0
// for none. Lowering it deletes nothing, it only keeps new downloads from
// starting.
func (m *Manager) SetDownloadsMax(bytes int64) {
	m.dl.maxBytes.Store(max(bytes, 0))
	m.wakeDownloads()
}

func (m *Manager) setFull(full bool) {
	m.dl.mu.Lock()
	fn := m.dl.changed
	if m.dl.full == full {
		fn = nil
	}
	m.dl.full = full
	m.dl.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// overCap reports whether finished downloads, and deleted ones whose files
// are still there, take the cap or more.
func (m *Manager) overCap(unremoved int64) (bool, error) {
	limit := m.dl.maxBytes.Load()
	if limit <= 0 {
		return false, nil
	}
	used, err := m.cfg.DB.DownloadedBytes(m.ctx)
	return used+unremoved >= limit, err
}

// removeUnremoved tries again to remove the files deletions left behind,
// and reports how much space those still left take.
func (m *Manager) removeUnremoved() int64 {
	m.dl.mu.Lock()
	files := maps.Clone(m.dl.unremoved)
	m.dl.mu.Unlock()
	var left int64
	for file, size := range files {
		if err := os.Remove(filepath.Join(m.dl.dir, file)); err == nil || errors.Is(err, os.ErrNotExist) {
			m.dl.mu.Lock()
			delete(m.dl.unremoved, file)
			m.dl.mu.Unlock()
		} else {
			left += size
		}
	}
	return left
}

// OnDownload sets the function told about every download change. Callbacks
// are delivered in serialized order without holding internal manager locks;
// fn must not block.
func (m *Manager) OnDownload(fn func(DownloadProgress)) {
	m.dl.mu.Lock()
	m.dl.notify = fn
	m.dl.mu.Unlock()
}

func (m *Manager) beginDownloadReport(id model.ChapterID) uint64 {
	m.dl.reportMu.Lock()
	m.dl.reportSeq++
	gen := m.dl.reportSeq
	m.dl.activeGen[id] = gen
	m.dl.reportMu.Unlock()
	return gen
}

func (m *Manager) endDownloadReport(id model.ChapterID, gen uint64) {
	m.dl.reportMu.Lock()
	if m.dl.activeGen[id] == gen {
		delete(m.dl.activeGen, id)
	}
	m.dl.reportMu.Unlock()
}

// enqueueReportLocked appends p to the serialized report queue and reports
// whether the caller should invoke drainReports after releasing m.dl.reportMu.
func (m *Manager) enqueueReportLocked(p DownloadProgress) bool {
	m.dl.reportQueue = append(m.dl.reportQueue, p)
	if m.dl.reportDraining {
		return false
	}
	m.dl.reportDraining = true
	return true
}

// drainReports delivers queued download progress events in strict FIFO order
// without holding any internal manager lock across the registered callback.
func (m *Manager) drainReports() {
	done := false
	defer func() {
		if !done {
			m.dl.reportMu.Lock()
			m.dl.reportDraining = false
			m.dl.reportMu.Unlock()
		}
	}()
	for {
		m.dl.reportMu.Lock()
		if len(m.dl.reportQueue) == 0 {
			m.dl.reportDraining = false
			done = true
			m.dl.reportMu.Unlock()
			return
		}
		p := m.dl.reportQueue[0]
		m.dl.reportQueue[0] = DownloadProgress{}
		m.dl.reportQueue = m.dl.reportQueue[1:]
		if len(m.dl.reportQueue) == 0 {
			m.dl.reportQueue = nil
		}
		m.dl.reportMu.Unlock()

		m.dl.mu.Lock()
		fn := m.dl.notify
		m.dl.mu.Unlock()
		if fn != nil {
			fn(p)
		}
	}
}

// reportChapter enqueues a per-chapter progress update if gen is still active
// for id. When reloadIfStale is true and gen was invalidated (and the manager
// is not closing), it enqueues a queue reload instead so clients converge to
// the committed database state without reviving deleted rows.
func (m *Manager) reportChapter(id model.ChapterID, gen uint64, p DownloadProgress, reloadIfStale bool) {
	m.dl.mu.Lock()
	before := m.dl.beforeReport
	m.dl.mu.Unlock()
	if before != nil {
		before(p)
	}
	m.dl.reportMu.Lock()
	if m.dl.activeGen[id] == gen {
		drain := m.enqueueReportLocked(p)
		m.dl.reportMu.Unlock()
		if drain {
			m.drainReports()
		}
		return
	}
	var drain bool
	if reloadIfStale && m.ctx.Err() == nil {
		drain = m.enqueueReportLocked(DownloadProgress{})
	}
	m.dl.reportMu.Unlock()
	if drain {
		m.drainReports()
	}
}

// invalidateDownloadReports clears active report generations for ids.
// Callers must hold m.dl.transitionMu alongside the corresponding DB
// transition so generations started before the transition are always cleared
// and generations started for a later re-enqueue are never wiped.
func (m *Manager) invalidateDownloadReports(ids []model.ChapterID) {
	if len(ids) == 0 {
		return
	}
	m.dl.reportMu.Lock()
	for _, id := range ids {
		delete(m.dl.activeGen, id)
	}
	m.dl.reportMu.Unlock()
}

func (m *Manager) reportReloadFor(ids []model.ChapterID) {
	m.dl.mu.Lock()
	before := m.dl.beforeInvalidate
	m.dl.mu.Unlock()
	if before != nil {
		before(ids)
	}
	m.reportReload()
}

func (m *Manager) reportReload() {
	m.dl.reportMu.Lock()
	drain := m.enqueueReportLocked(DownloadProgress{})
	m.dl.reportMu.Unlock()
	if drain {
		m.drainReports()
	}
}

func (m *Manager) downloadsEnabled() error {
	if m.dl.dir == "" {
		return fmt.Errorf("%w: this server does not download", model.ErrUnavailable)
	}
	return nil
}

// startDownloads recovers the queue after a restart and starts the
// workers. The database is the truth: interrupted downloads are queued
// again, a finished download whose file is gone is forgotten, and files no
// download claims are removed. Without the files of any finished download it
// does neither, but holds downloads; see downloadsMarker.
func (m *Manager) startDownloads() error {
	if err := os.MkdirAll(m.dl.dir, 0o755); err != nil {
		return err
	}
	ctx := m.ctx
	if err := m.cfg.DB.RequeueInterrupted(ctx); err != nil {
		return err
	}
	if err := m.openDownloadsDir(ctx); errors.Is(err, errDownloadsMissing) {
		m.background(m.dispatch)
		return nil
	} else if err != nil {
		return err
	}
	done, err := m.cfg.DB.Downloads(ctx, store.DownloadDone)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	var lost []model.ChapterID
	for _, d := range done {
		_, err := os.Stat(filepath.Join(m.dl.dir, d.File))
		if errors.Is(err, fs.ErrNotExist) {
			m.log.Warn("downloaded chapter file is gone; forgetting the download", "chapter", d.ChapterID)
			lost = append(lost, d.ChapterID)
			continue
		}
		if err != nil {
			// Unreadable is not gone: keep the row and the file.
			m.log.Warn("cannot check a downloaded chapter file", "chapter", d.ChapterID, "err", err)
		}
		keep[d.File] = true
	}
	if _, err := m.cfg.DB.RemoveDownloads(ctx, lost, true); err != nil {
		return err
	}
	entries, err := os.ReadDir(m.dl.dir)
	if err != nil {
		return err
	}
	// The orphan ledger counts finished downloads a merge dropped. Under
	// this exclusive start, before the dispatcher, its files are the ones
	// to sweep; removal kept for a retry stays counted by the ledger instead of
	// also joining the in-memory unremoved map.
	if err := m.sweepDownloadLeftovers(ctx, entries, keep, os.Remove); err != nil {
		return err
	}
	if err := os.Remove(m.restoredFlag()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		m.log.Warn("removing the restore marker failed", "err", err)
	}
	m.background(m.dispatch)
	return nil
}

func (m *Manager) sweepDownloadLeftovers(ctx context.Context, entries []os.DirEntry, keep map[string]bool, remove func(string) error) error {
	orphans, err := m.cfg.DB.DownloadOrphans(ctx)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || name == downloadsMarker {
			continue
		}
		present[name] = true
		_, orphan := orphans[name]
		switch {
		case keep[name]:
			// A done row claims it now; only the ledger row is stale.
			if orphan {
				if err := m.cfg.DB.ClearDownloadOrphan(ctx, name); err != nil {
					return err
				}
			}
		case orphan:
			if err := remove(filepath.Join(m.dl.dir, name)); err == nil || errors.Is(err, os.ErrNotExist) {
				if err := m.cfg.DB.ClearDownloadOrphan(ctx, name); err != nil {
					return err
				}
			} else {
				m.log.Warn("removing a merged download file failed; will retry on the next start", "file", name, "err", err)
			}
		default:
			m.removeLeftover(e, remove)
		}
	}
	// A ledger file that is not in the directory is gone.
	for name := range orphans {
		if !present[name] {
			if err := m.cfg.DB.ClearDownloadOrphan(ctx, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) removeLeftover(e os.DirEntry, remove func(string) error) {
	if err := remove(filepath.Join(m.dl.dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.log.Warn("removing a leftover download file failed; trying again later", "file", e.Name(), "err", err)
		if info, err := e.Info(); err == nil {
			m.dl.mu.Lock()
			m.dl.unremoved[e.Name()] = info.Size()
			m.dl.mu.Unlock()
		}
	}
}

func (m *Manager) wakeDownloads() {
	select {
	case m.dl.wake <- struct{}{}:
	default:
	}
}

// QueueDownloads wakes the dispatcher only after the new tasks commit.
func (m *Manager) QueueDownloads(ctx context.Context, ids []model.ChapterID, keep bool) ([]store.DownloadTask, error) {
	if err := m.downloadsEnabled(); err != nil {
		return nil, err
	}
	tasks, err := m.cfg.DB.QueueDownloads(ctx, ids, keep)
	if err == nil && len(tasks) > 0 {
		m.queueChanged()
	}
	return tasks, err
}

// EnqueueDownloads queues chapters for download.
func (m *Manager) EnqueueDownloads(ctx context.Context, ids []model.ChapterID) (int, error) {
	tasks, err := m.QueueDownloads(ctx, ids, false)
	return len(tasks), err
}

// RemoveDownloads cancels queued, running and failed downloads of the
// chapters, and with withDone also deletes finished ones and their files.
func (m *Manager) RemoveDownloads(ctx context.Context, ids []model.ChapterID, withDone bool) error {
	if err := m.downloadsEnabled(); err != nil {
		return err
	}
	return m.deleteDownloads(func() ([]store.Download, error) { return m.cfg.DB.RemoveDownloads(ctx, ids, withDone) })
}

// DeleteDownloads removes downloads, returning the remaining counts from
// the same transaction as the deletion and the manga whose downloads were
// actually removed.
func (m *Manager) DeleteDownloads(ctx context.Context, ids []model.ChapterID) ([]store.MangaDownloads, []model.MangaID, error) {
	return m.deleteAndCount(ctx, ids, nil)
}

// DeleteCompletedDownload leaves replacements and unfinished tasks untouched.
func (m *Manager) DeleteCompletedDownload(ctx context.Context, task store.DownloadTask) ([]store.MangaDownloads, []model.MangaID, error) {
	return m.deleteAndCount(ctx, []model.ChapterID{task.Chapter}, &task)
}

func (m *Manager) deleteAndCount(ctx context.Context, ids []model.ChapterID, expected *store.DownloadTask) ([]store.MangaDownloads, []model.MangaID, error) {
	if err := m.downloadsEnabled(); err != nil {
		return nil, nil, err
	}
	var gone []store.Download
	var manga []store.MangaDownloads
	err := m.deleteDownloads(func() ([]store.Download, error) {
		var err error
		gone, manga, err = m.cfg.DB.DeleteDownloads(ctx, ids, expected)
		return gone, err
	})
	if err != nil {
		return nil, nil, err
	}
	return manga, downloadedMangaIDs(gone), nil
}

// DeleteReadDownloads deletes the downloads of chapters reader has just
// finished that nobody wants kept (see store.DeleteReadDownloads), stopping
// any still running, and returns the manga they belong to.
func (m *Manager) DeleteReadDownloads(ctx context.Context, reader model.UserID, chapters []model.ChapterID, optIn string) ([]model.MangaID, error) {
	if m.dl.dir == "" {
		return nil, nil
	}
	var gone []store.Download
	if err := m.deleteDownloads(func() (_ []store.Download, err error) {
		gone, err = m.cfg.DB.DeleteReadDownloads(ctx, reader, chapters, optIn)
		return gone, err
	}); err != nil {
		return nil, err
	}
	return downloadedMangaIDs(gone), nil
}

func downloadedMangaIDs(gone []store.Download) []model.MangaID {
	var manga []model.MangaID
	for _, d := range gone {
		if !slices.Contains(manga, d.MangaID) {
			manga = append(manga, d.MangaID)
		}
	}
	return manga
}

// deleteDownloads runs del, which deletes download rows, and cleans up
// after the deleted ones, holding dl.measure across deletion and file removal,
// dl.transitionMu across deletion + generation invalidation/cancellation, and
// broadcasting outside all locks.
func (m *Manager) deleteDownloads(del func() ([]store.Download, error)) error {
	var ids []model.ChapterID
	var err error
	func() {
		m.dl.measure.Lock()
		defer m.dl.measure.Unlock()
		var gone []store.Download
		func() {
			m.dl.transitionMu.Lock()
			defer m.dl.transitionMu.Unlock()
			gone, err = del()
			if err == nil && len(gone) > 0 {
				ids = make([]model.ChapterID, len(gone))
				for i, d := range gone {
					ids[i] = d.ChapterID
				}
				m.invalidateDownloadReports(ids)
				m.cancelRunning(ids)
			}
		}()
		if err != nil {
			return
		}
		for _, d := range gone {
			m.removeFile(d)
		}
	}()
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		m.reportReloadFor(ids)
		m.wakeDownloads() // space for the queue, perhaps
	}
	return nil
}

// removeFile deletes the file of a download whose row no longer claims it.
func (m *Manager) removeFile(d store.Download) {
	if d.File == "" {
		return
	}
	// Windows keeps a file that is being read; the dispatcher tries again,
	// and so does the next start.
	if err := os.Remove(filepath.Join(m.dl.dir, d.File)); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.log.Warn("removing a download file failed; trying again later", "chapter", d.ChapterID, "err", err)
		m.dl.mu.Lock()
		m.dl.unremoved[d.File] = d.Size
		m.dl.mu.Unlock()
		m.wakeDownloads()
	}
}

func (m *Manager) cancelRunning(ids []model.ChapterID) {
	if len(ids) == 0 {
		return
	}
	m.dl.mu.Lock()
	for _, id := range ids {
		if cancel, ok := m.dl.running[id]; ok {
			cancel()
		}
	}
	m.dl.mu.Unlock()
}

func (m *Manager) sourceBusyLocked(src model.SourceID, exclude model.ChapterID) bool {
	for cid, s := range m.dl.runningSource {
		if cid != exclude && s == src {
			return true
		}
	}
	return false
}

// applyDownloadsAffectedLocked reconciles in-memory download worker state
// immediately after a committed chapter merge or source remap while holding
// m.dl.transitionMu. It updates live source slot ownership, cancels affected
// running workers, and invalidates their report generations.
func (m *Manager) applyDownloadsAffectedLocked(chapters []model.ChapterID, remaps map[model.SourceID]model.SourceID) {
	if len(chapters) == 0 && len(remaps) == 0 {
		return
	}
	m.dl.mu.Lock()
	if len(remaps) > 0 {
		m.dl.remapGen++
		for cid, src := range m.dl.runningSource {
			for range len(remaps) {
				next, ok := remaps[src]
				if !ok || next == src {
					break
				}
				src = next
			}
			m.dl.runningSource[cid] = src
		}
	}
	for _, id := range chapters {
		if cancel, ok := m.dl.running[id]; ok {
			cancel()
		}
	}
	m.dl.mu.Unlock()
	if len(chapters) > 0 {
		m.invalidateDownloadReports(chapters)
	}
}

// notifyDownloadsAffected broadcasts a queue reload event and wakes the
// dispatcher after applyDownloadsAffectedLocked, without holding internal locks.
func (m *Manager) notifyDownloadsAffected(chapters []model.ChapterID, remaps map[model.SourceID]model.SourceID) {
	if len(chapters) == 0 && len(remaps) == 0 {
		return
	}
	if len(chapters) > 0 {
		m.reportReloadFor(chapters)
	}
	m.wakeDownloads()
}

// PauseDownloads stops running downloads, which go back to their places
// in the queue, and starts no more until ResumeDownloads or a restart.
func (m *Manager) PauseDownloads() error {
	if err := m.downloadsEnabled(); err != nil {
		return err
	}
	m.dl.mu.Lock()
	m.dl.paused = true
	for _, cancel := range m.dl.running {
		cancel()
	}
	m.dl.mu.Unlock()
	return nil
}

// ResumeDownloads undoes PauseDownloads. It also ends the hold on missing
// files if they are back, and fails with model.ErrConflict if they are not.
func (m *Manager) ResumeDownloads() error {
	if err := m.downloadsEnabled(); err != nil {
		return err
	}
	if err := m.recheckDownloadsDir(m.ctx); err != nil {
		return err
	}
	m.dl.mu.Lock()
	m.dl.paused = false
	m.dl.mu.Unlock()
	m.wakeDownloads()
	return nil
}

// DownloadsPaused reports whether downloads are paused.
func (m *Manager) DownloadsPaused() bool {
	m.dl.mu.Lock()
	defer m.dl.mu.Unlock()
	return m.dl.paused
}

// MoveDownload moves a chapter to index to of the queue that Queue lists.
func (m *Manager) MoveDownload(ctx context.Context, id model.ChapterID, to int) error {
	if err := m.downloadsEnabled(); err != nil {
		return err
	}
	if err := m.cfg.DB.MoveDownload(ctx, id, to); err != nil {
		return err
	}
	m.reportReload()
	m.wakeDownloads()
	return nil
}

// QueuedDownload is a download that is not done, with its live progress.
type QueuedDownload struct {
	store.Download
	Done int // pages so far, while downloading
}

// Queue lists downloads that are not done, in queue order.
func (m *Manager) Queue(ctx context.Context) ([]QueuedDownload, error) {
	if err := m.downloadsEnabled(); err != nil {
		return nil, err
	}
	ds, err := m.cfg.DB.Downloads(ctx, store.DownloadQueued, store.DownloadDownloading, store.DownloadFailed)
	if err != nil {
		return nil, err
	}
	out := make([]QueuedDownload, len(ds))
	m.dl.mu.Lock()
	for i, d := range ds {
		out[i] = QueuedDownload{Download: d}
		if p, ok := m.dl.progress[d.ChapterID]; ok {
			out[i].Done, out[i].Pages = p[0], p[1]
		}
	}
	m.dl.mu.Unlock()
	return out, nil
}

// SetLimits changes how many chapters download at once and how many
// sources a library update asks at once; zero leaves a limit as it is.
// Lowering the download limit lets running downloads finish.
func (m *Manager) SetLimits(downloads, updateSources int) {
	if downloads > 0 {
		m.dl.atOnce.Store(int64(downloads))
		m.wakeDownloads()
	} else if m.dl.atOnce.Load() == 0 {
		m.dl.atOnce.Store(3)
	}
	if updateSources > 0 {
		m.updateSources.Store(int64(updateSources))
	} else if m.updateSources.Load() == 0 {
		m.updateSources.Store(3)
	}
}

// dispatch starts queued downloads, at most atOnce at once and one per
// source, until the manager closes.
func (m *Manager) dispatch() {
	finished := make(chan struct{})
	running := 0
	var retry <-chan time.Time  // after a database error
	var due <-chan time.Time    // when the next failed download may try again
	var remove <-chan time.Time // when to try again to remove deleted files
	for {
		remove = nil
		m.dl.measure.Lock()
		unremoved := m.removeUnremoved()
		// Fullness is kept current while paused or busy too, for clients
		// to show. Running downloads finish though they may pass the cap;
		// the next waits until space is freed or the cap is raised.
		full, err := m.overCap(unremoved)
		m.dl.measure.Unlock()
		if unremoved > 0 {
			remove = time.After(retryAfter)
		}
		if err != nil {
			if m.ctx.Err() == nil {
				m.log.Error("measuring finished downloads failed", "err", err)
				retry = time.After(retryAfter)
			}
		} else {
			m.setFull(full)
		}
		maxDownloads := int(m.dl.atOnce.Load())
		if err == nil && running < maxDownloads && !full && !m.DownloadsPaused() && !m.DownloadsMissing() {
			now := time.Now()
			limit := maxDownloads - running
			m.dl.mu.Lock()
			gen := m.dl.remapGen
			var busySources []model.SourceID
			for _, src := range m.dl.runningSource {
				if !slices.Contains(busySources, src) {
					busySources = append(busySources, src)
				}
			}
			m.dl.mu.Unlock()
			queue, next, err := m.cfg.DB.NextQueuedDownloads(m.ctx, now, busySources, limit)
			if err != nil && m.ctx.Err() == nil {
				m.log.Error("reading the download queue failed", "err", err)
				retry = time.After(retryAfter)
			}
			due = nil
			skipped := false
			for _, d := range queue {
				if running >= maxDownloads {
					break
				}
				if err := m.checkDownloadsDir(m.ctx); err != nil {
					if !errors.Is(err, errDownloadsMissing) && m.ctx.Err() == nil {
						m.log.Error("checking the downloads directory failed", "err", err)
						retry = time.After(retryAfter)
					}
					break
				}
				ctx, cancel := context.WithCancel(m.ctx)
				m.dl.mu.Lock()
				stopped := m.dl.paused || m.dl.missing
				remapped := m.dl.remapGen != gen
				sourceBusy := !stopped && !remapped && m.sourceBusyLocked(d.SourceID, 0)
				beforeStart := m.dl.beforeStart
				if !stopped && !remapped && !sourceBusy {
					m.dl.running[d.ChapterID] = cancel
					m.dl.runningSource[d.ChapterID] = d.SourceID
				}
				m.dl.mu.Unlock()
				if stopped { // since the queue was read
					cancel()
					break
				}
				if remapped {
					cancel()
					skipped = true
					break
				}
				if sourceBusy {
					cancel()
					skipped = true
					continue
				}
				if beforeStart != nil {
					beforeStart(d.ChapterID)
				}
				var ok bool
				var err error
				var dlGen uint64
				func() {
					m.dl.transitionMu.Lock()
					defer m.dl.transitionMu.Unlock()
					ok, err = m.cfg.DB.StartDownload(m.ctx, d.ChapterID)
					if ok {
						dlGen = m.beginDownloadReport(d.ChapterID)
					}
				}()
				if err != nil && m.ctx.Err() == nil {
					m.log.Error("starting a download failed", "chapter", d.ChapterID, "err", err)
					retry = time.After(retryAfter)
				}
				if !ok {
					m.dl.mu.Lock()
					delete(m.dl.running, d.ChapterID)
					delete(m.dl.runningSource, d.ChapterID)
					m.dl.mu.Unlock()
					cancel()
					if err == nil {
						skipped = true
					}
					continue // cancelled meanwhile
				}
				m.dl.mu.Lock()
				afterStart := m.dl.afterStart
				collision := m.dl.remapGen != gen && m.sourceBusyLocked(m.dl.runningSource[d.ChapterID], d.ChapterID)
				m.dl.mu.Unlock()
				if collision {
					cancel()
				}
				if afterStart != nil {
					afterStart(d.ChapterID)
				}
				if ctx.Err() != nil {
					var tr store.DownloadTransition
					var err error
					if m.ctx.Err() == nil {
						tr, err = m.cfg.DB.RequeueDownload(m.ctx, d.ChapterID)
					}
					// If that was not stored, download below, which stops at
					// once for its cancelled ctx, keeps trying.
					if err == nil || m.ctx.Err() != nil {
						switch tr {
						case store.DownloadUpdated:
							m.reportChapter(d.ChapterID, dlGen, DownloadProgress{ChapterID: d.ChapterID, State: store.DownloadQueued}, true)
						case store.DownloadRemoved:
							m.reportReload()
						}
						m.endDownloadReport(d.ChapterID, dlGen)
						m.dl.mu.Lock()
						stopped = m.dl.paused || m.dl.missing
						delete(m.dl.running, d.ChapterID)
						delete(m.dl.runningSource, d.ChapterID)
						m.dl.mu.Unlock()
						cancel()
						if stopped || m.ctx.Err() != nil {
							break
						}
						skipped = true
						continue
					}
				}
				running++
				started := m.background(func() {
					m.download(ctx, d, dlGen)
					m.dl.mu.Lock()
					delete(m.dl.running, d.ChapterID)
					delete(m.dl.runningSource, d.ChapterID)
					delete(m.dl.progress, d.ChapterID)
					m.dl.mu.Unlock()
					cancel()
					select {
					case finished <- struct{}{}:
					case <-m.ctx.Done():
					}
				})
				if !started {
					m.endDownloadReport(d.ChapterID, dlGen)
					m.dl.mu.Lock()
					delete(m.dl.running, d.ChapterID)
					delete(m.dl.runningSource, d.ChapterID)
					m.dl.mu.Unlock()
					cancel()
					return
				}
			}
			if skipped && running < maxDownloads && !m.DownloadsPaused() && !m.DownloadsMissing() {
				m.wakeDownloads()
			}
			if !next.IsZero() && running < maxDownloads {
				due = time.After(next.Sub(now))
			}
		}
		select {
		case <-m.ctx.Done():
			return
		case <-finished:
			running--
		case <-m.dl.wake:
		case <-retry:
			retry = nil
		case <-due:
			due = nil
		case <-remove:
		}
	}
}

// download fetches every page of a chapter into a stored (uncompressed)
// CBZ, so a page can be served as it is. A chapter is all or nothing: on
// any failure no file stays behind.
func (m *Manager) download(ctx context.Context, d store.Download, gen uint64) {
	id := d.ChapterID
	defer m.endDownloadReport(id, gen)
	var pages int
	var finished bool
	err := ctx.Err()
	if err == nil {
		m.reportChapter(id, gen, DownloadProgress{ChapterID: id, State: store.DownloadDownloading}, false)
		pages, finished, err = m.writeChapter(ctx, id, gen)
	}
	if err == nil {
		if finished {
			m.reportChapter(id, gen, DownloadProgress{ChapterID: id, State: store.DownloadDone, Done: pages, Total: pages}, true)
			m.mangaChanged([]model.MangaID{d.MangaID})
		} else if m.ctx.Err() == nil {
			m.reportReload()
		}
		return
	}
	switch {
	case m.ctx.Err() != nil:
		// Shutting down: the row stays "downloading" and is queued again
		// at the next start.
	case ctx.Err() != nil || errors.Is(err, errDownloadsMissing):
		// Paused, cancelled, or held because the downloads volume went away.
		// A cancel has deleted the row and reported it, so only a pause or
		// hold finds it to put back.
		tr := m.settle(id, func() (store.DownloadTransition, error) { return m.cfg.DB.RequeueDownload(m.ctx, id) })
		switch tr {
		case store.DownloadUpdated:
			m.reportChapter(id, gen, DownloadProgress{ChapterID: id, State: store.DownloadQueued}, true)
		case store.DownloadRemoved:
			m.reportReload()
		default:
			if m.ctx.Err() == nil {
				m.reportReload()
			}
		}
	case noSpace(err):
		// Not the chapter's fault, and every chapter would fail alike:
		// the try is not counted, and the chapter waits for space.
		wait := m.cfg.DiskFullRetry
		if wait <= 0 {
			wait = defaultDiskFullRetry
		}
		again := time.Now().Add(wait)
		msg := "the disk is full: " + err.Error()
		m.log.Warn("download failed: the disk is full", "chapter", id, "err", err, "retryAt", again)
		tr := m.settle(id, func() (store.DownloadTransition, error) { return m.cfg.DB.PostponeDownload(m.ctx, id, msg, again) })
		switch tr {
		case store.DownloadUpdated:
			m.reportChapter(id, gen, DownloadProgress{ChapterID: id, State: store.DownloadQueued, Error: msg, RetryAt: again}, true)
		case store.DownloadRemoved:
			m.reportReload()
		default:
			if m.ctx.Err() == nil {
				m.reportReload()
			}
		}
	default:
		// d was read before this try started.
		waits := m.cfg.DownloadRetries
		if waits == nil {
			waits = defaultDownloadRetries
		}
		var again time.Time
		if failed := d.Tries + 1; failed <= len(waits) {
			again = time.Now().Add(waits[failed-1])
		}
		m.log.Warn("download failed", "chapter", id, "err", err, "retry", !again.IsZero())
		tr := m.settle(id, func() (store.DownloadTransition, error) { return m.cfg.DB.FailDownload(m.ctx, id, err.Error(), again) })
		switch {
		case tr == store.DownloadRemoved || (tr == store.DownloadUnchanged && m.ctx.Err() == nil):
			m.reportReload()
		case tr != store.DownloadUpdated:
		case again.IsZero():
			m.reportChapter(id, gen, DownloadProgress{ChapterID: id, State: store.DownloadFailed, Error: err.Error()}, true)
		default:
			m.reportChapter(id, gen, DownloadProgress{ChapterID: id, State: store.DownloadQueued, Error: err.Error(), RetryAt: again}, true)
		}
	}
}

// noSpace reports whether a download failed for lack of space, for its file
// or for recording it in the database.
func noSpace(err error) bool { return isDiskFull(err) || store.IsFull(err) }

// settle stores how a running download ended, trying again until that
// works or the manager closes: the write can fail too, on a full disk for
// one, and nothing before a restart picks up a row left "downloading".
func (m *Manager) settle(id model.ChapterID, write func() (store.DownloadTransition, error)) store.DownloadTransition {
	for {
		tr, err := write()
		if err == nil || m.ctx.Err() != nil {
			return tr
		}
		m.log.Error("recording how a download ended failed; trying again", "chapter", id, "err", err)
		select {
		case <-m.ctx.Done():
			return store.DownloadUnchanged
		case <-time.After(m.dl.settleRetry):
		}
	}
}

func (m *Manager) writeChapter(ctx context.Context, id model.ChapterID, gen uint64) (pages int, finished bool, err error) {
	c, err := m.cfg.DB.Chapter(ctx, id)
	if err != nil {
		return 0, false, err
	}
	list, err := m.pageList(ctx, c, false, false)
	if err != nil {
		return 0, false, err
	}
	n := len(list.pages)
	if err := m.checkDownloadsDir(ctx); err != nil {
		return 0, false, err
	}
	tmp, err := m.dl.createTemp(m.dl.dir, ".tmp-*")
	if err != nil {
		return 0, false, err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	zw := zip.NewWriter(tmp)
	last := time.Time{}
	// Pages are fetched pagesAtOnce at a time and written in order. A
	// page's slot frees once it is written, so no more than pagesAtOnce
	// are held, and progress counts written pages only.
	type result struct {
		f   fetched
		err error
	}
	fetchCtx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		stop()
		wg.Wait()
	}()
	results := make([]chan result, n)
	fetch := func(i int) {
		results[i] = make(chan result, 1)
		wg.Go(func() {
			f, err := m.downloadPage(fetchCtx, c, i)
			results[i] <- result{f, err}
		})
	}
	for i := range min(pagesAtOnce, n) {
		fetch(i)
	}
	for i := range n {
		r := <-results[i]
		results[i] = nil
		f, err := r.f, r.err
		if err != nil {
			return 0, false, err
		}
		if f.cached || len(f.data) == 0 {
			return 0, false, fmt.Errorf("page %d of chapter %d is empty", i+1, id)
		}
		ct := imageType(f.data, f.contentType)
		if ct == "" {
			return 0, false, fmt.Errorf("page %d of chapter %d is not an image", i+1, id)
		}
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name: fmt.Sprintf("%04d%s", i+1, extension(ct)), Comment: ct,
			Method: zip.Store, Modified: time.Now(), Extra: pageSumExtra(f.data),
		})
		if err != nil {
			return 0, false, err
		}
		if _, err := w.Write(f.data); err != nil {
			return 0, false, err
		}
		if next := i + pagesAtOnce; next < n {
			fetch(next)
		}
		m.dl.mu.Lock()
		m.dl.progress[id] = [2]int{i + 1, n}
		m.dl.mu.Unlock()
		if time.Since(last) >= progressEvery {
			last = time.Now()
			m.reportChapter(id, gen, DownloadProgress{ChapterID: id, State: store.DownloadDownloading, Done: i + 1, Total: n}, false)
		}
	}
	// A page fetch lists the chapter again when its image links expired,
	// and the source may list other pages by then: the chapter is not done
	// with the pages of a list the source no longer has.
	if list, err = m.pageList(ctx, c, false, false); err != nil {
		return 0, false, err
	}
	if len(list.pages) != n {
		return 0, false, fmt.Errorf("the source listed %d pages of chapter %d and now lists %d", n, id, len(list.pages))
	}
	if err = zw.Close(); err != nil {
		return 0, false, err
	}
	if err = tmp.Sync(); err != nil {
		return 0, false, err
	}
	info, err := tmp.Stat()
	if err != nil {
		return 0, false, err
	}
	if err = tmp.Close(); err != nil {
		return 0, false, err
	}
	finished, err = m.commitDownload(ctx, id, tmp.Name(), n, info.Size())
	if err != nil {
		return 0, false, err
	}
	return n, finished, nil
}

// commitDownload rechecks the downloads directory claim and cancellation under
// dl.claim before moving tmpPath into place and recording the download as done.
func (m *Manager) commitDownload(ctx context.Context, id model.ChapterID, tmpPath string, pages int, size int64) (bool, error) {
	var r [6]byte
	rand.Read(r[:])
	file := fmt.Sprintf("%d-%s.cbz", id, hex.EncodeToString(r[:]))

	m.dl.claim.Lock()
	changed, err := m.checkClaimLocked(ctx)
	if err != nil {
		m.dl.claim.Unlock()
		if changed {
			m.holdChanged()
		}
		return false, err
	}
	if err := ctx.Err(); err != nil {
		m.dl.claim.Unlock()
		return false, err
	}
	if err := os.Rename(tmpPath, filepath.Join(m.dl.dir, file)); err != nil {
		m.dl.claim.Unlock()
		return false, err
	}
	// The row is marked done next, so the file's name must be durable
	// first: a power loss would otherwise leave a done row whose file is
	// gone, and the next start would forget the download. A directory
	// that cannot be synced is no worse off than before.
	if err := m.dl.syncDir(m.dl.dir); err != nil {
		m.log.Warn("syncing the downloads directory failed", "chapter", id, "err", err)
	}
	ok, ferr := m.cfg.DB.FinishDownload(m.ctx, id, file, pages, size)
	if ferr == nil && ok {
		m.dl.claim.Unlock()
		return true, nil
	}
	// No row took the file, so it must go before releasing dl.claim.
	m.removeFile(store.Download{ChapterID: id, File: file, Size: size})
	m.dl.claim.Unlock()
	if ferr == nil {
		// The row was cancelled, or a refresh moved it to a successor
		// chapter, where it is queued again.
		return false, nil
	}
	return false, ferr
}

// downloadPage takes a page from the cache when a reader put it there, or
// fetches it without filling the cache: a long queue would otherwise evict
// what readers are using.
func (m *Manager) downloadPage(ctx context.Context, c model.Chapter, index int) (fetched, error) {
	key, flight := m.chapterPageKey(ctx, c, index)
	for {
		if err := ctx.Err(); err != nil {
			return fetched{}, err
		}
		if im := m.cached(key); im != nil {
			data, err := io.ReadAll(im.Body)
			im.Close()
			if err == nil && len(data) > 0 {
				if ct := imageType(data, im.ContentType); ct != "" {
					return fetched{contentType: ct, data: data, at: im.ModTime}, nil
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return fetched{}, err
		}
		// Not kept: a pause or cancel stops the fetch unless a reader waits too.
		// A concurrent reader or prefetch Flight may return a cache-hit sentinel
		// (f.cached == true); re-read the cache and, if evicted or unreadable,
		// retry through the shared Flight so concurrent readers still share it.
		f, err := m.fetches.Do(ctx, flight, false, func(ctx context.Context) (fetched, error) {
			return m.fetchPage(ctx, c, index)
		})
		if err != nil {
			return fetched{}, err
		}
		if f.cached {
			continue
		}
		if len(f.data) == 0 || imageType(f.data, f.contentType) == "" {
			return fetched{}, fmt.Errorf("page %d of chapter %d is not an image", index+1, c.ID)
		}
		return f, nil
	}
}

var imageExt = map[string]string{
	"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp", "image/gif": ".gif",
	"image/avif": ".avif", "image/bmp": ".bmp", "image/jxl": ".jxl", "image/tiff": ".tiff",
	"image/heic": ".heic", "image/heif": ".heif",
}

func extension(contentType string) string {
	if ext, ok := imageExt[contentType]; ok {
		return ext
	}
	return ".img"
}

// downloadOf returns a chapter's finished download whose file is in place.
func (m *Manager) downloadOf(ctx context.Context, id model.ChapterID) (store.Download, bool, error) {
	if m.dl.dir == "" {
		return store.Download{}, false, nil
	}
	d, err := m.cfg.DB.Download(ctx, id)
	if errors.Is(err, model.ErrNotFound) || (err == nil && d.State != store.DownloadDone) {
		return store.Download{}, false, nil
	}
	if err != nil {
		return store.Download{}, false, err
	}
	if _, err := os.Stat(filepath.Join(m.dl.dir, d.File)); err != nil {
		m.log.Warn("downloaded chapter file is gone; reading from the source", "chapter", id)
		return store.Download{}, false, nil
	}
	return d, true, nil
}

// downloadedPage reads one page out of a chapter's CBZ. The whole entry
// is read and the file closed at once, so a delete on Windows is not kept
// waiting by a slow reader.
func (m *Manager) downloadedPage(d store.Download, index int) (*images.Image, error) {
	zr, err := zip.OpenReader(filepath.Join(m.dl.dir, d.File))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return readDownloadedPage(d, zr.File, index)
}

func readDownloadedPage(d store.Download, files []*zip.File, index int) (*images.Image, error) {
	if index >= len(files) {
		return nil, fmt.Errorf("%w: chapter %d has %d pages", model.ErrNotFound, d.ChapterID, len(files))
	}
	rc, err := files[index].Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	// Reading on to EOF has the archive check the size and checksum.
	data, err := readImage(rc, int64(min(files[index].UncompressedSize64, maxImage+1)))
	if err != nil {
		return nil, err
	}
	if len(data) > maxImage {
		return nil, fmt.Errorf("page %d of chapter %d is too large", index+1, d.ChapterID)
	}
	ct := archiveEntryImageType(files[index], data)
	if ct == "" {
		return nil, fmt.Errorf("page %d of chapter %d is not an image", index+1, d.ChapterID)
	}
	if sum, ok := pageSum(files[index]); ok {
		return images.FromSum(ct, data, sum, d.CompletedAt), nil
	}
	return images.FromBytes(ct, data, d.CompletedAt), nil
}

// archiveEntryImageType returns the MIME type of a CBZ entry given its
// header and leading bytes (at least 512 when available), or "" if the
// entry is empty or not a recognized image.
func archiveEntryImageType(e *zip.File, head []byte) string {
	if len(head) == 0 {
		return ""
	}
	// New archives record the type even for pages without a known extension.
	// Older archives with known extensions carry the same information in the name.
	declared := e.Comment
	if declared == "" {
		for t, ext := range imageExt {
			if ext == path.Ext(e.Name) {
				declared = t
				break
			}
		}
	}
	ct := imageType(head, declared)
	if ct == "" && declared == "" && path.Ext(e.Name) == ".img" && http.DetectContentType(head) == "application/octet-stream" {
		ct = legacyArchiveImageType(head)
	}
	return ct
}

// pageSumID tags the extra field in which an archive entry records the
// SHA-256 sum of its bytes, so that serving a page does not hash it again.
// The field holds the CRC-32 of the bytes the sum is of, then the sum;
// readers that do not know the field skip it.
const pageSumID = 0x6873 // "sh"

func pageSumExtra(data []byte) []byte {
	b := binary.LittleEndian.AppendUint16(nil, pageSumID)
	b = binary.LittleEndian.AppendUint16(b, 4+sha256.Size)
	b = binary.LittleEndian.AppendUint32(b, crc32.ChecksumIEEE(data))
	sum := sha256.Sum256(data)
	return append(b, sum[:]...)
}

// pageSum is the sum an entry records, if it records one for its bytes.
// Its bytes, once read to the end, have the entry's CRC-32, so a sum
// recorded for other bytes, carried over by a tool that rewrote the
// entry, is not used.
func pageSum(f *zip.File) (sum [sha256.Size]byte, ok bool) {
	for b := f.Extra; len(b) >= 4; {
		id, n := binary.LittleEndian.Uint16(b), int(binary.LittleEndian.Uint16(b[2:]))
		b = b[4:]
		if n > len(b) {
			break
		}
		if id == pageSumID && n == 4+sha256.Size && binary.LittleEndian.Uint32(b) == f.CRC32 {
			copy(sum[:], b[4:n])
			return sum, true
		}
		b = b[n:]
	}
	return sum, false
}

// Some older archives used .img without saving the MIME type. Recognize
// formats with an unambiguous signature when the HTTP sniffer misses them.
func legacyArchiveImageType(data []byte) string {
	if len(data) < 12 {
		return ""
	}
	switch {
	case bytes.HasPrefix(data, []byte("II*\x00")), bytes.HasPrefix(data, []byte("MM\x00*")):
		return "image/tiff"
	case bytes.HasPrefix(data, []byte("\xff\x0a")), bytes.HasPrefix(data, []byte("\x00\x00\x00\x0cJXL \x0d\x0a\x87\x0a")):
		return "image/jxl"
	case string(data[4:8]) == "ftyp":
		switch string(data[8:12]) {
		case "avif", "avis":
			return "image/avif"
		case "heic", "heix", "hevc", "hevx":
			return "image/heic"
		case "mif1", "msf1":
			return "image/heif"
		}
	}
	return ""
}

func (m *Manager) queueChanged() {
	m.reportReload()
	m.wakeDownloads()
}

func (m *Manager) EnqueueKeptDownloads(ctx context.Context, ids []model.ChapterID) (int, error) {
	tasks, err := m.QueueDownloads(ctx, ids, true)
	return len(tasks), err
}

// CancelRunningDownloads stops in-flight downloads for the given chapters and
// notifies the queue dispatcher and subscribers.
func (m *Manager) CancelRunningDownloads(ids []model.ChapterID) {
	if m.dl.dir == "" || len(ids) == 0 {
		return
	}
	func() {
		m.dl.transitionMu.Lock()
		defer m.dl.transitionMu.Unlock()
		m.invalidateDownloadReports(ids)
		m.cancelRunning(ids)
	}()
	m.reportReloadFor(ids)
	m.wakeDownloads()
}

// ReleaseDownloadAhead runs fn (which releases download_ahead references in
// the database, such as deleting a user) under transitionMu so active report
// generations for both unreferenced running downloads and trigger-deleted
// queued/failed downloads are invalidated atomically with the DB mutation,
// cancels running workers, and broadcasts a reload outside all locks.
func (m *Manager) ReleaseDownloadAhead(fn func() (store.DownloadAheadRelease, error)) error {
	if m.dl.dir == "" {
		_, err := fn()
		return err
	}
	var affected []model.ChapterID
	var err error
	func() {
		m.dl.transitionMu.Lock()
		defer m.dl.transitionMu.Unlock()
		var rel store.DownloadAheadRelease
		rel, err = fn()
		if err != nil {
			return
		}
		affected = rel.Affected()
		if len(affected) > 0 {
			m.invalidateDownloadReports(affected)
		}
		if len(rel.Running) > 0 {
			m.cancelRunning(rel.Running)
		}
	}()
	if err != nil {
		return err
	}
	if len(affected) > 0 {
		m.reportReloadFor(affected)
		m.wakeDownloads()
	}
	return nil
}

func (m *Manager) SetDownloadAhead(ctx context.Context, uid model.UserID, anchor model.ChapterID, choices []store.DownloadChoice) (int, []model.ChapterID, error) {
	if err := m.downloadsEnabled(); err != nil {
		return 0, nil, err
	}
	var n int
	var selected []model.ChapterID
	var affected []model.ChapterID
	var err error
	func() {
		m.dl.transitionMu.Lock()
		defer m.dl.transitionMu.Unlock()
		var rel store.DownloadAheadRelease
		n, selected, rel, err = m.cfg.DB.SetDownloadAhead(ctx, uid, anchor, choices)
		if err != nil {
			return
		}
		affected = rel.Affected()
		if len(affected) > 0 {
			m.invalidateDownloadReports(affected)
		}
		if len(rel.Running) > 0 {
			m.cancelRunning(rel.Running)
		}
	}()
	// A replacement may remove pending work without adding a chapter.
	if err == nil {
		if len(affected) > 0 {
			m.reportReloadFor(affected)
			m.wakeDownloads()
		} else {
			m.queueChanged()
		}
	}
	return n, selected, err
}
