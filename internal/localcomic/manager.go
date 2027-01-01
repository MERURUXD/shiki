package localcomic

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/MERURUXD/shiki/internal/fsutil"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

const SourceKey = model.LocalSourceKey

type Root struct {
	ID            string `json:"id"`
	Path          string `json:"path"`
	Offline       bool   `json:"offline"`
	Books         int    `json:"books"`
	SourceCreated bool   `json:"-"`
}

// ScanResult reports the outcome of a Rescan, including whether any database
// or local index mutation was persisted.
type ScanResult struct {
	Books   int
	Failed  int
	Changed bool
}

type grant struct {
	Path, Identity string
	Books          map[string]indexedBook
}

type indexedBook struct {
	ID           model.MangaID
	Title, Stamp string
	Cover        Page
	Chapters     map[string][]Page
}

type localStore interface {
	Source(ctx context.Context, id model.SourceID) (model.Source, error)
	UpsertSource(ctx context.Context, s model.Source) (model.SourceID, error)
	ActiveLocalBooks(ctx context.Context) (map[string]model.MangaID, error)
	MarkLocalBooksMissing(ctx context.Context, books map[string]model.MangaID) error
	Manga(ctx context.Context, id model.MangaID) (model.Manga, error)
	MangaByIDs(ctx context.Context, ids []model.MangaID) (map[model.MangaID]model.Manga, error)
	SourceActiveCatalog(ctx context.Context, source model.SourceID) (store.LocalCatalogSnapshot, error)
	Chapter(ctx context.Context, id model.ChapterID) (model.Chapter, error)
	Chapters(ctx context.Context, manga model.MangaID) ([]model.Chapter, error)
	AddBrowsedManga(ctx context.Context, src model.SourceID, list []model.MangaInfo) ([]model.Manga, error)
	UpdateMangaDetails(ctx context.Context, id model.MangaID, m model.MangaInfo) error
	SyncChaptersByURL(ctx context.Context, manga model.MangaID, list []model.ChapterInfo) (store.SyncResult, error)
	SetChapterPageCounts(ctx context.Context, counts map[model.ChapterID]int) error
}

type Manager struct {
	db        localStore
	dir, file string
	allowed   map[string]string // nil only for embedded mode
	scan      sync.Mutex
	mu        sync.RWMutex
	source    model.SourceID
	roots     map[string]*grant
	cache     readCache

	// lost is set while a damaged index is kept beside the current one.
	// Books in the database may then belong to a directory that has not been
	// added back, so being in no known directory does not make them missing.
	lost bool
	// unread is set when an index exists but could be neither read nor moved
	// aside. Nothing may replace it.
	unread  bool
	problem error
}

// Problem reports why the saved directories were not loaded, or nil. Local
// comics then start with none, and the rest of the server is unaffected.
func (m *Manager) Problem() error { return m.problem }

// Close releases all cached archive file handles.
func (m *Manager) Close() {
	m.cache.close()
}

func key(parent, name string) string {
	return fmt.Sprintf("local:%x", sha256.Sum256([]byte(parent+"\x00"+name)))
}

func Open(db *store.DB, dir string, embedded bool, allowed []string) (*Manager, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, errRoot
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, errRoot
	}
	m := &Manager{db: db, dir: dir, file: filepath.Join(dir, "localcomic.json"), roots: make(map[string]*grant)}
	if !embedded {
		m.allowed = make(map[string]string)
		for _, p := range allowed {
			m.allowed[p] = ""
			r, id, e := m.openRoot(p)
			if e == nil {
				r.Close()
				m.allowed[p] = id
			}
		}
	}
	sources, err := db.Sources(context.Background())
	if err != nil {
		return nil, err
	}
	for _, s := range sources {
		if s.Key == SourceKey {
			m.source = s.ID
		}
	}
	if err := m.load(); err != nil {
		return nil, err
	}
	return m, nil
}

const damagedSuffix = ".damaged"

