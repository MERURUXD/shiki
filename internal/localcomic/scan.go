package localcomic

import (
	"cmp"
	"context"
	"encoding/xml"
	"io"
	"math"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/MERURUXD/shiki/internal/chapternum"
)

type Book struct {
	Path, Title, Author, Description string
	Cover                            *Page
	Chapters                         []Chapter
}
type Chapter struct {
	Path, Name string
	Number     float64
	Pages      []Page
}
type Page struct{ Path, Entry string }

type scanner struct {
	ctx               context.Context
	root              *os.Root
	failed, remaining int
	metadataLeft      int
}

// Scan reports the number of indexed books and failed items. A nonzero
// failure count makes the result unsuitable for inferring deletions.
func Scan(ctx context.Context, root string, report func(done, failed int)) ([]Book, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, 0, errRoot
	}
	defer r.Close()
	return scanRoot(ctx, r, report)
}

// Keep the verified directory handle pinned across the operation.
func scanRoot(ctx context.Context, r *os.Root, report func(done, failed int)) ([]Book, int, error) {
	s := scanner{ctx: ctx, root: r, remaining: 250000, metadataLeft: 32 << 20}
	entries, ok := s.list(".")
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	if !ok {
		return nil, 0, errRoot
	}
	var books []Book
	if report != nil {
		report(0, s.failed)
	}
	for _, item := range entries {
		if ctx.Err() != nil {
			return nil, s.failed, ctx.Err()
		}
		if !item.dir && !isArchive(item.name) {
			continue
		}
		b := Book{Path: item.name, Title: item.name}
		if !item.dir {
			b.Title = stem(item.name)
		}
		s.chapter(&b, item, true)
		if len(b.Chapters) > 0 {
			if b.Cover == nil {
				b.Cover = &b.Chapters[0].Pages[0]
			}
			books = append(books, b)
		}
		if report != nil {
			report(len(books), s.failed)
		}
	}
	if ctx.Err() != nil {
		return nil, s.failed, ctx.Err()
	}
	return books, s.failed, nil
}

type item struct {
	name string
	dir  bool
}

func (s *scanner) list(dir string) ([]item, bool) {
	f, err := openLocal(s.root, dir, true)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	var items []item
	for s.ctx.Err() == nil {
		names, err := f.Readdirnames(256)
		if err == io.EOF {
			break
		}
		if err != nil || len(names) > s.remaining {
			return nil, false
		}
		s.remaining -= len(names)
		for _, base := range names {
			if strings.HasPrefix(base, ".") {
				continue
			}
			name := path.Join(dir, base)
			if !validName(name) {
				s.failed++
				continue
			}
			info, e := s.root.Lstat(name)
			if e != nil || !info.IsDir() && !info.Mode().IsRegular() {
				s.failed++
				continue
			}
			items = append(items, item{name, info.IsDir()})
		}
	}
	slices.SortFunc(items, func(a, b item) int { return natural(a.name, b.name) })
	return items, true
}

type comicInfo struct {
	XMLName                                xml.Name `xml:"ComicInfo"`
	Series, Title, Writer, Summary, Number string
}

func stem(name string) string { return strings.TrimSuffix(name, path.Ext(name)) }

func (s *scanner) chapter(b *Book, src item, top bool) {
	var entries []item
	var a *archive
	if src.dir {
		var ok bool
		entries, ok = s.list(src.name)
		if !ok {
			s.failed++
			return
		}
	} else {
		var err error
		a, err = openArchive(s.ctx, s.root, src.name)
		if err != nil {
			s.failed++
			return
		}
		defer a.file.Close()
		if len(a.files) > s.remaining {
			s.failed++
			return
		}
		s.remaining -= len(a.files)
		for name, f := range a.files {
			// Skip hidden files as list does. Archives made by macOS Finder
			// hold a "._" companion, named like an image, for each page.
			if f.Mode().IsRegular() && !strings.HasPrefix(path.Base(name), ".") {
				entries = append(entries, item{name: name})
			}
		}
		slices.SortFunc(entries, func(a, b item) int { return natural(a.name, b.name) })
	}
	c := Chapter{Path: src.name, Name: path.Base(src.name)}
	if a != nil {
		c.Name = stem(c.Name)
	}
	var children []item
	var meta comicInfo
	var cover *Page
	before := s.failed
	for _, e := range entries {
		if s.ctx.Err() != nil {
			return
		}
		if e.dir || isArchive(e.name) {
			if top && src.dir {
				children = append(children, e)
			}
			continue
		}
		base := path.Base(e.name)
		metadata := strings.EqualFold(base, "ComicInfo.xml")
		if !metadata && !isImage(base) {
			continue
		}
		p := Page{Path: e.name}
		var data []byte
		var err error
		if a != nil {
			p = Page{Path: src.name, Entry: e.name}
			data, _, err = member(s.ctx, a.files[e.name], metadata)
		} else {
			data, _, err = loose(s.ctx, s.root, e.name, metadata)
		}
		if err != nil {
			s.failed++
			continue
		}
		if metadata {
			var m comicInfo
			if len(data) > s.metadataLeft || xml.Unmarshal(data, &m) != nil {
				s.failed++
				continue
			}
			s.metadataLeft -= len(data)
			meta = m
		} else if strings.EqualFold(stem(base), "cover") {
			cover = &p
		} else {
			c.Pages = append(c.Pages, p)
		}
	}
	if cover != nil && b.Cover == nil {
		b.Cover = cover
	}
	if top {
		b.Title = cmp.Or(meta.Series, meta.Title, b.Title)
	}
	b.Author = cmp.Or(b.Author, meta.Writer)
	b.Description = cmp.Or(b.Description, meta.Summary)
	if len(c.Pages) == 0 && cover != nil && len(children) == 0 {
		c.Pages = []Page{*cover}
	}
	if len(c.Pages) > 0 {
		c.Number = chapterNumber(meta.Number, b.Title, c.Name)
		c.Name = cmp.Or(meta.Title, c.Name)
		b.Chapters = append(b.Chapters, c)
	} else if a != nil && s.failed == before {
		s.failed++
	}
	for _, child := range children {
		if s.ctx.Err() != nil {
			return
		}
		s.chapter(b, child, false)
	}
}

func chapterNumber(number, title, name string) float64 {
	if n, err := strconv.ParseFloat(strings.TrimSpace(number), 64); err == nil && n >= 0 && !math.IsInf(n, 1) {
		return n
	}
	return chapternum.Parse(title, name)
}

func natural(a, b string) int {
	x, y := strings.ToLower(a), strings.ToLower(b)
	for len(x) > 0 && len(y) > 0 {
		if digit(x[0]) && digit(y[0]) {
			i, j := 1, 1
			for i < len(x) && digit(x[i]) {
				i++
			}
			for j < len(y) && digit(y[j]) {
				j++
			}
			m, n := strings.TrimLeft(x[:i], "0"), strings.TrimLeft(y[:j], "0")
			if len(m) != len(n) {
				return len(m) - len(n)
			}
			if m != n {
				return strings.Compare(m, n)
			}
			x, y = x[i:], y[j:]
		} else {
			if x[0] != y[0] {
				return int(x[0]) - int(y[0])
			}
			x, y = x[1:], y[1:]
		}
	}
	if len(x) != len(y) {
		return len(x) - len(y)
	}
	return strings.Compare(a, b)
}
func digit(c byte) bool { return c >= '0' && c <= '9' }
