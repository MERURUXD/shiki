// Package mihon reads and writes Mihon-compatible backups (.tachibk): a
// gzip-compressed protobuf written by kotlinx.serialization.
//
// Only fields Shiki maps to its own model are decoded. Every other field,
// including ones added by Suwayomi, TachiyomiSY or future versions, is kept
// verbatim in the message's Unknown bytes and written back on export.
// Field numbers follow mihonapp/mihon app/.../data/backup/models; Suwayomi's
// meta maps use number 9000.
package mihon

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"unsafe"
)

type Backup struct {
	Manga      []Manga
	Categories []Category
	Sources    []Source
	Meta       map[string]string // Suwayomi global meta
	Unknown    []byte            // preferences, extension stores, server settings, fork data...
}

type Manga struct {
	Source       int64
	URL          string
	Title        string
	Artist       string
	Author       string
	Description  string
	Genres       []string
	Status       int32
	ThumbnailURL string
	DateAdded    int64 // unix ms
	Chapters     []Chapter
	Categories   []int64 // Category.Order values, not ids
	Favorite     bool    // absent on the wire means true
	History      []History
	Initialized  bool
	Meta         map[string]string // Suwayomi manga meta
	Unknown      []byte            // tracking, viewer flags, notes, memo, fork fields...
}

type Chapter struct {
	URL           string
	Name          string
	Scanlator     string
	Read          bool
	Bookmark      bool
	LastPageRead  int64
	DateFetch     int64 // unix ms
	DateUpload    int64 // unix ms
	ChapterNumber float32
	SourceOrder   int64
	Meta          map[string]string // Suwayomi chapter meta
	Unknown       []byte
}

type Category struct {
	Name    string
	Order   int64
	Flags   int64
	Meta    map[string]string // Suwayomi category meta
	Unknown []byte            // Mihon id, fork sync fields...
}

type History struct {
	URL          string // chapter URL
	LastRead     int64  // unix ms
	ReadDuration int64  // ms
	Unknown      []byte
}

type Source struct {
	Name     string
	SourceID int64
	Unknown  []byte
}

// ErrTooLarge is returned when a backup decompresses past the size limit,
// or would take more memory than that to hold once decoded.
var ErrTooLarge = errors.New("mihon: backup exceeds size limit")

// Decode reads a backup, gzip-compressed or bare. limit caps the
// decompressed size so a small file cannot expand without bound, and also
// the memory the decoded backup may take beyond its bytes: a near-empty
// message on the wire is a few bytes but a whole struct once decoded, so
// a backup of millions of them would otherwise expand a thousandfold.
func Decode(r io.Reader, limit int64) (*Backup, error) {
	br := bufio.NewReader(r)
	if magic, _ := br.Peek(2); bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("mihon: %w", err)
		}
		defer zr.Close()
		r = zr
	} else {
		r = br
	}
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("mihon: %w", err)
	}
	if int64(len(b)) > limit {
		return nil, ErrTooLarge
	}
	return unmarshal(b, limit)
}

// Encode writes the backup gzip-compressed, as Mihon does.
func Encode(w io.Writer, b *Backup) error {
	zw := gzip.NewWriter(w)
	if _, err := zw.Write(b.Marshal()); err != nil {
		return err
	}
	return zw.Close()
}

// Unmarshal decodes a bare backup without a memory budget; use Decode
// for untrusted input.
func Unmarshal(data []byte) (*Backup, error) { return unmarshal(data, math.MaxInt64) }

func unmarshal(data []byte, budget int64) (*Backup, error) {
	var b Backup
	d := &decoder{left: budget}
	err := forEachField(data, func(f field) error {
		switch f.num {
		case 1:
			return message(d, f, &b.Manga, d.manga)
		case 2:
			return message(d, f, &b.Categories, d.category)
		case 101:
			return message(d, f, &b.Sources, d.source)
		case 9000:
			return mapEntry(d, f, &b.Meta)
		}
		b.Unknown = append(b.Unknown, f.raw...)
		return nil
	})
	if errors.Is(err, ErrTooLarge) {
		return nil, ErrTooLarge
	}
	if err != nil {
		return nil, fmt.Errorf("mihon: backup: %w", err)
	}
	return &b, nil
}

func (b *Backup) Marshal() []byte {
	var e encoder
	for _, m := range b.Manga {
		e.bytes(1, m.marshal())
	}
	for _, c := range b.Categories {
		e.bytes(2, c.marshal())
	}
	for _, s := range b.Sources {
		e.bytes(101, s.marshal())
	}
	e.stringMap(9000, b.Meta)
	return append(e, b.Unknown...)
}

