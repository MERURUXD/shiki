package mihon

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// raw builds wire bytes by hand, independent of this package's encoder, the
// way kotlinx.serialization would write them.
type raw []byte

func (r raw) str(n protowire.Number, s string) raw {
	r = protowire.AppendTag(r, n, protowire.BytesType)
	return protowire.AppendString(r, s)
}

func (r raw) varint(n protowire.Number, v uint64) raw {
	r = protowire.AppendTag(r, n, protowire.VarintType)
	return protowire.AppendVarint(r, v)
}

func (r raw) msg(n protowire.Number, m raw) raw {
	r = protowire.AppendTag(r, n, protowire.BytesType)
	return protowire.AppendBytes(r, m)
}

func (r raw) f32(n protowire.Number, v float32) raw {
	r = protowire.AppendTag(r, n, protowire.Fixed32Type)
	return protowire.AppendFixed32(r, math.Float32bits(v))
}

// decodeAll decodes a bare backup with room to spare.
func decodeAll(data []byte) (*Backup, error) { return Decode(bytes.NewReader(data), 1<<30) }

func entry(k, v string) raw { return raw(nil).str(1, k).str(2, v) }

var (
	// Fields this package does not model; they must survive a round trip.
	trackingField = raw(nil).msg(18, raw(nil).varint(1, 2).varint(2, 12345).str(5, "Fiction on a tracker"))
	memoField     = raw(nil).msg(112, raw("{}"))
	syTitleField  = raw(nil).str(800, "Custom title")
	chapterMemo   = raw(nil).msg(13, raw("{}"))
	categoryID    = raw(nil).varint(3, 42)
	prefsField    = raw(nil).msg(104, raw(nil).str(1, "pref_key").msg(2, raw(nil).str(1, "eu.kanade.tachiyomi.data.backup.models.BooleanPreferenceValue").msg(2, raw(nil).varint(1, 1))))
)

func fixture() []byte {
	packedCats := protowire.AppendVarint(protowire.AppendVarint(nil, 0), 2)
	chapter1 := raw(nil).str(1, "fiction/chapter/aaa").str(2, "第1话").varint(4, 1).
		varint(6, math.MaxUint64). // int32 -1, sign-extended as kotlinx writes it
		varint(8, 1700000000000).f32(9, 1).varint(10, 1).
		msg(9000, entry("sukimi.pageBookmarks.1", "3,7")).
		append(chapterMemo)
	chapter2 := raw(nil).str(1, "fiction/chapter/bbb").str(2, "第2话").str(3, "汉化组").varint(5, 1).varint(6, 12).f32(9, 2.5)
	manga := raw(nil).varint(1, 6696312508930833206).str(2, "/comic/fiction").str(3, "Fiction").
		str(5, "A. Author").str(7, "热血").str(7, "冒险").varint(8, 1).str(9, "https://img.invalid/c.jpg").
		varint(13, 1690000000000).
		msg(16, chapter1).msg(16, chapter2).
		msg(17, packedCats). // packed repeated
		append(trackingField).
		msg(104, raw(nil).str(1, "fiction/chapter/bbb").varint(2, 1700000005000).varint(3, 60000)).
		append(memoField).append(syTitleField).
		msg(9000, entry("sukimi.reader.mode", "webtoon"))
	// Second manga omits favorite (defaults to true) and sets it explicitly false on a third.
	notFavorite := raw(nil).varint(1, 524579092615598717).str(2, "12345").str(3, "Other").varint(100, 0)
	return raw(nil).
		msg(1, manga).
		msg(1, raw(nil).varint(1, 1).str(2, "/x").str(3, "Implicit favorite")).
		msg(1, notFavorite).
		msg(2, raw(nil).str(1, "Reading").append(categoryID)).
		msg(2, raw(nil).str(1, "Later").varint(2, 2).varint(100, 4)).
		msg(101, raw(nil).str(1, "拷贝漫画").varint(2, 6696312508930833206)).
		append(prefsField).
		msg(9000, entry("sukimi.later.1.7", "1700000000"))
}

func (r raw) append(b raw) raw { return append(r, b...) }

