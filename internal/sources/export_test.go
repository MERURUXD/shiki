package sources

import (
	"context"
	"maps"
	"os"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// SetAfterCacheMiss sets a function that runs between a reader's page
// cache lookup and its fetch. Set it before the manager reads pages.
func SetAfterCacheMiss(m *Manager, f func()) { m.afterCacheMiss = f }

// SetBeforeCoverStore sets a function that runs after a cover fetch passes
// settingsCurrent and before it writes to the disk cache.
func SetBeforeCoverStore(m *Manager, f func()) {
	if f == nil {
		m.beforeCoverStore.Store(nil)
		return
	}
	m.beforeCoverStore.Store(&f)
}

// SetCoverSourcePlugin sets a function that overrides DB.SourcePlugin during
// cover identity resolution.
func SetCoverSourcePlugin(m *Manager, f func(context.Context, model.SourceID) (model.Source, store.PluginRecord, error)) {
	if f == nil {
		m.sourcePlugin.Store(nil)
		return
	}
	m.sourcePlugin.Store(&f)
}

// SetCoverSourceSettings sets a function that overrides DB.SourceSettings
// during cover identity resolution.
func SetCoverSourceSettings(m *Manager, f func(context.Context, model.SourceID) (map[string]string, error)) {
	if f == nil {
		m.sourceSettings.Store(nil)
		return
	}
	m.sourceSettings.Store(&f)
}

// HasCoverHash reports whether coverHash currently caches an identity for id.
func HasCoverHash(m *Manager, id model.SourceID) bool {
	m.listMu.Lock()
	defer m.listMu.Unlock()
	_, ok := m.coverHash[id]
	return ok
}

// SetDownloadDirSync replaces the sync of the downloads directory that
// makes a finished chapter's file durable. Set it before queueing.
func SetDownloadDirSync(m *Manager, f func(string) error) { m.dl.syncDir = f }

// SetDownloadCreate replaces the creation of the file a chapter is written
// to. Set it before queueing.
func SetDownloadCreate(m *Manager, f func(dir, pattern string) (*os.File, error)) {
	m.dl.createTemp = f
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

// DownloadWakePending reports whether a wake signal is currently queued for the
// download dispatcher.
func DownloadWakePending(m *Manager) bool { return len(m.dl.wake) > 0 }

// ErrDiskFull is the error the system reports for a full disk.
var ErrDiskFull = errDiskFull

// NoSpace reports whether a download that failed with err waits for space.
var NoSpace = noSpace
