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

// Decode reads a backup, gzip-compressed or bare. limit caps the memory
// the backup takes in all: its decompressed bytes, which a small file
// could otherwise expand to without bound, the buffers they were read
// into, and everything decoded from them. A near-empty message is a few
// bytes on the wire but a whole struct once decoded, so a backup of
// millions of them would otherwise expand a thousandfold. The cap is on
// live heap; the process may hold up to about twice that before a GC.
func Decode(r io.Reader, limit int64) (*Backup, error) {
	br := bufio.NewReader(r)
	magic, err := br.Peek(2)
	if len(magic) == 0 {
		if err == io.EOF {
			return nil, errors.New("mihon: backup file is empty")
		}
		return nil, fmt.Errorf("mihon: %w", err)
	}
	if bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("mihon: %w", err)
		}
		defer zr.Close()
		r = zr
	} else {
		r = br
	}
	b, spent, err := readAll(r, limit)
	if errors.Is(err, ErrTooLarge) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("mihon: %w", err)
	}
	return unmarshal(b, limit-spent)
}

// readAll reads r whole if that takes at most limit bytes of memory, and
// returns what it took: the bytes and the chunks they were read in, which
// stay live until a GC. Chunks copied once take twice the size, where one
// array grown by doubling takes up to four times.
func readAll(r io.Reader, limit int64) ([]byte, int64, error) {
	var chunks [][]byte
	var n, spent int64
	for size := int64(4 << 10); ; size = min(2*size, 1<<20) {
		if n == limit {
			// One byte more, read without keeping it, tells a backup
			// that fills the limit from one past it.
			m, err := fill(r, make([]byte, 1))
			if m > 0 {
				return nil, 0, ErrTooLarge
			}
			if err != io.EOF {
				return nil, 0, err
			}
			break
		}
		c := make([]byte, min(size, limit-n))
		if spent += int64(len(c)); spent > limit {
			return nil, 0, ErrTooLarge
		}
		m, err := fill(r, c)
		chunks = append(chunks, c[:m])
		n += int64(m)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 0, err
		}
	}
	if spent += n; spent > limit {
		return nil, 0, ErrTooLarge
	}
	b := make([]byte, 0, n)
	for _, c := range chunks {
		b = append(b, c...)
	}
	return b, spent, nil
}

// fill reads into b until it is full or r fails. Unlike io.ReadFull it
// passes io.ErrUnexpectedEOF from r on, which is how gzip reports a cut
// stream, and ends with io.EOF only where r did.
func fill(r io.Reader, b []byte) (int, error) {
	n := 0
	for n < len(b) {
		m, err := r.Read(b[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// Encode writes the backup gzip-compressed, as Mihon does.
func Encode(w io.Writer, b *Backup) error {
	zw := gzip.NewWriter(w)
	if _, err := zw.Write(b.Marshal()); err != nil {
		return err
	}
	return zw.Close()
}

func unmarshal(data []byte, budget int64) (*Backup, error) {
	var b Backup
	d := &decoder{memoryBudget: memoryBudget{left: budget}}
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
		return d.keep(&b.Unknown, f)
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
			return d.str(f, &m.URL)
		case 3:
			return d.str(f, &m.Title)
		case 4:
			return d.str(f, &m.Artist)
		case 5:
			return d.str(f, &m.Author)
		case 6:
			return d.str(f, &m.Description)
		case 7:
			var g string
			if err := d.charge(2 * int(unsafe.Sizeof(g))); err != nil {
				return err
			}
			if err := d.str(f, &g); err != nil {
				return err
			}
			m.Genres = append(m.Genres, g)
			return nil
		case 8:
			return f.int32(&m.Status)
		case 9:
			return d.str(f, &m.ThumbnailURL)
		case 13:
			return f.int64(&m.DateAdded)
		case 16:
			return message(d, f, &m.Chapters, d.chapter)
		case 17:
			return d.int64s(f, &m.Categories)
		case 100:
			return f.bool(&m.Favorite)
		case 104:
			return message(d, f, &m.History, d.history)
		case 111:
			return f.bool(&m.Initialized)
		case 9000:
			return mapEntry(d, f, &m.Meta)
		}
		return d.keep(&m.Unknown, f)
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
			return d.str(f, &c.URL)
		case 2:
			return d.str(f, &c.Name)
		case 3:
			return d.str(f, &c.Scanlator)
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
		return d.keep(&c.Unknown, f)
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
			return d.str(f, &c.Name)
		case 2:
			return f.int64(&c.Order)
		case 100:
			return f.int64(&c.Flags)
		case 9000:
			return mapEntry(d, f, &c.Meta)
		}
		if len(f.raw) > MaxCategoryResidueBytes-d.categoryResidueBytes {
			return ErrTooLarge
		}
		d.categoryResidueBytes += len(f.raw)
		return d.keep(&c.Unknown, f)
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
			return d.str(f, &h.URL)
		case 2:
			return f.int64(&h.LastRead)
		case 3:
			return f.int64(&h.ReadDuration)
		}
		return d.keep(&h.Unknown, f)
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
			return d.str(f, &s.Name)
		case 2:
			return f.int64(&s.SourceID)
		}
		return d.keep(&s.Unknown, f)
	})
	return s, err
}

func (s *Source) marshal() []byte {
	var e encoder
	e.optStr(1, s.Name)
	e.int64(2, s.SourceID)
	return append(e, s.Unknown...)
}
