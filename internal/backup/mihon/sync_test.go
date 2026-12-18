package mihon

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestSyncVersionWire(t *testing.T) {
	for _, tc := range []struct {
		kind              string
		version, modified protowire.Number
		uid               string
	}{{"manga", 109, 106, ""}, {"chapter", 12, 11, ""}, {"category", 601, 603, "-42"}} {
		t.Run(tc.kind, func(t *testing.T) {
			var raw encoder
			raw.str(9000, "fictional")
			raw.int64(tc.version, 3)
			raw.int64(tc.modified, 1700000000123)
			raw.int64(tc.version, 7)
			if tc.uid != "" {
				raw.int64(602, -42)
			}
			v, m, id := SyncVersion(raw, tc.kind)
			if v != 7 || m != 1700000000123 || id != tc.uid {
				t.Fatal(v, m, id)
			}
			got := SetSyncVersion(raw, tc.kind, v, m, "-42")
			fields := map[protowire.Number]int64{}
			if err := forEachField(got, func(f field) error {
				var n int64
				if err := f.int64(&n); err != nil {
					return err
				}
				fields[f.num] = n
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			want := map[protowire.Number]int64{tc.version: 7, tc.modified: m}
			if tc.uid != "" {
				want[602] = -42
			}
			if !reflect.DeepEqual(fields, want) {
				t.Fatal(fields)
			}
			if len(SetSyncVersion(raw, tc.kind, 0, 0, "")) != 0 {
				t.Fatal("stale fields")
			}
			if v, m, id := SyncVersion(nil, tc.kind); v != 0 || m != 0 || id != "" {
				t.Fatal(v, m, id)
			}
		})
	}
}

func TestSyncDeletionWire(t *testing.T) {
	var item, root encoder
	item.str(1, "category")
	item.str(2, "uid:42")
	item.int64(3, 123)
	root.bytes(11000, item)
	item.int64(4, 456)
	root.bytes(11000, item)
	root.bytes(11001, []byte("fictional"))
	b, err := DecodeSync(bytes.NewReader(root), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	want := []Deletion{{"category", "uid:42", 0}, {"category", "uid:42", 456}}
	if !reflect.DeepEqual(b.Deletions, want) || len(b.Unknown) != 0 {
		t.Fatal(b)
	}
	j, err := json.Marshal(b.Deletions[1])
	if err != nil || string(j) != `{"kind":"category","key":"uid:42","at":456}` {
		t.Fatal(string(j), err)
	}
	var out bytes.Buffer
	if err := EncodeSync(&out, b); err != nil {
		t.Fatal(err)
	}
	again, err := DecodeSync(&out, 1<<20)
	if err != nil || !reflect.DeepEqual(again, b) {
		t.Fatal(again, err)
	}
}

func TestSyncFiltersBothDirections(t *testing.T) {
	var private encoder
	private.str(104, "fictional-private")
	meta := map[string]string{"local": "fictional-private"}
	clean := Backup{
		Manga: []Manga{{Source: 5, URL: "/m", Title: "Example", Categories: []int64{0}, Unknown: SetSyncVersion(nil, "manga", 9, 12, ""),
			Chapters: []Chapter{{URL: "/c", LastPageRead: 6, Bookmark: true, Unknown: SetSyncVersion(nil, "chapter", 4, 5, "")}},
			History:  []History{{URL: "/c", LastRead: 123}}}},
		Categories: []Category{{Name: "Example", Unknown: SetSyncVersion(nil, "category", 8, 3, "42")}},
		Sources:    []Source{{SourceID: 5, Name: "Example"}},
	}
	b, err := Decode(bytes.NewReader(clean.Marshal()), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	b.Meta, b.Unknown = meta, private
	b.Sources[0].Unknown = private
	c := &b.Categories[0]
	c.Meta, c.Unknown = meta, append(c.Unknown, private...)
	m := &b.Manga[0]
	var tracking encoder
	tracking.str(18, "fictional-private")
	m.Meta, m.Unknown = meta, append(m.Unknown, tracking...)
	ch := &m.Chapters[0]
	ch.Meta, ch.Unknown = meta, append(ch.Unknown, private...)
	m.History[0].Unknown = private
	original := b.Marshal()
	decoded, err := DecodeSync(bytes.NewReader(original), 1<<20)
	if err != nil || !bytes.Equal(decoded.Marshal(), clean.Marshal()) {
		t.Fatal(decoded, err)
	}
	var out bytes.Buffer
	if err := EncodeSync(&out, &SyncBackup{Backup: *b}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, b.Marshal()) {
		t.Fatal("mutated input")
	}
	if !bytes.HasPrefix(out.Bytes(), []byte{0x1f, 0x8b}) {
		t.Fatal("missing gzip")
	}
	wire, err := Decode(&out, 1<<20)
	if err != nil || !bytes.Equal(wire.Marshal(), clean.Marshal()) {
		t.Fatal(wire, err)
	}
}

func TestSyncLimitsAndInvalidInput(t *testing.T) {
	var root encoder
	root.bytes(11000, nil)
	if _, err := DecodeSync(bytes.NewReader(bytes.Repeat(root, 100)), 6000); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	var category, invalid encoder
	category.str(602, "42")
	invalid.bytes(2, category)
	for _, raw := range [][]byte{invalid, {0x1f, 0x8b}, {0x80}} {
		if _, err := DecodeSync(bytes.NewReader(raw), 1<<20); err == nil {
			t.Fatal("accepted malformed input")
		}
	}
	var out bytes.Buffer
	if err := EncodeSync(&out, &SyncBackup{}); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSync(&out, 1<<20); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeSyncOmittedScalars(t *testing.T) {
	var chapter, manga, root encoder
	chapter.str(1, "/chapter")
	manga.str(2, "/manga")
	manga.bytes(16, chapter)
	root.bytes(1, manga)
	root.bytes(2, nil)
	root.bytes(101, nil)
	got, err := DecodeSync(bytes.NewReader(root), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	want := &SyncBackup{Backup: Backup{
		Manga:      []Manga{{URL: "/manga", Favorite: true, Chapters: []Chapter{{URL: "/chapter"}}}},
		Categories: []Category{{}},
		Sources:    []Source{{}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("omitted scalars: %+v", got)
	}
}
