package localcomic

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"path/filepath"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func booksEqual(a, b map[string]indexedBook) bool {
	return maps.EqualFunc(a, b, func(x, y indexedBook) bool { return x.ID == y.ID && x.Stamp == y.Stamp })
}

func fastPathReady(snap store.LocalCatalogSnapshot, url string, prior indexedBook) bool {
	gotURL, ok := snap.MangaURLs[prior.ID]
	if !ok || gotURL != url {
		return false
	}
	active := snap.ActiveChapters[prior.ID]
	if len(active) < len(prior.Chapters) {
		return false
	}
	for chURL := range prior.Chapters {
		if _, ok := active[chURL]; !ok {
			return false
		}
	}
	return true
}

// Fingerprint the same two directory levels the scanner consumes, without
// decoding unchanged images or opening archives. Keep a separate walk budget.
func fingerprint(s *scanner, book item) (string, bool) {
	h := sha256.New()
	before := s.failed
	var visit func(item, int) bool
	visit = func(entry item, depth int) bool {
		if s.ctx.Err() != nil {
			return false
		}
		info, err := s.root.Lstat(filepath.FromSlash(entry.name))
		if err != nil || info.IsDir() != entry.dir || (!entry.dir && !info.Mode().IsRegular()) {
			return false
		}
		fmt.Fprintf(h, "%q %d %d %d\n", entry.name, info.Mode(), info.Size(), info.ModTime().UnixNano())
		if entry.dir && depth < 2 {
			entries, ok := s.list(entry.name)
			if !ok {
				return false
			}
			for _, child := range entries {
				if !visit(child, depth+1) {
					return false
				}
			}
		}
		return true
	}
	if !visit(book, 0) || before != s.failed {
		return "", false
	}
	return fmt.Sprintf("%x", h.Sum(nil)), true
}

func (m *Manager) Rescan(ctx context.Context, id string, report func(done, failed int)) (ScanResult, error) {
	m.scan.Lock()
	defer m.scan.Unlock()
	m.mu.RLock()
	old := m.roots[id]
	sourceID := m.source
	m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return ScanResult{}, err
	}
	r, err := m.acquire(old)
	if err != nil {
		return ScanResult{}, err
	}
	defer r.Close()
	s := scanner{ctx: ctx, root: r, remaining: 250000, metadataLeft: 32 << 20}
	entries, ok := s.list(".")
	if err := ctx.Err(); err != nil {
		return ScanResult{}, err
	}
	if !ok {
		return ScanResult{Failed: s.failed}, errRoot
	}
	walk := s
	next := *old
	next.Books = maps.Clone(old.Books)
	seen := make(map[string]bool)
	done, failed := 0, s.failed
	changed := false
	result := func() ScanResult {
		return ScanResult{Books: done, Failed: failed, Changed: changed}
	}
	progress := func() {
		if report != nil {
			report(done, failed)
		}
	}
	checkpoint := func(cause error) error {
		m.mu.Lock()
		if m.roots[id] != old {
			keep := m.keepBooksLocked()
			m.mu.Unlock()
			marked, err := m.markMissingExcept(context.Background(), keep, old.Books, next.Books)
			if marked {
				changed = true
			}
			if err != nil {
				return errors.Join(cause, err)
			}
			return cause
		}
		if booksEqual(old.Books, next.Books) {
			m.mu.Unlock()
			return cause
		}
		err := m.replace(id, &next)
		m.mu.Unlock()
		if err != nil {
			return errors.Join(cause, err)
		}
		changed = true
		return cause
	}
	var (
		snapshotLoaded bool
		snapshotOK     bool
		snapshot       store.LocalCatalogSnapshot
	)
	loadSnapshot := func() bool {
		if snapshotLoaded {
			return snapshotOK
		}
		snapshotLoaded = true
		if sourceID == 0 || len(old.Books) == 0 {
			return false
		}
		var err error
		snapshot, err = m.db.SourceActiveCatalog(ctx, sourceID)
		snapshotOK = err == nil
		return snapshotOK
	}
	progress()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			err = checkpoint(err)
			return result(), err
		}
		if !entry.dir && !isArchive(entry.name) {
			continue
		}
		url := key(id, entry.name)
		stamp, ok := fingerprint(&walk, entry)
		if !ok {
			failed++
			progress()
			continue
		}
		if prior, exists := old.Books[url]; exists && prior.Stamp == stamp {
			if loadSnapshot() && fastPathReady(snapshot, url, prior) {
				seen[url] = true
				done++
				progress()
				continue
			}
		}
		b := Book{Path: entry.name, Title: entry.name}
		if !entry.dir {
			b.Title = stem(entry.name)
		}
		before := s.failed
		s.chapter(&b, entry, true)
		if err := ctx.Err(); err != nil {
			err = checkpoint(err)
			return result(), err
		}
		if s.failed != before {
			failed += s.failed - before
			progress()
			continue
		}
		if len(b.Chapters) == 0 {
			continue
		}
		if b.Cover == nil {
			b.Cover = &b.Chapters[0].Pages[0]
		}
		indexed, persisted, err := m.syncBook(ctx, id, old, url, stamp, b)
		if persisted {
			changed = true
		}
		if err != nil {
			err = checkpoint(err)
			return result(), err
		}
		next.Books[url] = indexed
		seen[url] = true
		done++
		progress()
	}
	if err := ctx.Err(); err != nil {
		err = checkpoint(err)
		return result(), err
	}
	m.mu.Lock()
	if m.roots[id] != old {
		keep := m.keepBooksLocked()
		m.mu.Unlock()
		marked, err := m.markMissingExcept(context.Background(), keep, old.Books, next.Books)
		if marked {
			changed = true
		}
		if err != nil {
			return result(), errors.Join(errRoot, err)
		}
		return result(), errRoot
	}
	current, err := m.acquire(old)
	if err != nil {
		if !booksEqual(old.Books, next.Books) {
			if saveErr := m.replace(id, &next); saveErr != nil {
				m.mu.Unlock()
				return result(), errors.Join(err, saveErr)
			}
			changed = true
		}
		m.mu.Unlock()
		return result(), err
	}
	defer current.Close()
	// Only a complete scan of the still-authorized root confirms absence.
	// Persist the updated index before marking missing in SQLite so a write
	// failure never leaves active index entries marked missing in DB.
	// While an index is lost the order is reversed, as no later scan could
	// tell that a book dropped from this one was ever in this directory.
	if failed == 0 {
		gone := make(map[string]model.MangaID)
		for url, book := range next.Books {
			if !seen[url] {
				gone[url] = book.ID
				delete(next.Books, url)
			}
		}
		if m.lost && len(gone) > 0 {
			if err := m.db.MarkLocalBooksMissing(ctx, gone); err != nil {
				m.mu.Unlock()
				return result(), err
			}
			changed = true
		}
	}
	if !booksEqual(old.Books, next.Books) {
		if err := m.replace(id, &next); err != nil {
			m.mu.Unlock()
			return result(), err
		}
		changed = true
	}
	var keep map[string]model.MangaID
	reconcile := failed == 0 && !m.lost
	if reconcile {
		keep = m.keepBooksLocked()
	}
	m.mu.Unlock()
	if reconcile {
		marked, err := m.markMissingExcept(ctx, keep)
		if marked {
			changed = true
		}
		if err != nil {
			return result(), err
		}
	}
	return result(), nil
}

