package localcomic

import (
	"container/list"
	"context"
	"crypto/sha256"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	archiveCacheLimit     = 32
	verifiedPageLimit     = 4096
	defaultArchiveIdleTTL = 30 * time.Second
)

type archivePathKey struct {
	rootID string
	path   string
}

type archiveCacheKey struct {
	rootID  string
	path    string
	size    int64
	modTime int64
}

type cachedArchive struct {
	key       archiveCacheKey
	archive   *archive
	info      os.FileInfo
	refs      int
	elem      *list.Element
	idleTimer *time.Timer
	idleGen   uint64
}

type archiveFlight struct {
	done     chan struct{}
	err      error
	ctxErr   error
	uncached bool
}

type verifiedPageEntry struct {
	sum  [sha256.Size]byte
	elem *list.Element
}

type readCache struct {
	mu           sync.Mutex
	closed       bool
	idleTTL      time.Duration // <= 0 uses defaultArchiveIdleTTL
	archives     map[archiveCacheKey]*cachedArchive
	byPath       map[archivePathKey]*cachedArchive
	archiveLRU   list.List
	inflight     map[archiveCacheKey]*archiveFlight
	verified     map[[sha256.Size]byte]*verifiedPageEntry
	verifiedLRU  list.List
	archiveOpens atomic.Int64
	fullDecodes  atomic.Int64
}

func (c *readCache) archiveIdleTTL() time.Duration {
	if c.idleTTL > 0 {
		return c.idleTTL
	}
	return defaultArchiveIdleTTL
}

func (c *readCache) acquireArchive(
	ctx context.Context,
	rootID string,
	r *os.Root,
	relPath string,
	info os.FileInfo,
	withRootLock func(rootID string, fn func(exists bool)),
) (*cachedArchive, error) {
	key := archiveCacheKey{
		rootID:  rootID,
		path:    relPath,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
	}
	pk := archivePathKey{rootID: rootID, path: relPath}

	for {
		var toClose []*os.File
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return c.openUncached(ctx, key, r, relPath)
		}
		if existing := c.archives[key]; existing != nil {
			if os.SameFile(existing.info, info) {
				c.stopIdleTimerLocked(existing)
				c.archiveLRU.MoveToFront(existing.elem)
				existing.refs++
				c.mu.Unlock()
				return existing, nil
			}
			if f := c.removeArchiveLocked(existing); f != nil {
				toClose = append(toClose, f)
			}
		}
		if flight := c.inflight[key]; flight != nil {
			c.mu.Unlock()
			for _, f := range toClose {
				f.Close()
			}
			select {
			case <-flight.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if flight.err != nil {
				if flight.ctxErr != nil && ctx.Err() == nil {
					continue
				}
				return nil, flight.err
			}
			if flight.uncached {
				return c.openUncached(ctx, key, r, relPath)
			}
			continue
		}
		if c.inflight == nil {
			c.inflight = make(map[archiveCacheKey]*archiveFlight)
		}
		flight := &archiveFlight{done: make(chan struct{})}
		c.inflight[key] = flight
		c.mu.Unlock()
		for _, f := range toClose {
			f.Close()
		}

		c.archiveOpens.Add(1)
		a, err := openArchive(ctx, r, relPath)
		if err != nil {
			c.mu.Lock()
			flight.err = err
			flight.ctxErr = ctx.Err()
			if c.inflight[key] == flight {
				delete(c.inflight, key)
			}
			close(flight.done)
			c.mu.Unlock()
			return nil, err
		}

		actualKey := archiveCacheKey{
			rootID:  rootID,
			path:    relPath,
			size:    a.info.Size(),
			modTime: a.info.ModTime().UnixNano(),
		}
		entry := &cachedArchive{
			key:     actualKey,
			archive: a,
			info:    a.info,
			refs:    1,
		}

		var (
			result     = entry
			closeFiles []*os.File
		)
		insert := func(rootExists bool) {
			c.mu.Lock()
			defer func() {
				if c.inflight[key] == flight {
					delete(c.inflight, key)
				}
				close(flight.done)
				c.mu.Unlock()
			}()
			if c.closed || !rootExists {
				flight.uncached = true
				return
			}
			if c.archives == nil {
				c.archives = make(map[archiveCacheKey]*cachedArchive)
			}
			if c.byPath == nil {
				c.byPath = make(map[archivePathKey]*cachedArchive)
			}
			if existing := c.archives[actualKey]; existing != nil {
				if os.SameFile(existing.info, a.info) {
					c.stopIdleTimerLocked(existing)
					c.archiveLRU.MoveToFront(existing.elem)
					existing.refs++
					closeFiles = append(closeFiles, a.file)
					result = existing
					return
				}
				if f := c.removeArchiveLocked(existing); f != nil {
					closeFiles = append(closeFiles, f)
				}
			}
			if oldPath := c.byPath[pk]; oldPath != nil {
				if f := c.removeArchiveLocked(oldPath); f != nil {
					closeFiles = append(closeFiles, f)
				}
			}
			entry.refs = 2 // 1 for cache + 1 for caller
			entry.elem = c.archiveLRU.PushFront(entry)
			c.archives[actualKey] = entry
			c.byPath[pk] = entry
			for len(c.archives) > archiveCacheLimit {
				back := c.archiveLRU.Back()
				if back == nil {
					break
				}
				if f := c.removeArchiveLocked(back.Value.(*cachedArchive)); f != nil {
					closeFiles = append(closeFiles, f)
				}
			}
		}
		if withRootLock != nil {
			withRootLock(rootID, insert)
		} else {
			insert(true)
		}
		for _, f := range closeFiles {
			f.Close()
		}
		return result, nil
	}
}