func (d *decoder) manga(data []byte) (Manga, error) {
	m := Manga{Favorite: true}
	err := forEachField(data, func(f field) error {
		switch f.num {
		case 1:
			return f.int64(&m.Source)
		case 2:
			return f.str(&m.URL)
		case 3:
			return f.str(&m.Title)
		case 4:
			return f.str(&m.Artist)
		case 5:
			return f.str(&m.Author)
		case 6:
			return f.str(&m.Description)
		case 7:
			var g string
			if err := d.charge(2 * unsafe.Sizeof(g)); err != nil {
				return err
			}
			if err := f.str(&g); err != nil {
				return err
			}
			m.Genres = append(m.Genres, g)
			return nil
		case 8:
			return f.int32(&m.Status)
		case 9:
			return f.str(&m.ThumbnailURL)
		case 13:
			return f.int64(&m.DateAdded)
		case 16:
			return message(d, f, &m.Chapters, d.chapter)
		case 17:
			return f.int64s(d, &m.Categories)
		case 100:
			return f.bool(&m.Favorite)
		case 104:
			return message(d, f, &m.History, d.history)
		case 111:
			return f.bool(&m.Initialized)
		case 9000:
			return mapEntry(d, f, &m.Meta)
		}
		m.Unknown = append(m.Unknown, f.raw...)
		return nil
	})
	if err == nil && m.URL == "" {
		err = errors.New("manga without url")
	}
	return m, err
}

func (m *Manga) marshal() []byte {
	var e encoder
	e.int64(1, m.Source)
	e.str(2, m.URL)
	e.str(3, m.Title)
	e.optStr(4, m.Artist)
	e.optStr(5, m.Author)
	e.optStr(6, m.Description)
	for _, g := range m.Genres {
		e.str(7, g)
	}
	e.optInt64(8, int64(m.Status))
	e.optStr(9, m.ThumbnailURL)
	e.optInt64(13, m.DateAdded)
	for _, c := range m.Chapters {
		e.bytes(16, c.marshal())
	}
	for _, c := range m.Categories {
		e.int64(17, c)
	}
	e.bool(100, m.Favorite)
	for _, h := range m.History {
		e.bytes(104, h.marshal())
	}
	if m.Initialized {
		e.bool(111, true)
	}
	e.stringMap(9000, m.Meta)
	return append(e, m.Unknown...)
}

func (d *decoder) chapter(data []byte) (Chapter, error) {
	var c Chapter
	err := forEachField(data, func(f field) error {
		switch f.num {
		case 1:
			return f.str(&c.URL)
		case 2:
			return f.str(&c.Name)
		case 3:
			return f.str(&c.Scanlator)
		case 4:
			return f.bool(&c.Read)
		case 5:
			return f.bool(&c.Bookmark)
		case 6:
			return f.int64(&c.LastPageRead)
		case 7:
			return f.int64(&c.DateFetch)
		case 8:
			return f.int64(&c.DateUpload)
		case 9:
			return f.float32(&c.ChapterNumber)
		case 10:
			return f.int64(&c.SourceOrder)
		case 9000:
			return mapEntry(d, f, &c.Meta)
		}
		c.Unknown = append(c.Unknown, f.raw...)
		return nil
	})
	if err == nil && c.URL == "" {
		err = errors.New("chapter without url")
	}
	return c, err
}

func (c *Chapter) marshal() []byte {
	var e encoder
	e.str(1, c.URL)
	e.str(2, c.Name)
	e.optStr(3, c.Scanlator)
	if c.Read {
		e.bool(4, true)
	}
	if c.Bookmark {
		e.bool(5, true)
	}
	e.optInt64(6, c.LastPageRead)
	e.optInt64(7, c.DateFetch)
	e.optInt64(8, c.DateUpload)
	if c.ChapterNumber != 0 {
		e.float32(9, c.ChapterNumber)
	}
	e.optInt64(10, c.SourceOrder)
	e.stringMap(9000, c.Meta)
	return append(e, c.Unknown...)
}

func (d *decoder) category(data []byte) (Category, error) {
	var c Category
	err := forEachField(data, func(f field) error {
		switch f.num {
		case 1:
			return f.str(&c.Name)
		case 2:
			return f.int64(&c.Order)
		case 100:
			return f.int64(&c.Flags)
		case 9000:
			return mapEntry(d, f, &c.Meta)
		}
		c.Unknown = append(c.Unknown, f.raw...)
		return nil
	})
	return c, err
}

func (c *Category) marshal() []byte {
	var e encoder
	e.str(1, c.Name)
	e.optInt64(2, c.Order)
	e.optInt64(100, c.Flags)
	e.stringMap(9000, c.Meta)
	return append(e, c.Unknown...)
}

func (d *decoder) history(data []byte) (History, error) {
	var h History
	err := forEachField(data, func(f field) error {
		switch f.num {
		case 1:
			return f.str(&h.URL)
		case 2:
			return f.int64(&h.LastRead)
		case 3:
			return f.int64(&h.ReadDuration)
		}
		h.Unknown = append(h.Unknown, f.raw...)
		return nil
	})
	return h, err
}

func (h *History) marshal() []byte {
	var e encoder
	e.str(1, h.URL)
	e.int64(2, h.LastRead)
	e.optInt64(3, h.ReadDuration)
	return append(e, h.Unknown...)
}

func (d *decoder) source(data []byte) (Source, error) {
	var s Source
	err := forEachField(data, func(f field) error {
		switch f.num {
		case 1:
			return f.str(&s.Name)
		case 2:
			return f.int64(&s.SourceID)
		}
		s.Unknown = append(s.Unknown, f.raw...)
		return nil
	})
	return s, err
}

func (s *Source) marshal() []byte {
	var e encoder
	e.optStr(1, s.Name)
	e.int64(2, s.SourceID)
	return append(e, s.Unknown...)
}
