package mihon

import (
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
)

// mangaTracking is the field of Manga holding its tracker entries. They are
// left in Manga.Unknown by Unmarshal; SplitTracking and AppendTracking take
// them out and put them back.
const mangaTracking = 18

// Tracking is a manga's entry on a tracker (Mihon's BackupTracking).
type Tracking struct {
	SyncID          int32 // Mihon's tracker id
	LibraryID       int64
	MediaID         int64 // the entry's id on the tracker
	URL             string
	Title           string
	LastChapterRead float32
	TotalChapters   int32
	Score           float32 // on the tracker's own scale, as Mihon keeps it
	Status          int32
	StartedAt       int64 // unix ms, 0 when unset
	FinishedAt      int64
	Private         bool
	Unknown         []byte

	// Raw, when set, is the entry as it was read. AppendTracking writes it
	// instead of the fields above, so an untouched entry goes back byte for
	// byte.
	Raw []byte
}

// UnmarshalTracking decodes one entry.
func UnmarshalTracking(data []byte) (Tracking, error) {
	t := Tracking{Raw: data}
	var mediaIDInt int32
	err := forEachField(data, func(f field) error {
		switch f.num {
		case 1:
			return f.int32(&t.SyncID)
		case 2:
			return f.int64(&t.LibraryID)
		case 3:
			return f.int32(&mediaIDInt)
		case 4:
			return f.str(&t.URL)
		case 5:
			return f.str(&t.Title)
		case 6:
			return f.float32(&t.LastChapterRead)
		case 7:
			return f.int32(&t.TotalChapters)
		case 8:
			return f.float32(&t.Score)
		case 9:
			return f.int32(&t.Status)
		case 10:
			return f.int64(&t.StartedAt)
		case 11:
			return f.int64(&t.FinishedAt)
		case 12:
			return f.bool(&t.Private)
		case 100:
			return f.int64(&t.MediaID)
		}
		t.Unknown = append(t.Unknown, f.raw...)
		return nil
	})
	// The deprecated 32-bit id wins when set, as in Mihon's restore.
	if mediaIDInt != 0 {
		t.MediaID = int64(mediaIDInt)
	}
	return t, err
}

// marshal encodes the fields the way current Mihon writes them: the media
// id only in field 100, and defaults left out.
func (t *Tracking) marshal() []byte {
	var e encoder
	e.int64(1, int64(t.SyncID))
	e.int64(2, t.LibraryID)
	e.optStr(4, t.URL)
	e.optStr(5, t.Title)
	if t.LastChapterRead != 0 {
		e.float32(6, t.LastChapterRead)
	}
	e.optInt64(7, int64(t.TotalChapters))
	if t.Score != 0 {
		e.float32(8, t.Score)
	}
	e.optInt64(9, int64(t.Status))
	e.optInt64(10, t.StartedAt)
	e.optInt64(11, t.FinishedAt)
	if t.Private {
		e.bool(12, true)
	}
	e.optInt64(100, t.MediaID)
	return append(e, t.Unknown...)
}

// SplitTracking takes the tracker entries that take accepts out of a
// manga's unknown fields. Everything else, entries that do not decode
// included, stays in rest in its original order.
func SplitTracking(unknown []byte, take func(Tracking) bool) (taken []Tracking, rest []byte, err error) {
	err = forEachField(unknown, func(f field) error {
		if f.num == mangaTracking && f.typ == protowire.BytesType {
			if t, err := UnmarshalTracking(f.b); err == nil && take(t) {
				taken = append(taken, t)
				return nil
			}
		}
		rest = append(rest, f.raw...)
		return nil
	})
	if err != nil {
		return nil, unknown, fmt.Errorf("mihon: manga fields: %w", err)
	}
	return taken, rest, nil
}

// AppendTracking appends t to a manga's unknown fields.
func AppendTracking(unknown []byte, t Tracking) []byte {
	e := encoder(unknown)
	if t.Raw != nil {
		e.bytes(mangaTracking, t.Raw)
	} else {
		e.bytes(mangaTracking, t.marshal())
	}
	return e
}
