package sources

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// SetAfterCacheMiss sets a function that runs between a reader's page
// cache lookup and its fetch. Set it before the manager reads pages.
func SetAfterCacheMiss(m *Manager, f func()) { m.afterCacheMiss = f }

// SetDownloadDirSync replaces the sync of the downloads directory that
// makes a finished chapter's file durable. Set it before queueing.
func SetDownloadDirSync(m *Manager, f func(string) error) { m.dl.syncDir = f }

// SetDownloadCreate replaces the creation of the file a chapter is written
// to. Set it before queueing.
func SetDownloadCreate(m *Manager, f func(dir, pattern string) (*os.File, error)) {
	m.dl.createTemp = f
}

// SetDownloadStat replaces os.Stat when checking whether downloaded or orphan
// files exist on disk.
func SetDownloadStat(m *Manager, f func(string) (fs.FileInfo, error)) {
	m.dl.claim.Lock()
	m.dl.statFile = f
	m.dl.claim.Unlock()
}

// SetDownloadSettleRetry changes the wait between tries to store how a
// download ended. Set it before queueing.
func SetDownloadSettleRetry(m *Manager, d time.Duration) { m.dl.settleRetry = d }

// SetBeforeDownloadStart sets a function that runs in dispatch immediately
// before StartDownload (after cancel handle pre-registration).
func SetBeforeDownloadStart(m *Manager, f func(model.ChapterID)) {
	m.dl.mu.Lock()
	m.dl.beforeStart = f
	m.dl.mu.Unlock()
}

// SetAfterDownloadStart sets a function that runs in dispatch right after
// StartDownload succeeds and before dispatch checks whether ctx was cancelled.
func SetAfterDownloadStart(m *Manager, f func(model.ChapterID)) {
	m.dl.mu.Lock()
	m.dl.afterStart = f
	m.dl.mu.Unlock()
}

// SetBeforeDownloadReport sets a function that runs before a worker delivers a
// per-chapter DownloadProgress event.
func SetBeforeDownloadReport(m *Manager, f func(DownloadProgress)) {
	m.dl.mu.Lock()
	m.dl.beforeReport = f
	m.dl.mu.Unlock()
}

// SetBeforeDownloadInvalidate sets a function that runs after a download
// mutation invalidates active generations and immediately before it broadcasts
// a queue reload.
func SetBeforeDownloadInvalidate(m *Manager, f func([]model.ChapterID)) {
	m.dl.mu.Lock()
	m.dl.beforeInvalidate = f
	m.dl.mu.Unlock()
}

// IsRunningDownload reports whether id currently has an active cancel handle
// registered in the download manager.
func IsRunningDownload(m *Manager, id model.ChapterID) bool {
	m.dl.mu.Lock()
	defer m.dl.mu.Unlock()
	_, ok := m.dl.running[id]
	return ok
}

// UnremovedDownloads returns a snapshot of files awaiting deferred removal.
func UnremovedDownloads(m *Manager) map[string]int64 {
	m.dl.mu.Lock()
	defer m.dl.mu.Unlock()
	return maps.Clone(m.dl.unremoved)
}

// RemoveUnremovedForTest runs one deferred-removal sweep and returns the
// remaining unremoved byte count.
func RemoveUnremovedForTest(m *Manager) int64 {
	m.dl.measure.Lock()
	defer m.dl.measure.Unlock()
	return m.removeUnremoved()
}

// OverCapForTest reports whether finished plus unremoved bytes reach maxBytes.
func OverCapForTest(m *Manager, unremoved int64) (bool, error) {
	m.dl.measure.Lock()
	defer m.dl.measure.Unlock()
	return m.overCap(unremoved)
}

// HoldCachedSentinelFlight starts a shared fetch flight for the given chapter
// page that blocks until release is closed and then returns the cache-hit
// sentinel (fetched{cached: true}), mirroring sourcePage and prefetch.
func HoldCachedSentinelFlight(ctx context.Context, m *Manager, id model.ChapterID, index int, release <-chan struct{}) (key string, started <-chan struct{}, done <-chan error, err error) {
	c, err := m.cfg.DB.Chapter(ctx, id)
	if err != nil {
		return "", nil, nil, err
	}
	_, key = m.chapterPageKey(ctx, c, index)
	startedCh := make(chan struct{})
	doneCh := make(chan error, 1)
	go func() {
		_, ferr := m.fetches.Do(ctx, key, true, func(callCtx context.Context) (fetched, error) {
			close(startedCh)
			select {
			case <-release:
				return fetched{cached: true}, nil
			case <-callCtx.Done():
				return fetched{}, callCtx.Err()
			}
		})
		doneCh <- ferr
	}()
	return key, startedCh, doneCh, nil
}

// DownloadPageForTest invokes Manager.downloadPage directly and returns its
// payload, content type, cached sentinel flag, and error.
func DownloadPageForTest(ctx context.Context, m *Manager, id model.ChapterID, index int) (data []byte, contentType string, cached bool, err error) {
	c, err := m.cfg.DB.Chapter(ctx, id)
	if err != nil {
		return nil, "", false, err
	}
	f, err := m.downloadPage(ctx, c, index)
	return f.data, f.contentType, f.cached, err
}

// FetchWaiting reports how many callers wait for the shared fetch of key.
func FetchWaiting(m *Manager, key string) int { return m.fetches.Waiting(key) }

// DetachedTimeouts returns the DetachedTimeout configured on the manager's
// image fetch and page-list flights.
func DetachedTimeouts(m *Manager) (fetches, lists time.Duration) {
	return m.fetches.DetachedTimeout, m.listFlight.DetachedTimeout
}

// CapDetachedTimeouts shortens positive DetachedTimeout values on the manager's
// flights for fast tests while leaving zero (unconfigured) timeouts unchanged.
// Call it before the first fetch or page-list request.
func CapDetachedTimeouts(m *Manager, fetches, lists time.Duration) {
	if m.fetches.DetachedTimeout > 0 && (fetches < m.fetches.DetachedTimeout) {
		m.fetches.DetachedTimeout = fetches
	}
	if m.listFlight.DetachedTimeout > 0 && (lists < m.listFlight.DetachedTimeout) {
		m.listFlight.DetachedTimeout = lists
	}
}

// DownloadWakePending reports whether a wake signal is currently queued for the
// download dispatcher.
func DownloadWakePending(m *Manager) bool { return len(m.dl.wake) > 0 }

// ErrDiskFull is the error the system reports for a full disk.
var ErrDiskFull = errDiskFull

// NoSpace reports whether a download that failed with err waits for space.
var NoSpace = noSpace

// WrapPluginLoader wraps the on-demand bytecode loader of the currently loaded
// plugin id so tests can synchronize around module reloads.
func WrapPluginLoader(ctx context.Context, m *Manager, id string, before func()) error {
	rec, err := m.cfg.DB.Plugin(ctx, id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	p := m.loaded[id]
	m.mu.Unlock()
	if p == nil {
		return fmt.Errorf("plugin %s not loaded", id)
	}
	orig := m.moduleLoader(rec.ID, rec.SHA256)
	p.SetLoader(func() ([]byte, error) {
		if before != nil {
			before()
		}
		return orig()
	})
	return nil
}
