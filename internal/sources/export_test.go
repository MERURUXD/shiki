package sources

import "os"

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

// ErrDiskFull is the error the system reports for a full disk.
var ErrDiskFull = errDiskFull
