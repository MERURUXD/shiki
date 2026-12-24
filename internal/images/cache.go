// Package images caches fetched images on disk.
//
// The cache lives only in files: each entry is one file named by the hash
// of its key, starting with a one-line header (content type, ETag, length, time)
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
	magic          = "shiki-image-2"
	legacyMagic    = "shiki-image-1"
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
	return FromSum(contentType, data, sha256.Sum256(data), at)
}

// FromSum is FromBytes for bytes whose SHA-256 sum is already known, so
// that serving them does not hash them again. sum must be that of data.
func FromSum(contentType string, data []byte, sum [sha256.Size]byte, at time.Time) *Image {
	return &Image{ContentType: boundedContentType(contentType), ETag: etagOf(sum), ModTime: at, Size: int64(len(data)), Body: bytes.NewReader(data)}
}

func boundedContentType(contentType string) string {
	if len(contentType) > maxContentType {
		return "application/octet-stream"
	}
	return contentType
}

// ETag is the strong entity tag of image bytes.
func ETag(data []byte) string {
	return etagOf(sha256.Sum256(data))
}

func etagOf(sum [sha256.Size]byte) string {
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// Cache is a size-capped image cache in one directory.
type Cache struct {
	dir string

	// Serialize changes to entry files with size updates and eviction scans.
	mu   sync.Mutex
	max  int64
	size int64
}

// Open opens or creates the cache in dir, holding at most max bytes.
// Leftover temporary files from an interrupted write are removed. Anything
// below dir that cannot be read, such as a lost+found or a damaged
// directory, is skipped as eviction does: images can be fetched again, so
// it must not keep the server from starting.
func Open(dir string, max int64) (*Cache, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if _, err := os.ReadDir(dir); err != nil {
		return nil, err
	}
	c := &Cache{dir: dir, max: max}
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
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
	return c, nil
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
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	im, err := readEntry(f, info)
	if err != nil {
		// A torn or foreign file is worth nothing; drop it so the next
		// fetch can replace it. A concurrent put may have already done so.
		c.remove(p, f)
		return nil, ErrMiss
	}
	if now := time.Now(); now.Sub(info.ModTime()) > touchAfter {
		c.mu.Lock()
		if current, err := os.Stat(p); err == nil && os.SameFile(current, info) {
			_ = os.Chtimes(p, now, now)
		}
		c.mu.Unlock()
	}
	return im, nil
}

func readEntry(f *os.File, info fs.FileInfo) (*Image, error) {
	line, err := bufio.NewReaderSize(io.LimitReader(f, maxEntryHeader), 512).ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("bad header: %w", err)
	}
	fields := strings.Fields(line)
	var modTime time.Time
	switch {
	case len(fields) == 4 && fields[0] == legacyMagic:
		// Legacy entries used mtime only for recency. Their ETag is stable.
	case len(fields) == 5 && fields[0] == magic:
		seconds, err := strconv.ParseInt(fields[4], 10, 64)
		if err != nil {
			return nil, errors.New("bad modification time")
		}
		modTime = time.Unix(seconds, 0)
	default:
		return nil, errors.New("bad header")
	}
	n, err := strconv.ParseInt(fields[3], 10, 64)
	head := int64(len(line))
	if err != nil || head+n != info.Size() {
		return nil, errors.New("truncated entry")
	}
	return &Image{ContentType: boundedContentType(fields[1]), ETag: fields[2], ModTime: modTime, Size: n,
		Body: io.NewSectionReader(f, head, n), closer: f}, nil
}

// Put stores data under key. On Windows a file being served cannot be
// replaced; Put then fails and the old entry stays.
func (c *Cache) Put(key, contentType string, data []byte) error {
	return c.PutAt(key, contentType, data, time.Now())
}

// PutAt stores a representation with the same timestamp used to serve its
// first response. File modification times independently track recency.
func (c *Cache) PutAt(key, contentType string, data []byte, at time.Time) error {
	if contentType == "" || strings.ContainsFunc(contentType, unicode.IsSpace) {
		return fmt.Errorf("invalid content type %q", contentType)
	}
	p := c.path(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	header := fmt.Sprintf("%s %s %s %d %d\n", magic, boundedContentType(contentType), ETag(data), len(data), at.Unix())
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
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var old int64
	if info, err := os.Stat(p); err == nil {
		old = info.Size()
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	c.size += int64(len(header)+len(data)) - old
	c.evictIfOverCap()
	return nil
}

// Has reports whether key has an entry, without opening it.
func (c *Cache) Has(key string) bool {
	_, err := os.Stat(c.path(key))
	return err == nil
}

// Delete drops key's entry if it can.
func (c *Cache) Delete(key string) { c.remove(c.path(key), nil) }

func (c *Cache) remove(p string, damaged *os.File) {
	c.mu.Lock()
	defer c.mu.Unlock()
	info, err := os.Stat(p)
	if damaged != nil {
		// Keep the identity pinned until the comparison, then close the
		// handle before removing the file so this also works on Windows.
		original, statErr := damaged.Stat()
		same := err == nil && statErr == nil && os.SameFile(original, info)
		damaged.Close()
		if !same {
			return
		}
	}
	if err == nil && os.Remove(p) == nil {
		c.size -= info.Size()
	}
}

// SetMax changes the cap, evicting before it returns if the cache is over
// it.
func (c *Cache) SetMax(max int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.max = max
	c.evictIfOverCap()
}

// Size is the bytes the cache currently holds.
func (c *Cache) Size() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.size
}

// evictIfOverCap removes the least recently used files down to 90% of
// the cap. It skips files that cannot be removed, such as ones being
// served on Windows. The caller must hold c.mu through the scan and removals.
func (c *Cache) evictIfOverCap() {
	if c.size <= c.max {
		return
	}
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
	target := c.max / 10 * 9
	for _, e := range all {
		if total <= target {
			break
		}
		if os.Remove(e.path) == nil {
			total -= e.size
		}
	}
	c.size = total
}
