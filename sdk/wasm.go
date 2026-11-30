//go:build wasip1

package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"unsafe"
)

// Guest side of the ABI. Buffers handed to the host stay pinned in this map
// until the host frees them; Go's collector does not move objects, so a
// pinned slice's address stays valid.
var pinned = map[uint32][]byte{}

//go:wasmexport shiki_abi
func shikiABI() uint32 { return ABIVersion }

//go:wasmexport shiki_alloc
func shikiAlloc(size uint32) uint32 { return pin(make([]byte, max(size, 1))) }

//go:wasmexport shiki_free
func shikiFree(p uint32) { delete(pinned, p) }

//go:wasmexport shiki_call
func shikiCall(p, n uint32) uint64 {
	out := dispatch(context.Background(), registered, bytesAt(p, n), host{}, hostLogf)
	return uint64(pin(out))<<32 | uint64(len(out))
}

func pin(b []byte) uint32 {
	p := uint32(uintptr(unsafe.Pointer(unsafe.SliceData(b))))
	pinned[p] = b
	return p
}

// bytesAt returns n bytes of a buffer the host got from shiki_alloc. The
// host only ever passes such buffers, so an unknown pointer or an overlong
// length yields nothing rather than reading arbitrary memory.
func bytesAt(p, n uint32) []byte {
	b := pinned[p]
	if uint32(len(b)) < n {
		return nil
	}
	return b[:n]
}

//go:wasmimport shiki http
func hostHTTP(p, n uint32) uint64

//go:wasmimport shiki log
func hostLog(p, n uint32)

type hostReply struct {
	Response *Response `json:"response,omitempty"`
	Error    string    `json:"error,omitempty"`
}

type host struct{}

// Do hands the request to Shiki, which performs it synchronously; the host
// cancels the whole call when its deadline passes.
func (host) Do(_ context.Context, req *Request) (*Response, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	res := hostHTTP(uint32(uintptr(unsafe.Pointer(unsafe.SliceData(b)))), uint32(len(b)))
	runtime.KeepAlive(b)
	p, n := uint32(res>>32), uint32(res)
	defer shikiFree(p)
	var r hostReply
	if err := json.Unmarshal(bytesAt(p, n), &r); err != nil {
		return nil, err
	}
	if r.Error != "" {
		return nil, errors.New(r.Error)
	}
	if r.Response == nil {
		return nil, errors.New("sdk: empty host response")
	}
	return r.Response, nil
}

func hostLogf(msg string) {
	b := []byte(msg)
	if len(b) == 0 {
		return
	}
	hostLog(uint32(uintptr(unsafe.Pointer(unsafe.SliceData(b)))), uint32(len(b)))
	runtime.KeepAlive(b)
}