// load reads the index of authorized directories. One it cannot use disables
// local comics rather than the server. No grant is taken from a damaged
// index, not even from the entries that still look valid.
func (m *Manager) load() error {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(m.file)+damagedSuffix) {
			m.lost = true
		}
	}
	data, err := os.ReadFile(m.file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		// The contents may be fine, so leave the file for the next start.
		m.unread = true
		m.problem = fmt.Errorf("local comic index cannot be read, fix access to it and restart: %w", err)
		return nil
	}
	roots, err := parseIndex(data)
	if err != nil {
		kept, e := m.setAside()
		if e != nil {
			m.unread = true
			m.problem = fmt.Errorf("local comic index is damaged and could not be moved aside: %w", errors.Join(err, e))
			return nil
		}
		m.lost = true
		m.problem = fmt.Errorf("local comic index is damaged and kept as %s; add the directories again, then that file can be deleted: %w", filepath.Base(kept), err)
		return nil
	}
	m.roots = roots
	for _, g := range roots {
		// A configured disk may be unmounted at startup. Only its previously
		// authorized directory may come back online without a fresh grant.
		if identity, listed := m.allowed[g.Path]; listed && identity == "" {
			m.allowed[g.Path] = g.Identity
		}
	}
	return nil
}

func parseIndex(data []byte) (map[string]*grant, error) {
	var roots map[string]*grant
	if err := json.Unmarshal(data, &roots); err != nil {
		return nil, err
	}
	if roots == nil {
		return nil, errInvalid
	}
	for id, g := range roots {
		if g == nil || g.Identity == "" || g.Books == nil || id != key(SourceKey, g.Path) {
			return nil, errInvalid
		}
	}
	return roots, nil
}

// setAside renames the damaged index without replacing an earlier one.
func (m *Manager) setAside() (string, error) {
	for n := 1; ; n++ {
		kept := m.file + damagedSuffix
		if n > 1 {
			kept = fmt.Sprintf("%s-%d", kept, n)
		}
		if _, err := os.Lstat(kept); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return kept, os.Rename(m.file, kept)
	}
}

func (m *Manager) SourceID() model.SourceID {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.source
}

func (m *Manager) checkSource(ctx context.Context) error {
	s, err := m.db.Source(ctx, m.source)
	if err != nil {
		return err
	}
	if s.Key != SourceKey || s.Kind != model.SourceForeign || s.PluginID != "" {
		return errInvalid
	}
	return nil
}

