package sources

import (
	"context"
	"os"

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

// SetAfterDownloadStart sets a function that runs in dispatch right after
// StartDownload succeeds and before dispatch checks whether downloads are paused.
func SetAfterDownloadStart(m *Manager, f func(model.ChapterID)) {
	m.dl.mu.Lock()
	m.dl.afterStart = f
	m.dl.mu.Unlock()
}

// HoldCachedSentinelFlight starts a shared fetch flight for the given chapter
// page that blocks until release is closed and then returns the cache-hit
// sentinel (fetched{cached: true}), mirroring sourcePage and prefetch.
func HoldCachedSentinelFlight(ctx context.Context, m *Manager, id model.ChapterID, index int, release <-chan struct{}) (key string, started <-chan struct{}, done <-chan error, err error) {
	c, err := m.cfg.DB.Chapter(ctx, id)
	if err != nil {
		return "", nil, nil, err
	}
	key = m.chapterPageKey(ctx, c, index)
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

// ErrDiskFull is the error the system reports for a full disk.
var ErrDiskFull = errDiskFull