func (c *readCache) openUncached(ctx context.Context, key archiveCacheKey, r *os.Root, relPath string) (*cachedArchive, error) {
	c.archiveOpens.Add(1)
	a, err := openArchive(ctx, r, relPath)
	if err != nil {
		return nil, err
	}
	return &cachedArchive{
		key:     key,
		archive: a,
		info:    a.info,
		refs:    1,
	}, nil
}

func (c *readCache) releaseArchive(entry *cachedArchive) {
	if entry == nil {
		return
	}
	var f *os.File
	c.mu.Lock()
	entry.refs--
	if entry.refs == 0 {
		f = entry.archive.file
	} else if entry.refs == 1 && entry.elem != nil && !c.closed {
		c.scheduleIdleEvictLocked(entry)
	}
	c.mu.Unlock()
	if f != nil {
		f.Close()
	}
}

func (c *readCache) stopIdleTimerLocked(entry *cachedArchive) {
	entry.idleGen++
	if entry.idleTimer != nil {
		entry.idleTimer.Stop()
		entry.idleTimer = nil
	}
}

func (c *readCache) scheduleIdleEvictLocked(entry *cachedArchive) {
	entry.idleGen++
	gen := entry.idleGen
	if entry.idleTimer != nil {
		entry.idleTimer.Stop()
	}
	entry.idleTimer = time.AfterFunc(c.archiveIdleTTL(), func() {
		c.evictIfIdle(entry, gen)
	})
}

func (c *readCache) evictIfIdle(entry *cachedArchive, gen uint64) {
	var f *os.File
	c.mu.Lock()
	if entry.elem != nil && entry.refs == 1 && entry.idleGen == gen {
		f = c.removeArchiveLocked(entry)
	}
	c.mu.Unlock()
	if f != nil {
		f.Close()
	}
}

func (c *readCache) removeArchiveLocked(entry *cachedArchive) *os.File {
	c.stopIdleTimerLocked(entry)
	if cur := c.archives[entry.key]; cur == entry {
		delete(c.archives, entry.key)
	}
	pk := archivePathKey{rootID: entry.key.rootID, path: entry.key.path}
	if cur := c.byPath[pk]; cur == entry {
		delete(c.byPath, pk)
	}
	if entry.elem != nil {
		c.archiveLRU.Remove(entry.elem)
		entry.elem = nil
	}
	entry.refs--
	if entry.refs == 0 {
		return entry.archive.file
	}
	return nil
}

func (c *readCache) isPageVerified(sum [sha256.Size]byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.verified[sum]
	if entry == nil {
		return false
	}
	c.verifiedLRU.MoveToFront(entry.elem)
	return true
}

func (c *readCache) markPageVerified(sum [sha256.Size]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if c.verified == nil {
		c.verified = make(map[[sha256.Size]byte]*verifiedPageEntry)
	}
	if existing := c.verified[sum]; existing != nil {
		c.verifiedLRU.MoveToFront(existing.elem)
		return
	}
	entry := &verifiedPageEntry{sum: sum}
	entry.elem = c.verifiedLRU.PushFront(entry)
	c.verified[sum] = entry
	for len(c.verified) > verifiedPageLimit {
		back := c.verifiedLRU.Back()
		if back == nil {
			break
		}
		c.removeVerifiedLocked(back.Value.(*verifiedPageEntry))
	}
}

func (c *readCache) removeVerifiedLocked(entry *verifiedPageEntry) {
	delete(c.verified, entry.sum)
	if entry.elem != nil {
		c.verifiedLRU.Remove(entry.elem)
		entry.elem = nil
	}
}

func (c *readCache) invalidateRoot(rootID string) {
	var closeFiles []*os.File
	c.mu.Lock()
	for k, entry := range c.archives {
		if k.rootID == rootID {
			if f := c.removeArchiveLocked(entry); f != nil {
				closeFiles = append(closeFiles, f)
			}
		}
	}
	c.mu.Unlock()
	for _, f := range closeFiles {
		f.Close()
	}
}

func (c *readCache) close() {
	var closeFiles []*os.File
	c.mu.Lock()
	c.closed = true
	for _, entry := range c.archives {
		if f := c.removeArchiveLocked(entry); f != nil {
			closeFiles = append(closeFiles, f)
		}
	}
	c.archives = nil
	c.byPath = nil
	c.archiveLRU.Init()
	c.verified = nil
	c.verifiedLRU.Init()
	c.mu.Unlock()
	for _, f := range closeFiles {
		f.Close()
	}
}