// Compare ancestors by file identity as case and mount aliases can differ.
func contains(dir os.FileInfo, p string) bool {
	for {
		st, err := os.Stat(p)
		if err != nil || os.SameFile(dir, st) {
			return true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// Keep the verified handle for the entire operation. Reopening by name after
// validation would let a replacement directory inherit the grant.
func (m *Manager) openRoot(p string) (*os.Root, string, error) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return nil, "", errRoot
	}
	if !directDirectory(p) {
		return nil, "", errRoot
	}
	info, err := os.Lstat(p)
	if err != nil || !info.IsDir() {
		return nil, "", errRoot
	}
	data, err := os.Stat(m.dir)
	if err != nil || contains(info, m.dir) || contains(data, p) {
		return nil, "", errRoot
	}
	r, err := os.OpenRoot(p)
	if err != nil {
		return nil, "", errRoot
	}
	f, err := r.Open(".")
	if err != nil {
		r.Close()
		return nil, "", errRoot
	}
	defer f.Close()
	st, err := f.Stat()
	id, e := directoryID(f)
	if err != nil || e != nil || !os.SameFile(st, info) {
		r.Close()
		return nil, "", errRoot
	}
	return r, id, nil
}

func (m *Manager) permitted(g *grant) bool {
	return m.allowed == nil || m.allowed[g.Path] == g.Identity
}

func (m *Manager) acquire(g *grant) (*os.Root, error) {
	if g == nil || !m.permitted(g) {
		return nil, errRoot
	}
	r, id, err := m.openRoot(g.Path)
	if err != nil {
		return nil, errRoot
	}
	if id != g.Identity {
		r.Close()
		return nil, errRoot
	}
	return r, nil
}

func (m *Manager) Roots() []Root {
	m.mu.RLock()
	defer m.mu.RUnlock()
	roots := []Root{}
	for id, g := range m.roots {
		if !m.permitted(g) {
			continue
		}
		r, err := m.acquire(g)
		if err == nil {
			r.Close()
		}
		roots = append(roots, Root{ID: id, Path: g.Path, Offline: err != nil, Books: len(g.Books)})
	}
	slices.SortFunc(roots, func(a, b Root) int { return natural(a.Path, b.Path) })
	return roots
}

// Publish immutable snapshots only after the replacement is durable.
func (m *Manager) replace(id string, g *grant) error {
	if m.unread {
		return errInvalid
	}
	next := maps.Clone(m.roots)
	if g == nil {
		delete(next, id)
	} else {
		next[id] = g
	}
	data, err := json.Marshal(next)
	if err != nil || fsutil.WriteFileAtomic(m.file, data, 0600) != nil {
		return errInvalid
	}
	m.roots = next
	if g == nil {
		m.cache.invalidateRoot(id)
	}
	return nil
}

func (m *Manager) withRootLock(rootID string, fn func(exists bool)) {
	m.mu.RLock()
	_, ok := m.roots[rootID]
	fn(ok)
	m.mu.RUnlock()
}

// Add authorizes path as a local comic root. Root.SourceCreated reports whether
// this call persisted the local source row for the first time, including when a
// subsequent index write fails, so callers can keep source-list events in sync
// with the database.
func (m *Manager) Add(path string) (Root, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.allowed != nil && m.allowed[path] == "" {
		return Root{}, errRoot
	}
	r, identity, err := m.openRoot(path)
	if err != nil {
		return Root{}, errRoot
	}
	r.Close()
	g := &grant{Path: path, Identity: identity, Books: map[string]indexedBook{}}
	if !m.permitted(g) {
		return Root{}, errRoot
	}
	id := key(SourceKey, path)
	old := m.roots[id]
	if old != nil && old.Identity != identity {
		return Root{}, errRoot
	}
	if old == nil && m.unread {
		return Root{}, errInvalid
	}
	ctx := context.Background()
	sourceCreated := false
	if m.source == 0 {
		src, e := m.db.UpsertSource(ctx, model.Source{Key: SourceKey, Kind: model.SourceForeign, Name: "Local", Lang: "all", ContentRating: model.RatingMixed})
		if e != nil {
			return Root{}, e
		}
		m.source = src
		sourceCreated = true
	}
	if err = m.checkSource(ctx); err != nil {
		return Root{SourceCreated: sourceCreated}, err
	}
	if old != nil {
		return Root{ID: id, Path: path, Offline: false, Books: len(old.Books), SourceCreated: sourceCreated}, nil
	}
	if err = m.replace(id, g); err != nil {
		return Root{SourceCreated: sourceCreated}, err
	}
	return Root{ID: id, Path: path, SourceCreated: sourceCreated}, nil
}

func (m *Manager) keepBooksLocked() map[string]model.MangaID {
	keep := make(map[string]model.MangaID)
	for _, g := range m.roots {
		for url, book := range g.Books {
			keep[url] = book.ID
		}
	}
	return keep
}

// markMissingExcept marks the active books that are not in keep. While the
// index is lost it goes no further than the books in known, which the caller
// has seen in a directory itself.
func (m *Manager) markMissingExcept(ctx context.Context, keep map[string]model.MangaID, known ...map[string]indexedBook) (bool, error) {
	active, err := m.db.ActiveLocalBooks(ctx)
	if err != nil {
		return false, err
	}
	missing := make(map[string]model.MangaID)
	for url, mid := range active {
		if m.lost && !slices.ContainsFunc(known, func(books map[string]indexedBook) bool { return books[url].ID == mid }) {
			continue
		}
		if keepID, ok := keep[url]; !ok || keepID != mid {
			missing[url] = mid
		}
	}
	if len(missing) == 0 {
		return false, nil
	}
	if err := m.db.MarkLocalBooksMissing(ctx, missing); err != nil {
		return false, err
	}
	return true, nil
}

func (m *Manager) Remove(id string) error {
	lockedScan := m.scan.TryLock()
	if lockedScan {
		defer m.scan.Unlock()
	}
	m.mu.Lock()
	old := m.roots[id]
	if old == nil {
		m.mu.Unlock()
		return model.ErrNotFound
	}
	removed := make(map[string]model.MangaID, len(old.Books))
	for url, book := range old.Books {
		removed[url] = book.ID
	}
	if m.lost {
		// Only the index still says whose books these are, so it lets go of
		// them last: a failure leaves the directory there to remove again.
		if err := m.db.MarkLocalBooksMissing(context.Background(), removed); err != nil {
			m.mu.Unlock()
			return err
		}
	}
	if err := m.replace(id, nil); err != nil {
		m.mu.Unlock()
		return err
	}
	keep := m.keepBooksLocked()
	m.mu.Unlock()
	if m.lost {
		return nil
	}
	if lockedScan {
		_, err := m.markMissingExcept(context.Background(), keep)
		return err
	}
	return m.db.MarkLocalBooksMissing(context.Background(), removed)
}
