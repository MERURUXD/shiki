package mihon

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
)

// field is one decoded protobuf field. raw is the whole field, tag included,
// so unmodelled fields can be kept byte for byte.
type field struct {
	num protowire.Number
	typ protowire.Type
	u   uint64
	b   []byte
	raw []byte
}

func forEachField(b []byte, fn func(field) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		m := protowire.ConsumeFieldValue(num, typ, b[n:])
		if m < 0 {
			return fmt.Errorf("field %d: %w", num, protowire.ParseError(m))
		}
		f := field{num: num, typ: typ, raw: b[:n+m]}
		v := b[n : n+m]
		switch typ {
		case protowire.VarintType:
			f.u, _ = protowire.ConsumeVarint(v)
		case protowire.Fixed32Type:
			x, _ := protowire.ConsumeFixed32(v)
			f.u = uint64(x)
		case protowire.Fixed64Type:
			f.u, _ = protowire.ConsumeFixed64(v)
		case protowire.BytesType:
			f.b, _ = protowire.ConsumeBytes(v)
		}
		if err := fn(f); err != nil {
			return err
		}
		b = b[n+m:]
	}
	return nil
}

func (f field) want(t protowire.Type) error {
	if f.typ != t {
		return fmt.Errorf("field %d: wire type %d, want %d", f.num, f.typ, t)
	}
	return nil
}

func (f field) str(dst *string) error {
	if err := f.want(protowire.BytesType); err != nil {
		return err
	}
	*dst = string(f.b)
	return nil
}

// int64 accepts int32 and int64 encodings alike: kotlinx writes negative
// int32 values sign-extended, so the varint decodes to the same int64.
func (f field) int64(dst *int64) error {
	if err := f.want(protowire.VarintType); err != nil {
		return err
	}
	*dst = int64(f.u)
	return nil
}

func (f field) int32(dst *int32) error {
	var v int64
	err := f.int64(&v)
	*dst = int32(v)
	return err
}

func (f field) bool(dst *bool) error {
	if err := f.want(protowire.VarintType); err != nil {
		return err
	}
	*dst = f.u != 0
	return nil
}

func (f field) float32(dst *float32) error {
	if err := f.want(protowire.Fixed32Type); err != nil {
		return err
	}
	*dst = math.Float32frombits(uint32(f.u))
	return nil
}

// int64s appends a repeated integer field in packed or unpacked form,
// charging d for each value before it is stored: a packed run of one-byte
// values grows eightfold.
func (d *decoder) int64s(f field, dst *[]int64) error {
	const cost = 2 * 8 // twice the value, for slice growth
	switch f.typ {
	case protowire.VarintType:
		if err := d.charge(cost); err != nil {
			return err
		}
		*dst = append(*dst, int64(f.u))
		return nil
	case protowire.BytesType:
		b := f.b
		for len(b) > 0 {
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return fmt.Errorf("field %d: %w", f.num, protowire.ParseError(n))
			}
			if err := d.charge(cost); err != nil {
				return err
			}
			*dst = append(*dst, int64(v))
			b = b[n:]
		}
		return nil
	}
	return fmt.Errorf("field %d: wire type %d for repeated integer", f.num, f.typ)
}

type memoryBudget struct{ left int64 }

func (b *memoryBudget) charge(n int) error {
	b.left -= int64(n)
	if b.left < 0 {
		return ErrTooLarge
	}
	return nil
}

// Everything the decoder copies out of the wire bytes is charged before the copy.
type decoder struct {
	memoryBudget
	categoryResidueBytes int
}

func (d *decoder) str(f field, dst *string) error {
	if err := d.charge(len(f.b)); err != nil {
		return err
	}
	return f.str(dst)
}

// keep appends f's raw bytes to dst, growing it by doubling and charging
// each new array in full: the arrays it outgrows stay live until a GC.
func (d *decoder) keep(dst *[]byte, f field) error {
	if n := len(*dst) + len(f.raw); n > cap(*dst) {
		c := max(2*cap(*dst), n)
		if err := d.charge(c); err != nil {
			return err
		}
		*dst = append(make([]byte, 0, c), *dst...)
	}
	*dst = append(*dst, f.raw...)
	return nil
}

// mapEntryCost approximates one map<string,string> entry: two string
// headers plus the map's per-entry overhead. mapCost is a new map: its
// header and first group of slots, which a map of one entry takes whole.
const (
	mapEntryCost = 80
	mapCost      = 352
)

// message decodes an embedded message and appends it to dst. Each element
// is charged twice its size, since append grows slices by doubling.
func message[T any](d *decoder, f field, dst *[]T, decode func([]byte) (T, error)) error {
	if err := f.want(protowire.BytesType); err != nil {
		return err
	}
	var zero T
	if err := d.charge(2 * int(unsafe.Sizeof(zero))); err != nil {
		return err
	}
	v, err := decode(f.b)
	if errors.Is(err, ErrTooLarge) {
		return err
	}
	if err != nil {
		return fmt.Errorf("field %d: %w", f.num, err)
	}
	*dst = append(*dst, v)
	return nil
}

// mapEntry decodes one entry of a map<string,string>.
func mapEntry(d *decoder, f field, dst *map[string]string) error {
	if err := f.want(protowire.BytesType); err != nil {
		return err
	}
	if err := d.charge(mapEntryCost); err != nil {
		return err
	}
	var k, v string
	err := forEachField(f.b, func(e field) error {
		switch e.num {
		case 1:
			return d.str(e, &k)
		case 2:
			return d.str(e, &v)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("field %d: %w", f.num, err)
	}
	if *dst == nil {
		if err := d.charge(mapCost); err != nil {
			return err
		}
		*dst = map[string]string{}
	}
	(*dst)[k] = v
	return nil
}

type encoder []byte

func (e *encoder) tag(n protowire.Number, t protowire.Type) { *e = protowire.AppendTag(*e, n, t) }

func (e *encoder) str(n protowire.Number, s string) {
	e.tag(n, protowire.BytesType)
	*e = protowire.AppendString(*e, s)
}

// optStr writes s only when non-empty, for Kotlin fields that are nullable
// or default to "".
func (e *encoder) optStr(n protowire.Number, s string) {
	if s != "" {
		e.str(n, s)
	}
}

func (e *encoder) int64(n protowire.Number, v int64) {
	e.tag(n, protowire.VarintType)
	*e = protowire.AppendVarint(*e, uint64(v))
}

func (e *encoder) optInt64(n protowire.Number, v int64) {
	if v != 0 {
		e.int64(n, v)
	}
}

func (e *encoder) bool(n protowire.Number, v bool) {
	e.tag(n, protowire.VarintType)
	*e = protowire.AppendVarint(*e, protowire.EncodeBool(v))
}

func (e *encoder) float32(n protowire.Number, v float32) {
	e.tag(n, protowire.Fixed32Type)
	*e = protowire.AppendFixed32(*e, math.Float32bits(v))
}

func (e *encoder) bytes(n protowire.Number, b []byte) {
	e.tag(n, protowire.BytesType)
	*e = protowire.AppendBytes(*e, b)
}

func (e *encoder) stringMap(n protowire.Number, m map[string]string) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		var entry encoder
		entry.str(1, k)
		entry.str(2, m[k])
		e.bytes(n, entry)
	}
}
