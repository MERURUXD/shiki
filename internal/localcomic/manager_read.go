package localcomic

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/model"
)

func (m *Manager) Browse(ctx context.Context, query string, page int) ([]model.Manga, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if page < 1 {
		return nil, false, model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	out := []model.Manga{}
	if m.source == 0 {
		return out, false, nil
	}
	if err := m.checkSource(ctx); err != nil {
		return nil, false, err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	type match struct {
		url, title string
		id         model.MangaID
	}
	var matches []match
	for _, g := range m.roots {
		if !m.permitted(g) {
			continue
		}
		for url, b := range g.Books {
			if strings.Contains(strings.ToLower(b.Title), query) {
				matches = append(matches, match{url, b.Title, b.ID})
			}
		}
	}
	slices.SortFunc(matches, func(a, b match) int {
		if n := natural(a.title, b.title); n != 0 {
			return n
		}
		return strings.Compare(a.url, b.url)
	})
	const size = 50
	if page-1 > len(matches)/size {
		return out, false, nil
	}
	start := (page - 1) * size
	end := min(start+size, len(matches))
	for _, b := range matches[start:end] {
		row, err := m.db.Manga(ctx, b.id)
		if err != nil {
			return nil, false, err
		}
		if row.SourceID != m.source || row.URL != b.url {
			return nil, false, errInvalid
		}
		out = append(out, row)
	}
	return out, end < len(matches), nil
}

// Database URLs are opaque lookup keys, never filesystem names.
func (m *Manager) lookup(ctx context.Context, id model.MangaID) (*os.Root, indexedBook, error) {
	if err := m.checkSource(ctx); err != nil {
		return nil, indexedBook{}, err
	}
	row, err := m.db.Manga(ctx, id)
	if err != nil {
		return nil, indexedBook{}, err
	}
	if row.SourceID == m.source {
		for _, g := range m.roots {
			if b, ok := g.Books[row.URL]; ok && b.ID == id {
				r, err := m.acquire(g)
				return r, b, err
			}
		}
	}
	return nil, indexedBook{}, fmt.Errorf("%w: local manga %d", model.ErrNotFound, id)
}

func (m *Manager) Cover(ctx context.Context, id model.MangaID) (*images.Image, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, b, err := m.lookup(ctx, id)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return readRoot(ctx, r, b.Cover)
}

func (m *Manager) pages(ctx context.Context, id model.ChapterID) (*os.Root, []Page, error) {
	c, err := m.db.Chapter(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if !c.MissingSince.IsZero() {
		return nil, nil, fmt.Errorf("%w: local chapter %d", model.ErrNotFound, id)
	}
	r, b, err := m.lookup(ctx, c.MangaID)
	if err != nil {
		return nil, nil, err
	}
	pages := b.Chapters[c.URL]
	if len(pages) == 0 {
		r.Close()
		return nil, nil, fmt.Errorf("%w: local chapter %d", model.ErrNotFound, id)
	}
	return r, pages, nil
}

func (m *Manager) PageCount(ctx context.Context, id model.ChapterID) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, pages, err := m.pages(ctx, id)
	if err != nil {
		return 0, err
	}
	r.Close()
	return len(pages), nil
}

func (m *Manager) PageImage(ctx context.Context, id model.ChapterID, index int) (*images.Image, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, pages, err := m.pages(ctx, id)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if index < 0 || index >= len(pages) {
		return nil, fmt.Errorf("%w: no page %d", model.ErrNotFound, index)
	}
	return readRoot(ctx, r, pages[index])
}
