package mihon

import (
	"bytes"
	"compress/gzip"
	"errors"
	"testing"
)

// fuzzLimit keeps one input's decoded size small enough to fuzz quickly
// while still reaching ErrTooLarge.
const fuzzLimit = 1 << 20

func FuzzDecode(f *testing.F) {
	f.Add(fixture())
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(fixture())
	zw.Close()
	f.Add(gz.Bytes())
	f.Add([]byte{})
	f.Add([]byte{0x1f, 0x8b})
	var empty bytes.Buffer
	gzip.NewWriter(&empty).Close()
	f.Add(empty.Bytes()) // an empty backup, which Marshal writes as no bytes
	f.Add([]byte(raw(nil).msg(1, raw(nil).str(2, "u").varint(8, 1<<63).f32(9, 0).msg(18, trackingField))))
	f.Add([]byte(raw(nil).msg(2, raw(nil).str(1, "c").append(categoryID))))
	f.Fuzz(func(t *testing.T, data []byte) {
		b, err := Decode(bytes.NewReader(data), fuzzLimit)
		if err != nil {
			if b != nil {
				t.Fatal("backup returned with an error")
			}
			return
		}
		// What decodes encodes again, and that decodes to the same backup.
		// Encode frames it as a backup file, which an empty backup needs.
		wire := b.Marshal()
		var file bytes.Buffer
		if err := Encode(&file, b); err != nil {
			t.Fatalf("encoding a decoded backup: %v", err)
		}
		again, err := Decode(&file, int64(len(wire))*64+fuzzLimit)
		if err != nil {
			t.Fatalf("re-decoding an encoded backup: %v", err)
		}
		if !bytes.Equal(again.Marshal(), wire) {
			t.Fatal("encoding is not stable across a round trip")
		}
		for _, m := range b.Manga {
			taken, rest, err := SplitTracking(m.Unknown, func(Tracking) bool { return true })
			if err != nil {
				t.Fatalf("manga unknown fields do not parse: %v", err)
			}
			out := rest
			for _, tr := range taken {
				out = AppendTracking(out, tr)
			}
			// Rejoining writes each entry's tag and length canonically, so
			// compare the entries and the other fields, not the bytes.
			again, rest2, err := SplitTracking(out, func(Tracking) bool { return true })
			if err != nil {
				t.Fatalf("rejoined tracking does not parse: %v", err)
			}
			if !bytes.Equal(rest2, rest) || len(again) != len(taken) {
				t.Fatalf("split and rejoined tracking has %d entries and %d other bytes, want %d and %d",
					len(again), len(rest2), len(taken), len(rest))
			}
			for i := range taken {
				if !bytes.Equal(again[i].Raw, taken[i].Raw) {
					t.Fatalf("tracking entry %d changed when rejoined", i)
				}
			}
		}
	})
}

func FuzzUnmarshalTracking(f *testing.F) {
	f.Add([]byte(raw(nil).varint(1, 2).varint(2, 12345).str(5, "Fiction on a tracker")))
	f.Add([]byte(raw(nil).varint(3, 1<<40).varint(100, 7).f32(6, 3.5).varint(12, 1).str(900, "x")))
	f.Fuzz(func(t *testing.T, data []byte) {
		tr, err := UnmarshalTracking(data)
		if err != nil {
			return
		}
		tr.Raw = nil
		again, err := UnmarshalTracking(tr.marshal())
		if err != nil {
			t.Fatalf("re-decoding an encoded entry: %v", err)
		}
		again.Raw = nil
		if !bytes.Equal(again.marshal(), tr.marshal()) {
			t.Fatal("encoding is not stable across a round trip")
		}
	})
}

func FuzzMergeResidue(f *testing.F) {
	f.Add([]byte(categoryID), []byte(categoryID), 64)
	f.Add([]byte(raw(nil).append(categoryID).append(syTitleField)), []byte(raw(nil).append(syTitleField).append(syTitleField)), 1<<10)
	f.Add([]byte{}, []byte(memoField), 0)
	f.Fuzz(func(t *testing.T, existing, incoming []byte, maxGrowth int) {
		merged, err := mergeResidue(existing, incoming, maxGrowth, "fuzz")
		if err != nil {
			if errors.Is(err, ErrTooLarge) && maxGrowth >= len(incoming) && !mayExceedScratch(existing, incoming) {
				t.Fatalf("growth of at most %d bytes refused: %v", len(incoming), err)
			}
			return
		}
		if !bytes.HasPrefix(merged, existing) {
			t.Fatal("merge does not keep the stored fields first")
		}
		if grown := len(merged) - len(existing); grown > max(maxGrowth, 0) || grown > len(incoming) {
			t.Fatalf("merge grew by %d bytes, limit %d, incoming %d", grown, maxGrowth, len(incoming))
		}
		// Merging the same fields again adds nothing. The merged blob can
		// be larger than either input, so the merge may now exceed its
		// scratch budget, which is a refusal and not a change.
		again, err := mergeResidue(merged, incoming, maxGrowth, "fuzz")
		if errors.Is(err, ErrTooLarge) && mayExceedScratch(merged, incoming) {
			return
		}
		if err != nil || !bytes.Equal(again, merged) {
			t.Fatalf("merge is not idempotent: err %v", err)
		}
	})
}

// mayExceedScratch reports whether indexing the smaller blob could exceed
// mergeResidue's 32 MiB scratch budget. Every field takes at least two
// bytes and is charged 128 bytes plus its length, so a blob of n bytes
// costs at most 65n.
func mayExceedScratch(a, b []byte) bool {
	return int64(min(len(a), len(b)))*65 > 32<<20
}
