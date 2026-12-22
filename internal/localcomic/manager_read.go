package localcomic

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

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
func (m *Manager) lookup(ctx context.Context, id model.MangaID) (string, *os.Root, indexedBook, error) {
	if err := m.checkSource(ctx); err != nil {
		return "", nil, indexedBook{}, err
	}
	row, err := m.db.Manga(ctx, id)
	if err != nil {
		return "", nil, indexedBook{}, err
	}
	if row.SourceID == m.source {
		for rootID, g := range m.roots {
			if b, ok := g.Books[row.URL]; ok && b.ID == id {
				r, err := m.acquire(g)
				return rootID, r, b, err
			}
		}
	}
	return "", nil, indexedBook{}, fmt.Errorf("%w: local manga %d", model.ErrNotFound, id)
}

func (m *Manager) Cover(ctx context.Context, id model.MangaID) (*images.Image, error) {
	m.mu.RLock()
	rootID, r, b, err := m.lookup(ctx, id)
	cover := b.Cover
	m.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return m.readPage(ctx, rootID, r, cover)
}

func (m *Manager) pages(ctx context.Context, id model.ChapterID) (string, *os.Root, []Page, error) {
	c, err := m.db.Chapter(ctx, id)
	if err != nil {
		return "", nil, nil, err
	}
	if !c.MissingSince.IsZero() {
		return "", nil, nil, fmt.Errorf("%w: local chapter %d", model.ErrNotFound, id)
	}
	rootID, r, b, err := m.lookup(ctx, c.MangaID)
	if err != nil {
		return "", nil, nil, err
	}
	pages := b.Chapters[c.URL]
	if len(pages) == 0 {
		r.Close()
		return "", nil, nil, fmt.Errorf("%w: local chapter %d", model.ErrNotFound, id)
	}
	return rootID, r, pages, nil
}

func (m *Manager) PageCount(ctx context.Context, id model.ChapterID) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, r, pages, err := m.pages(ctx, id)
	if err != nil {
		return 0, err
	}
	r.Close()
	return len(pages), nil
}

func (m *Manager) PageImage(ctx context.Context, id model.ChapterID, index int) (*images.Image, error) {
	m.mu.RLock()
	rootID, r, pages, err := m.pages(ctx, id)
	if err != nil {
		m.mu.RUnlock()
		return nil, err
	}
	if index < 0 || index >= len(pages) {
		m.mu.RUnlock()
		r.Close()
		return nil, fmt.Errorf("%w: no page %d", model.ErrNotFound, index)
	}
	page := pages[index]
	m.mu.RUnlock()
	defer r.Close()
	return m.readPage(ctx, rootID, r, page)
}

func (m *Manager) readPage(ctx context.Context, rootID string, r *os.Root, p Page) (*images.Image, error) {
	var data []byte
	var mime string
	var err error
	switch {
	case p.Entry == "" && isImage(p.Path):
		f, e := openLocal(r, p.Path, false)
		if e != nil {
			return nil, errInvalid
		}
		defer f.Close()
		st, e := f.Stat()
		if e != nil {
			return nil, errInvalid
		}
		vkey := verifiedPageKey{
			rootID:  rootID,
			path:    p.Path,
			size:    st.Size(),
			modTime: st.ModTime().UnixNano(),
		}
		verified, epoch := m.cache.isPageVerified(vkey, st)
		fullDecode := !verified
		if fullDecode {
			m.cache.fullDecodes.Add(1)
		}
		data, mime, err = contentWithDecode(ctx, f, st.Size(), false, fullDecode)
		if err == nil && fullDecode {
			m.cache.markPageVerified(vkey, st, epoch)
		}
	case isArchive(p.Path) && isImage(p.Entry) && validName(p.Entry):
		info, e := statLocal(r, p.Path)
		if e != nil {
			return nil, errInvalid
		}
		ca, e := m.cache.acquireArchive(ctx, rootID, r, p.Path, info)
		if e != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, e
		}
		defer m.cache.releaseArchive(ca)
		entry := ca.archive.files[p.Entry]
		if entry == nil {
			return nil, errInvalid
		}
		vkey := verifiedPageKey{
			rootID:  rootID,
			path:    p.Path,
			entry:   p.Entry,
			size:    ca.key.size,
			modTime: ca.key.modTime,
		}
		verified, epoch := m.cache.isPageVerified(vkey, ca.info)
		fullDecode := !verified
		if fullDecode {
			m.cache.fullDecodes.Add(1)
		}
		data, mime, err = memberWithDecode(ctx, entry, false, fullDecode)
		if err == nil && fullDecode {
			m.cache.markPageVerified(vkey, ca.info, epoch)
		}
	default:
		return nil, errInvalid
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errInvalid
	}
	return images.FromBytes(mime, data, time.Time{}), nil
}
