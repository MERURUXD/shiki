package main

import (
	"encoding/json"
	"unsafe"
)

//go:wasmimport shiki http
func rawHTTP(p, n uint32) uint64

// rawRequest hands the host a request buffer of its choosing, as a hostile
// plugin might, and returns the error the host answers with.
func rawRequest(p, n uint32) string {
	res := rawHTTP(p, n)
	b := unsafe.Slice((*byte)(unsafe.Pointer(uintptr(res>>32))), uint32(res))
	var r struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return "undecodable reply: " + err.Error()
	}
	return r.Error
}