func (m *Manager) syncBook(ctx context.Context, id string, g *grant, url, stamp string, b Book) (indexedBook, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.roots[id] != g {
		return indexedBook{}, false, errRoot
	}
	if err := m.checkSource(ctx); err != nil {
		return indexedBook{}, false, err
	}
	info := model.MangaInfo{URL: url, Title: b.Title, Author: b.Author, Description: b.Description, ThumbnailURL: key(url, stamp)}
	rows, err := m.db.AddBrowsedManga(ctx, m.source, []model.MangaInfo{info})
	if err != nil {
		return indexedBook{}, false, err
	}
	book := indexedBook{ID: rows[0].ID, Title: b.Title, Stamp: stamp, Cover: *b.Cover, Chapters: make(map[string][]Page)}
	if err = m.db.UpdateMangaDetails(ctx, book.ID, info); err != nil {
		return indexedBook{}, true, err
	}
	chapters := make([]model.ChapterInfo, len(b.Chapters))
	for i, c := range b.Chapters {
		chapterURL := key(url, c.Path)
		order := len(chapters) - 1 - i
		chapters[order] = model.ChapterInfo{URL: chapterURL, Name: c.Name, Number: c.Number, SourceOrder: order}
		book.Chapters[chapterURL] = c.Pages
	}
	if _, err = m.db.SyncChaptersByURL(ctx, book.ID, chapters); err != nil {
		return indexedBook{}, true, err
	}
	stored, err := m.db.Chapters(ctx, book.ID)
	if err != nil {
		return indexedBook{}, true, err
	}
	var updates map[model.ChapterID]int
	for _, c := range stored {
		if n := len(book.Chapters[c.URL]); n > 0 && n != c.PageCount {
			if updates == nil {
				updates = make(map[model.ChapterID]int)
			}
			updates[c.ID] = n
		}
	}
	if len(updates) > 0 {
		if err = m.db.SetChapterPageCounts(ctx, updates); err != nil {
			return indexedBook{}, true, err
		}
	}
	return book, true, nil
}
