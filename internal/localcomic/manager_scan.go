package localcomic

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"path/filepath"

	"github.com/MERURUXD/shiki/internal/model"
)

func booksEqual(a, b map[string]indexedBook) bool {
	return maps.EqualFunc(a, b, func(x, y indexedBook) bool { return x.ID == y.ID && x.Stamp == y.Stamp })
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

func (m *Manager) Rescan(ctx context.Context, id string, report func(done, failed int)) (int, int, error) {
	m.scan.Lock()
	defer m.scan.Unlock()
	m.mu.RLock()
	old := m.roots[id]
	m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	r, err := m.acquire(old)
	if err != nil {
		return 0, 0, err
	}
	defer r.Close()
	s := scanner{ctx: ctx, root: r, remaining: 250000, metadataLeft: 32 << 20}
	entries, ok := s.list(".")
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if !ok {
		return 0, s.failed, errRoot
	}
	walk := s
	next := *old
	next.Books = maps.Clone(old.Books)
	seen := make(map[string]bool)
	done, failed := 0, s.failed
	progress := func() {
		if report != nil {
			report(done, failed)
		}
	}
	checkpoint := func(cause error) error {
		if booksEqual(old.Books, next.Books) {
			return cause
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.roots[id] != old {
			return cause
		}
		if err := m.replace(id, &next); err != nil {
			return errors.Join(cause, err)
		}
		return cause
	}
	progress()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return done, failed, checkpoint(err)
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
			row, e := m.db.Manga(ctx, prior.ID)
			if e == nil && row.URL == url && row.SourceID == m.SourceID() {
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
			return done, failed, checkpoint(err)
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
		indexed, err := m.syncBook(ctx, id, old, url, stamp, b)
		if err != nil {
			return done, failed, checkpoint(err)
		}
		next.Books[url] = indexed
		seen[url] = true
		done++
		progress()
	}
	if err := ctx.Err(); err != nil {
		return done, failed, checkpoint(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.roots[id] != old {
		return done, failed, errRoot
	}
	current, err := m.acquire(old)
	if err != nil {
		if !booksEqual(old.Books, next.Books) {
			if saveErr := m.replace(id, &next); saveErr != nil {
				return done, failed, errors.Join(err, saveErr)
			}
		}
		return done, failed, err
	}
	defer current.Close()
	// Only a complete scan of the still-authorized root confirms absence.
	// Keep the previous index on write failure so a later scan can retry.
	if failed == 0 {
		for url := range next.Books {
			if !seen[url] {
				delete(next.Books, url)
			}
		}
		keep := make(map[string]model.MangaID, len(next.Books))
		for url, book := range next.Books {
			keep[url] = book.ID
		}
		for otherID, g := range m.roots {
			if otherID == id {
				continue
			}
			for url, book := range g.Books {
				keep[url] = book.ID
			}
		}
		if err := m.markMissingExcept(ctx, keep); err != nil {
			return done, failed, err
		}
	}
	if booksEqual(old.Books, next.Books) {
		return done, failed, nil
	}
	return done, failed, m.replace(id, &next)
}

func (m *Manager) syncBook(ctx context.Context, id string, g *grant, url, stamp string, b Book) (indexedBook, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.roots[id] != g {
		return indexedBook{}, errRoot
	}
	if err := m.checkSource(ctx); err != nil {
		return indexedBook{}, err
	}
	info := model.MangaInfo{URL: url, Title: b.Title, Author: b.Author, Description: b.Description, ThumbnailURL: key(url, stamp)}
	rows, err := m.db.AddBrowsedManga(ctx, m.source, []model.MangaInfo{info})
	if err != nil {
		return indexedBook{}, err
	}
	book := indexedBook{ID: rows[0].ID, Title: b.Title, Stamp: stamp, Cover: *b.Cover, Chapters: make(map[string][]Page)}
	if err = m.db.UpdateMangaDetails(ctx, book.ID, info); err != nil {
		return indexedBook{}, err
	}
	chapters := make([]model.ChapterInfo, len(b.Chapters))
	for i, c := range b.Chapters {
		chapterURL := key(url, c.Path)
		order := len(chapters) - 1 - i
		chapters[order] = model.ChapterInfo{URL: chapterURL, Name: c.Name, Number: c.Number, SourceOrder: order}
		book.Chapters[chapterURL] = c.Pages
	}
	if _, err = m.db.SyncChaptersByURL(ctx, book.ID, chapters); err != nil {
		return indexedBook{}, err
	}
	stored, err := m.db.Chapters(ctx, book.ID)
	if err != nil {
		return indexedBook{}, err
	}
	for _, c := range stored {
		if n := len(book.Chapters[c.URL]); n > 0 && n != c.PageCount {
			if err = m.db.SetChapterPageCount(ctx, c.ID, n); err != nil {
				return indexedBook{}, err
			}
		}
	}
	return book, nil
}