func TestDecodeFixture(t *testing.T) {
	b, err := decodeAll(fixture())
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Manga) != 3 || len(b.Categories) != 2 || len(b.Sources) != 1 {
		t.Fatalf("counts: %d manga, %d categories, %d sources", len(b.Manga), len(b.Categories), len(b.Sources))
	}
	m := b.Manga[0]
	if m.Source != 6696312508930833206 || m.URL != "/comic/fiction" || m.Author != "A. Author" ||
		!reflect.DeepEqual(m.Genres, []string{"热血", "冒险"}) || m.Status != 1 || m.DateAdded != 1690000000000 {
		t.Fatalf("manga = %+v", m)
	}
	if !reflect.DeepEqual(m.Categories, []int64{0, 2}) {
		t.Fatalf("packed categories = %v", m.Categories)
	}
	if !m.Favorite || !b.Manga[1].Favorite || b.Manga[2].Favorite {
		t.Fatalf("favorite flags = %v %v %v, want true true false", m.Favorite, b.Manga[1].Favorite, b.Manga[2].Favorite)
	}
	c1, c2 := m.Chapters[0], m.Chapters[1]
	if !c1.Read || c1.LastPageRead != -1 || c1.ChapterNumber != 1 || c1.Meta["sukimi.pageBookmarks.1"] != "3,7" {
		t.Fatalf("chapter 1 = %+v", c1)
	}
	if !c2.Bookmark || c2.Scanlator != "汉化组" || c2.ChapterNumber != 2.5 || c2.LastPageRead != 12 {
		t.Fatalf("chapter 2 = %+v", c2)
	}
	if len(m.History) != 1 || m.History[0].ReadDuration != 60000 {
		t.Fatalf("history = %+v", m.History)
	}
	if m.Meta["sukimi.reader.mode"] != "webtoon" || b.Meta["sukimi.later.1.7"] != "1700000000" {
		t.Fatalf("meta: manga %v, global %v", m.Meta, b.Meta)
	}
	if want := raw(nil).append(trackingField).append(memoField).append(syTitleField); !bytes.Equal(m.Unknown, want) {
		t.Fatalf("manga unknown bytes not kept verbatim")
	}
	if !bytes.Equal(c1.Unknown, chapterMemo) || !bytes.Equal(b.Categories[0].Unknown, categoryID) || !bytes.Equal(b.Unknown, prefsField) {
		t.Fatal("chapter, category or backup unknown bytes not kept verbatim")
	}
	if b.Categories[1].Order != 2 || b.Categories[1].Flags != 4 {
		t.Fatalf("category = %+v", b.Categories[1])
	}
}

func TestRoundTripIsLossless(t *testing.T) {
	first, err := decodeAll(fixture())
	if err != nil {
		t.Fatal(err)
	}
	second, err := decodeAll(first.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("round trip changed the backup:\n%+v\n%+v", first, second)
	}
}

func TestDecodeGzipAndBare(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(fixture())
	zw.Close()
	for name, in := range map[string][]byte{"gzip": gz.Bytes(), "bare": fixture()} {
		b, err := Decode(bytes.NewReader(in), 1<<20)
		if err != nil || len(b.Manga) != 3 {
			t.Fatalf("%s: %v", name, err)
		}
	}

	var out bytes.Buffer
	b, _ := decodeAll(fixture())
	if err := Encode(&out, b); err != nil {
		t.Fatal(err)
	}
	if again, err := Decode(&out, 1<<20); err != nil || !reflect.DeepEqual(again, b) {
		t.Fatalf("Encode/Decode round trip: %v", err)
	}
}

func TestDecodeEnforcesSizeLimit(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(make([]byte, 1<<20)) // compresses to about 1 KiB
	zw.Close()
	if _, err := Decode(&gz, 1<<16); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Decode = %v, want ErrTooLarge", err)
	}

	// A small limit still admits what fits it: reading takes the bytes
	// twice, and an unknown field keeps them once more.
	data := raw(nil).str(999, string(make([]byte, 10<<10)))
	for limit, ok := range map[int64]bool{int64(4 * len(data)): true, int64(2*len(data)) - 1: false} {
		if _, err := Decode(bytes.NewReader(data), limit); (err == nil) != ok {
			t.Errorf("%d bytes under a limit of %d: %v", len(data), limit, err)
		}
	}
}

