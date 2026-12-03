// Package images caches fetched images on disk.
//
// The cache lives only in files: each entry is one file named by the hash
// of its key, starting with a one-line header (content type, ETag, length)
// before the image bytes. Recency is the file's modification time, touched
// on use, and the oldest files go first when the cache outgrows its cap. No
// database is involved, so a hit writes nothing shared and deleting the
// directory is always safe.
package images

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// ErrMiss reports a key the cache does not hold.
var ErrMiss = errors.New("not cached")

const (
	magic          = "shiki-image-1"
	maxContentType = 4 << 10
	// Leave room for the magic, ETag, length, and delimiters.
	maxEntryHeader = maxContentType + 128
	// touchAfter limits how often a hit rewrites the file's mtime.
	touchAfter = 10 * time.Minute
)

// Image is an image ready to serve. Close it when done.
type Image struct {
	ContentType string
	ETag        string // strong, quoted
	ModTime     time.Time
	Size        int64
	Body        io.ReadSeeker
	closer      io.Closer
}

func (im *Image) Close() error {
	if im.closer == nil {
		return nil
	}
	return im.closer.Close()
}

// FromBytes wraps image bytes that are already in memory.
func FromBytes(contentType string, data []byte, at time.Time) *Image {
	return &Image{ContentType: boundedContentType(contentType), ETag: ETag(data), ModTime: at, Size: int64(len(data)), Body: bytes.NewReader(data)}
}

func boundedContentType(contentType string) string {
	if len(contentType) > maxContentType {
		return "application/octet-stream"
	}
	return contentType
}

// ETag is the strong entity tag of image bytes.
func ETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// Cache is a size-capped image cache in one directory.
type Cache struct {
	dir string
	max int64

	mu       sync.Mutex
	size     int64
	evicting bool
	// lowered says the cap dropped during an eviction, which may have
	// aimed at the old one, so another pass is due.
	lowered bool
}

// Open opens or creates the cache in dir, holding at most max bytes.
// Leftover temporary files from an interrupted write are removed.
func Open(dir string, max int64) (*Cache, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	c := &Cache{dir: dir, max: max}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasPrefix(d.Name(), ".tmp-") {
			os.Remove(path)
			return nil
		}
		if info, err := d.Info(); err == nil {
			c.size += info.Size()
		}
		return nil
	})
	return c, err
}

func (c *Cache) path(key string) string {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return filepath.Join(c.dir, h[:2], h)
}

// Get opens the cached image of key, or returns ErrMiss.
func (c *Cache) Get(key string) (*Image, error) {
	p := c.path(key)
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrMiss
	}
	if err != nil {
		return nil, err
	}
	im, err := readEntry(f)
	if err != nil {
		f.Close()
		// A torn or foreign file is worth nothing; drop it so the next
		// fetch can replace it.
		c.remove(p)
		return nil, ErrMiss
	}
	if now := time.Now(); now.Sub(im.ModTime) > touchAfter {
		_ = os.Chtimes(p, now, now)
	}
	return im, nil
}

func readEntry(f *os.File) (*Image, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	line, err := bufio.NewReaderSize(io.LimitReader(f, maxEntryHeader), 512).ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("bad header: %w", err)
	}
	fields := strings.Fields(line)
	if len(fields) != 4 || fields[0] != magic {
		return nil, errors.New("bad header")
	}
	n, err := strconv.ParseInt(fields[3], 10, 64)
	head := int64(len(line))
	if err != nil || head+n != info.Size() {
		return nil, errors.New("truncated entry")
	}
	return &Image{ContentType: boundedContentType(fields[1]), ETag: fields[2], ModTime: info.ModTime(), Size: n,
		Body: io.NewSectionReader(f, head, n), closer: f}, nil
}

// Put stores data under key. On Windows a file being served cannot be
// replaced; Put then fails and the old entry stays.
func (c *Cache) Put(key, contentType string, data []byte) error {
	if contentType == "" || strings.ContainsFunc(contentType, unicode.IsSpace) {
		return fmt.Errorf("invalid content type %q", contentType)
	}
	p := c.path(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	header := fmt.Sprintf("%s %s %s %d\n", magic, boundedContentType(contentType), ETag(data), len(data))
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(header)
	if err == nil {
		_, err = tmp.Write(data)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	// Eviction orders entries by mtime, and Get stamps hits with time.Now.
	// The filesystem's own write stamp can lag that clock by a tick, which
	// would let a fresh entry sort before an older hit; stamp it the same way.
	if err == nil {
		now := time.Now()
		err = os.Chtimes(tmp.Name(), now, now)
	}
	var old int64
	if info, serr := os.Stat(p); serr == nil {
		old = info.Size()
	}
	if err == nil {
		err = os.Rename(tmp.Name(), p)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	c.mu.Lock()
	c.size += int64(len(header)+len(data)) - old
	over := c.size > c.max && !c.evicting
	if over {
		c.evicting = true
	}
	c.mu.Unlock()
	if over {
		c.evict()
	}
	return nil
}

// Has reports whether key has an entry, without opening it.
func (c *Cache) Has(key string) bool {
	_, err := os.Stat(c.path(key))
	return err == nil
}

// Delete drops key's entry if it can.
func (c *Cache) Delete(key string) { c.remove(c.path(key)) }

func (c *Cache) remove(p string) {
	info, err := os.Stat(p)
	if err != nil {
		return
	}
	if os.Remove(p) == nil {
		c.mu.Lock()
		c.size -= info.Size()
		c.mu.Unlock()
	}
}

// SetMax changes the cap, evicting before it returns if the cache is over
// it.
func (c *Cache) SetMax(max int64) {
	c.mu.Lock()
	c.max = max
	if c.evicting {
		c.lowered = true
		c.mu.Unlock()
		return
	}
	over := c.size > c.max
	c.evicting = over
	c.mu.Unlock()
	if over {
		c.evict()
	}
}

// Size is the bytes the cache currently holds.
func (c *Cache) Size() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.size
}

// evict removes the least recently used files until the cache is at 90%
// of its cap, again if the cap was lowered meanwhile. Files that cannot be
// removed, such as ones being served on Windows, are skipped.
func (c *Cache) evict() {
	for {
		c.evictOnce()
		c.mu.Lock()
		again := c.lowered
		c.lowered = false
		c.evicting = again
		c.mu.Unlock()
		if !again {
			return
		}
	}
}

func (c *Cache) evictOnce() {
	type entry struct {
		path string
		at   time.Time
		size int64
	}
	var all []entry
	var total int64
	filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".tmp-") {
			return nil
		}
		if info, err := d.Info(); err == nil {
			all = append(all, entry{path, info.ModTime(), info.Size()})
			total += info.Size()
		}
		return nil
	})
	slices.SortFunc(all, func(a, b entry) int { return a.at.Compare(b.at) })
	c.mu.Lock()
	target := c.max / 10 * 9
	c.mu.Unlock()
	for _, e := range all {
		if total <= target {
			break
		}
		if os.Remove(e.path) == nil {
			total -= e.size
		}
	}
	c.mu.Lock()
	c.size = total
	c.mu.Unlock()
}
