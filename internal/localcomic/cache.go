package localcomic

import (
	"container/list"
	"context"
	"os"
	"sync"
	"sync/atomic"
)

const (
	archiveCacheLimit = 32
	verifiedPageLimit = 4096
)

type archiveCacheKey struct {
	rootID  string
	path    string
	size    int64
	modTime int64
}

type cachedArchive struct {
	key     archiveCacheKey
	archive *archive
	info    os.FileInfo
	refs    int
	elem    *list.Element
	epoch   uint64
}

type verifiedPageKey struct {
	rootID  string
	path    string
	entry   string
	size    int64
	modTime int64
}

type verifiedPageEntry struct {
	key  verifiedPageKey
	info os.FileInfo
	elem *list.Element
}

type readCache struct {
	mu           sync.Mutex
	closed       bool
	epoch        uint64
	archives     map[archiveCacheKey]*cachedArchive
	archiveLRU   list.List
	verified     map[verifiedPageKey]*verifiedPageEntry
	verifiedLRU  list.List
	archiveOpens atomic.Int64
	fullDecodes  atomic.Int64
}

func (c *readCache) acquireArchive(ctx context.Context, rootID string, r *os.Root, relPath string, info os.FileInfo) (*cachedArchive, error) {
	key := archiveCacheKey{
		rootID:  rootID,
		path:    relPath,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
	}

	var toClose []*os.File
	c.mu.Lock()
	epoch := c.epoch
	if existing := c.archives[key]; existing != nil {
		if os.SameFile(existing.info, info) {
			c.archiveLRU.MoveToFront(existing.elem)
			existing.refs++
			c.mu.Unlock()
			return existing, nil
		}
		if f := c.removeArchiveLocked(existing); f != nil {
			toClose = append(toClose, f)
		}
		c.invalidatePathVerifiedLocked(rootID, relPath)
	}
	c.mu.Unlock()
	for _, f := range toClose {
		f.Close()
	}

	c.archiveOpens.Add(1)
	a, err := openArchive(ctx, r, relPath)
	if err != nil {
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
		epoch:   epoch,
	}

	var closeFiles []*os.File
	c.mu.Lock()
	if c.closed || c.epoch != epoch {
		c.mu.Unlock()
		return entry, nil
	}
	if c.archives == nil {
		c.archives = make(map[archiveCacheKey]*cachedArchive)
	}
	if existing := c.archives[actualKey]; existing != nil {
		if os.SameFile(existing.info, a.info) {
			c.archiveLRU.MoveToFront(existing.elem)
			existing.refs++
			c.mu.Unlock()
			a.file.Close()
			return existing, nil
		}
		if f := c.removeArchiveLocked(existing); f != nil {
			closeFiles = append(closeFiles, f)
		}
		c.invalidatePathVerifiedLocked(rootID, relPath)
	}
	entry.refs = 2 // 1 for cache + 1 for caller
	entry.elem = c.archiveLRU.PushFront(entry)
	c.archives[actualKey] = entry
	for len(c.archives) > archiveCacheLimit {
		back := c.archiveLRU.Back()
		if back == nil {
			break
		}
		if f := c.removeArchiveLocked(back.Value.(*cachedArchive)); f != nil {
			closeFiles = append(closeFiles, f)
		}
	}
	c.mu.Unlock()
	for _, f := range closeFiles {
		f.Close()
	}
	return entry, nil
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
	}
	c.mu.Unlock()
	if f != nil {
		f.Close()
	}
}

func (c *readCache) removeArchiveLocked(entry *cachedArchive) *os.File {
	delete(c.archives, entry.key)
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

func (c *readCache) isPageVerified(key verifiedPageKey, info os.FileInfo) (bool, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	epoch := c.epoch
	entry := c.verified[key]
	if entry == nil {
		return false, epoch
	}
	if !os.SameFile(entry.info, info) {
		c.removeVerifiedLocked(entry)
		return false, epoch
	}
	c.verifiedLRU.MoveToFront(entry.elem)
	return true, epoch
}

func (c *readCache) markPageVerified(key verifiedPageKey, info os.FileInfo, epoch uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.epoch != epoch {
		return
	}
	if c.verified == nil {
		c.verified = make(map[verifiedPageKey]*verifiedPageEntry)
	}
	if existing := c.verified[key]; existing != nil {
		existing.info = info
		c.verifiedLRU.MoveToFront(existing.elem)
		return
	}
	entry := &verifiedPageEntry{key: key, info: info}
	entry.elem = c.verifiedLRU.PushFront(entry)
	c.verified[key] = entry
	for len(c.verified) > verifiedPageLimit {
		back := c.verifiedLRU.Back()
		if back == nil {
			break
		}
		c.removeVerifiedLocked(back.Value.(*verifiedPageEntry))
	}
}

func (c *readCache) removeVerifiedLocked(entry *verifiedPageEntry) {
	delete(c.verified, entry.key)
	if entry.elem != nil {
		c.verifiedLRU.Remove(entry.elem)
		entry.elem = nil
	}
}

func (c *readCache) invalidatePathVerifiedLocked(rootID, relPath string) {
	for k, entry := range c.verified {
		if k.rootID == rootID && k.path == relPath {
			c.removeVerifiedLocked(entry)
		}
	}
}

func (c *readCache) invalidateRoot(rootID string) {
	var closeFiles []*os.File
	c.mu.Lock()
	c.epoch++
	for k, entry := range c.archives {
		if k.rootID == rootID {
			if f := c.removeArchiveLocked(entry); f != nil {
				closeFiles = append(closeFiles, f)
			}
		}
	}
	for k, entry := range c.verified {
		if k.rootID == rootID {
			c.removeVerifiedLocked(entry)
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
	c.epoch++
	for _, entry := range c.archives {
		if f := c.removeArchiveLocked(entry); f != nil {
			closeFiles = append(closeFiles, f)
		}
	}
	c.archives = nil
	c.archiveLRU.Init()
	c.verified = nil
	c.verifiedLRU.Init()
	c.mu.Unlock()
	for _, f := range closeFiles {
		f.Close()
	}
}