// TestDecodeBoundsDecodedMemory feeds a million near-empty manga: 5 MiB on
// the wire, well inside the size limit, but hundreds of MiB once each is a
// struct. Decode must refuse it without building them all.
func TestDecodeBoundsDecodedMemory(t *testing.T) {
	one := raw(nil).msg(1, raw(nil).str(2, "a"))
	bomb := bytes.Repeat(one, 1<<20)
	const limit = 16 << 20
	if len(bomb) > limit {
		t.Fatalf("bomb of %d bytes exceeds the size limit itself", len(bomb))
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := Decode(bytes.NewReader(bomb), limit)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Decode = %v, want ErrTooLarge", err)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 8*limit {
		t.Fatalf("allocated %d MiB before refusing", alloc>>20)
	}

	// A packed run of one-byte category ids grows eightfold as []int64.
	packed := raw(nil).str(2, "a")
	packed = protowire.AppendTag(packed, 17, protowire.BytesType)
	packed = protowire.AppendBytes(packed, make([]byte, 4<<20))
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err = Decode(bytes.NewReader(raw(nil).msg(1, packed)), limit)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("packed ids: Decode = %v, want ErrTooLarge", err)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 4*limit {
		t.Fatalf("packed ids: allocated %d MiB before refusing", alloc>>20)
	}

	// The budget leaves room for an ordinary backup.
	if _, err := Decode(bytes.NewReader(bytes.Repeat(one, 1000)), limit); err != nil {
		t.Fatal(err)
	}
}

// TestDecodeCountsCopiedBytes: the limit covers the memory a decoded backup
// takes in all, its decompressed bytes and the chunks they were read in
// included, so a field copied out of them counts too.
func TestDecodeCountsCopiedBytes(t *testing.T) {
	big := string(make([]byte, 4<<20))
	for name, data := range map[string][]byte{
		"string":        raw(nil).msg(1, raw(nil).str(2, "a").str(3, big)),
		"unknown field": raw(nil).str(999, big),
	} {
		if _, err := Decode(bytes.NewReader(data), 6<<20); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: Decode = %v, want ErrTooLarge", name, err)
		}
		if _, err := Decode(bytes.NewReader(data), 14<<20); err != nil {
			t.Errorf("%s within the limit: %v", name, err)
		}
	}
}

func TestDecodeRejectsCorruptInput(t *testing.T) {
	data := fixture()
	for _, bad := range [][]byte{data[:len(data)-3], raw(nil).str(1, "x").append(raw{0xff})} {
		if _, err := decodeAll(bad); err == nil {
			t.Fatalf("Decode accepted corrupt input % x", bad[len(bad)-4:])
		}
	}
	if _, err := decodeAll(raw(nil).msg(1, raw(nil).varint(1, 1))); err == nil {
		t.Fatal("Decode accepted a manga without url")
	}
}

// TestDecodeStaysWithinLimit: at the smallest limit a backup decodes
// under, what it holds once decoded, and what reading it took, stay
// within that limit, for the shapes the estimates cost least well.
func TestDecodeStaysWithinLimit(t *testing.T) {
	var sparse raw // many categories with one empty meta entry each
	for i := range 20000 {
		sparse = sparse.msg(2, raw(nil).str(1, fmt.Sprint(i)).msg(9000, raw(nil).str(1, "")))
	}
	var bulk raw // few fields, many bytes
	for range 64 {
		bulk = bulk.str(999, string(make([]byte, 64<<10)))
	}
	for name, data := range map[string][]byte{"sparse maps": sparse, "bulk": bulk} {
		lo, hi := int64(len(data)), int64(64*len(data))
		for lo < hi {
			mid := (lo + hi) / 2
			if _, err := Decode(bytes.NewReader(data), mid); err != nil {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		var before, peak, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		b, err := Decode(bytes.NewReader(data), lo)
		if err != nil {
			t.Fatal(err)
		}

		runtime.ReadMemStats(&peak)
		runtime.GC()
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(b)
		if held := int64(after.HeapAlloc) - int64(before.HeapAlloc); held > lo {
			t.Errorf("%s: holds %d bytes decoded under a limit of %d", name, held, lo)
		}
		if took := int64(peak.TotalAlloc - before.TotalAlloc); took > 2*lo {
			t.Errorf("%s: allocated %d bytes under a limit of %d", name, took, lo)
		}
	}
}

// TestDecodeRejectsTruncatedGzip: a gzip stream cut short is an error, not
// a backup ending where the cut fell.
func TestDecodeRejectsTruncatedGzip(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(raw(nil).str(999, string(make([]byte, 100<<10))))
	zw.Close()
	for _, cut := range []int{1, 4, 8, 100} {
		if _, err := Decode(bytes.NewReader(gz.Bytes()[:gz.Len()-cut]), 64<<20); err == nil {
			t.Errorf("decoded a gzip stream missing its last %d bytes", cut)
		}
	}
}
