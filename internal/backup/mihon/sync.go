package mihon

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"slices"
	"strconv"

	"google.golang.org/protobuf/encoding/protowire"
)

type SyncBackup struct {
	Backup
	Deletions []Deletion
}

type Deletion struct {
	Kind string `json:"kind"`
	Key  string `json:"key"`
	At   int64  `json:"at"`
}

// SyncYomi v1.9.1 backup.proto. Only category has a UID.
type syncFields struct{ version, modified, uid protowire.Number }

func fieldsFor(kind string) syncFields {
	switch kind {
	case "manga":
		return syncFields{109, 106, 0}
	case "chapter":
		return syncFields{12, 11, 0}
	case "category":
		return syncFields{601, 603, 602}
	}
	return syncFields{}
}

// SetSyncVersion replaces all residue. Local backup fields can contain
// private data and must never be forwarded to a sync server.
func SetSyncVersion(_ []byte, kind string, version, modified int64, uid string) []byte {
	id, err := strconv.ParseInt(uid, 10, 64)
	if err != nil {
		id = 0
	}
	return fieldsFor(kind).encode(nil, version, modified, id)
}

func (s syncFields) encode(e encoder, version, modified, id int64) []byte {
	if s.version == 0 {
		return nil
	}
	e.optInt64(s.version, version)
	e.optInt64(s.modified, modified)
	if s.uid != 0 {
		e.optInt64(s.uid, id)
	}
	return e
}

func (s syncFields) decode(data []byte) (version, modified, id int64, err error) {
	err = forEachField(data, func(f field) error {
		switch f.num {
		case s.version:
			return f.int64(&version)
		case s.modified:
			return f.int64(&modified)
		case s.uid:
			return f.int64(&id)
		}
		return nil
	})
	return
}

// SyncVersion returns a nonzero category UID as signed decimal text.
func SyncVersion(unknown []byte, kind string) (version, modified int64, uid string) {
	version, modified, id, err := fieldsFor(kind).decode(unknown)
	if err != nil {
		return 0, 0, ""
	}
	if id != 0 {
		uid = strconv.FormatInt(id, 10)
	}
	return
}

// During decode the input is ours, so reuse the already budgeted buffer.
// Canonical singular varints never occupy more space than the originals.
func filterSyncFields(data []byte, kind string, reuse bool) ([]byte, error) {
	s := fieldsFor(kind)
	v, m, id, err := s.decode(data)
	if err != nil {
		return nil, err
	}
	if !reuse {
		data = nil
	}
	return s.encode(data[:0], v, m, id), nil
}

func syncManga(m Manga, reuse bool) (Manga, error) {
	var err error
	m.Meta = nil
	m.Unknown, err = filterSyncFields(m.Unknown, "manga", reuse)
	if err != nil {
		return Manga{}, err
	}
	if !reuse {
		m.Chapters = slices.Clone(m.Chapters)
		m.History = slices.Clone(m.History)
	}
	for i := range m.Chapters {
		c := &m.Chapters[i]
		c.Meta = nil
		c.Unknown, err = filterSyncFields(c.Unknown, "chapter", reuse)
		if err != nil {
			return Manga{}, err
		}
	}
	for i := range m.History {
		m.History[i].Unknown = nil
	}
	return m, nil
}

func syncCategory(c Category, reuse bool) (Category, error) {
	c.Meta = nil
	var err error
	c.Unknown, err = filterSyncFields(c.Unknown, "category", reuse)
	return c, err
}

const deletionField = 11000

func (d *decoder) deletion(data []byte) (Deletion, error) {
	var item Deletion
	err := forEachField(data, func(f field) error {
		switch f.num {
		case 1:
			return d.str(f, &item.Kind)
		case 2:
			return d.str(f, &item.Key)
		case 4:
			return f.int64(&item.At)
		}
		return nil // seq belongs to the server.
	})
	return item, err
}

// DecodeSync accepts gzip or a body already decompressed by HTTP. Empty
// protobuf is a valid empty delta. Tombstones share the backup's budget.
func DecodeSync(r io.Reader, limit int64) (*SyncBackup, error) {
	if limit <= 0 {
		return nil, ErrTooLarge
	}
	br := bufio.NewReader(r)
	magic, _ := br.Peek(2)
	r = br
	if bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		r = zr
	}
	data, spent, err := readAll(r, limit)
	if err != nil {
		return nil, err
	}
	d := &decoder{memoryBudget: memoryBudget{left: limit - spent}}
	var b SyncBackup
	err = forEachField(data, func(f field) error {
		switch f.num {
		case 1:
			return message(d, f, &b.Manga, d.manga)
		case 2:
			return message(d, f, &b.Categories, d.category)
		case 101:
			return message(d, f, &b.Sources, d.source)
		case deletionField:
			return message(d, f, &b.Deletions, d.deletion)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("mihon: sync: %w", err)
	}
	for i, m := range b.Manga {
		b.Manga[i], err = syncManga(m, true)
		if err != nil {
			return nil, err
		}
	}
	for i, c := range b.Categories {
		b.Categories[i], err = syncCategory(c, true)
		if err != nil {
			return nil, err
		}
	}
	for i := range b.Sources {
		b.Sources[i].Unknown = nil
	}
	return &b, nil
}

// EncodeSync writes one record at a time without changing the caller's backup.
func EncodeSync(w io.Writer, b *SyncBackup) error {
	zw := gzip.NewWriter(w)
	write := func(n protowire.Number, data []byte) error {
		var e encoder
		e.bytes(n, data)
		_, err := zw.Write(e)
		return err
	}
	for _, m := range b.Manga {
		clean, err := syncManga(m, false)
		if err != nil {
			return err
		}
		if err := write(1, clean.marshal()); err != nil {
			return err
		}
	}
	for _, c := range b.Categories {
		clean, err := syncCategory(c, false)
		if err != nil {
			return err
		}
		if err := write(2, clean.marshal()); err != nil {
			return err
		}
	}
	for _, s := range b.Sources {
		s.Unknown = nil
		if err := write(101, s.marshal()); err != nil {
			return err
		}
	}
	for _, item := range b.Deletions {
		var e encoder
		e.str(1, item.Kind)
		e.str(2, item.Key)
		e.optInt64(4, item.At)
		if err := write(deletionField, e); err != nil {
			return err
		}
	}
	return zw.Close()
}
