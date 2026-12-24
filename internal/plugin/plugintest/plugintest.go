// Package plugintest builds and fakes plugins for Shiki's tests.
package plugintest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

type buildEntry struct {
	once sync.Once
	wasm []byte
	err  error
}

var (
	mu      sync.Mutex
	entries = map[string]*buildEntry{}

	cacheDirOnce sync.Once
	sharedCache  string
	cacheDirErr  error

	fictionDirOnce sync.Once
	fictionDirPath string
	fictionDirErr  error
)

// CacheDir returns a directory suitable for plugin.Config{CacheDir: ..., SharedCache: true}.
// On Unix it is shared across test binaries and repeated runs; on Windows it is
// per-process so concurrent test binaries do not contend on file renames.
func CacheDir(t testing.TB) string {
	t.Helper()
	cacheDirOnce.Do(func() {
		if runtime.GOOS == "windows" {
			sharedCache, cacheDirErr = os.MkdirTemp("", "shiki-plugintest-wazero-*")
			return
		}
		dir := filepath.Join(os.TempDir(), "shiki-plugintest-wazero")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			cacheDirErr = err
			return
		}
		sharedCache = dir
	})
	if cacheDirErr != nil {
		t.Fatalf("plugintest cache dir: %v", cacheDirErr)
	}
	return sharedCache
}

// Fiction returns the bundled test plugin (testdata/fiction) built with the
// given link-time variables of its main package: pluginID, version,
// sourceKey, mihonIDs (comma-separated), mangaPrefix, chapterPrefix, api.
func Fiction(t testing.TB, vars map[string]string) []byte {
	t.Helper()
	fictionDirOnce.Do(func() {
		_, file, _, ok := runtime.Caller(0)
		if ok && filepath.IsAbs(file) {
			cand := filepath.Join(filepath.Dir(file), "testdata", "fiction")
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				fictionDirPath = cand
				return
			}
		}
		// Fallback when tests are compiled with -trimpath.
		wd, err := os.Getwd()
		if err != nil {
			fictionDirErr = err
			return
		}
		for cur := wd; ; cur = filepath.Dir(cur) {
			cand := filepath.Join(cur, "internal", "plugin", "plugintest", "testdata", "fiction")
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				fictionDirPath = cand
				return
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				fictionDirErr = fmt.Errorf("could not locate testdata/fiction from %s", wd)
				return
			}
		}
	})
	if fictionDirErr != nil {
		t.Fatal(fictionDirErr)
	}
	return Build(t, fictionDirPath, vars)
}

// Build compiles the plugin main package in dir to a wasip1 module, with
// the module proxy off so tests never reach the network. Results are cached
// in memory and on disk by input content hash so separate test packages and
// repeated test runs reuse the built wasm.
func Build(t testing.TB, dir string, vars map[string]string) []byte {
	t.Helper()
	var ld []string
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		ld = append(ld, "-X main."+k+"="+vars[k])
	}
	ldStr := strings.Join(ld, " ")
	hash, hashErr := buildContentHash(dir, ldStr)
	key := dir + "\x00" + ldStr
	if hashErr == nil {
		key = hash
	}

	mu.Lock()
	e := entries[key]
	if e == nil {
		e = &buildEntry{}
		entries[key] = e
	}
	mu.Unlock()

	e.once.Do(func() {
		cacheFile := ""
		if hashErr == nil {
			wasmCacheDir := filepath.Join(os.TempDir(), "shiki-plugintest-wasm")
			if err := os.MkdirAll(wasmCacheDir, 0o700); err == nil {
				cacheFile = filepath.Join(wasmCacheDir, hash+".wasm")
				if b, err := os.ReadFile(cacheFile); err == nil && len(b) > 0 {
					e.wasm = b
					return
				}
			}
		}
		tmpDir, err := os.MkdirTemp("", "shiki-plugintest-build-*")
		if err != nil {
			e.err = err
			return
		}
		defer os.RemoveAll(tmpDir)
		out := filepath.Join(tmpDir, "plugin.wasm")
		goTool := "go"
		if root := runtime.GOROOT(); root != "" {
			goTool = filepath.Join(root, "bin", goTool)
			if runtime.GOOS == "windows" {
				goTool += ".exe"
			}
		}
		cmd := exec.Command(goTool, "build", "-buildmode=c-shared", "-trimpath", "-ldflags=-s "+ldStr, "-o", out, ".")
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0", "GOPROXY=off", "GOTOOLCHAIN=local", "GOFLAGS=-mod=mod", "GOWORK=off")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			e.err = fmt.Errorf("build plugin %s: %v\n%s", dir, err, stderr.String())
			return
		}
		b, err := os.ReadFile(out)
		if err != nil {
			e.err = err
			return
		}
		if cacheFile != "" {
			if f, err := os.CreateTemp(filepath.Dir(cacheFile), hash+".*.tmp"); err == nil {
				tmpName := f.Name()
				_, werr := f.Write(b)
				cerr := f.Close()
				if werr == nil && cerr == nil {
					if err := os.Rename(tmpName, cacheFile); err != nil {
						_ = os.Remove(tmpName)
					}
				} else {
					_ = os.Remove(tmpName)
				}
			}
		}
		e.wasm = b
	})
	if e.err != nil {
		t.Fatal(e.err)
	}
	return e.wasm
}

// buildContentHash fingerprints the toolchain, ldflags, plugin sources, and
// any local replace targets referenced by go.mod (such as Shiki's sdk).
func buildContentHash(dir, ldStr string) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "v1\x00%s\x00%s\x00", runtime.Version(), ldStr)
	if err := hashSourceTree(h, dir, "main"); err != nil {
		return "", err
	}
	goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", err
	}
	var replaceDirs []string
	for line := range strings.SplitSeq(string(goMod), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "replace ") {
			continue
		}
		_, rhs, ok := strings.Cut(line, "=>")
		if !ok {
			continue
		}
		target := strings.TrimSpace(rhs)
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		replaceDirs = append(replaceDirs, filepath.Clean(target))
	}
	slices.Sort(replaceDirs)
	for i, rd := range replaceDirs {
		if err := hashSourceTree(h, rd, fmt.Sprintf("replace-%d", i)); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}

func hashSourceTree(h interface{ Write([]byte) (int, error) }, root, tag string) error {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (strings.HasPrefix(name, ".") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, "_test.go") {
			return nil
		}
		if name == "go.mod" || name == "go.sum" || strings.HasSuffix(name, ".go") {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.Sort(files)
	for _, rel := range files {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s:%s:%d\x00", tag, filepath.ToSlash(rel), len(b))
		h.Write(b)
	}
	return nil
}

// StaticReply assembles a minimal valid WebAssembly module implementing the
// Shiki v1 plugin ABI whose shiki_call always returns reply unchanged.
// It compiles in sub-millisecond time even under the race detector.
func StaticReply(reply []byte) []byte {
	const (
		i32         = 0x7f
		i64         = 0x7e
		replyOffset = 16
	)
	allocOffset := (replyOffset + len(reply) + 7) &^ 7
	// Reserve at least 64 KiB of scratch space past allocOffset for host requests.
	minPages := uint32((allocOffset + 65536 + 65535) / 65536)

	section := func(id byte, items ...[]byte) []byte {
		body := appendUleb128(nil, uint64(len(items)))
		for _, it := range items {
			body = append(body, it...)
		}
		out := []byte{id}
		out = appendUleb128(out, uint64(len(body)))
		return append(out, body...)
	}
	str := func(s string) []byte {
		out := appendUleb128(nil, uint64(len(s)))
		return append(out, s...)
	}
	codeBody := func(expr ...byte) []byte {
		// 0 local declarations + instructions + end (0x0b).
		inner := append([]byte{0x00}, expr...)
		inner = append(inner, 0x0b)
		out := appendUleb128(nil, uint64(len(inner)))
		return append(out, inner...)
	}

	types := section(1,
		[]byte{0x60, 0, 1, i32},           // 0: () -> i32
		[]byte{0x60, 1, i32, 1, i32},      // 1: (i32) -> i32
		[]byte{0x60, 1, i32, 0},           // 2: (i32) -> ()
		[]byte{0x60, 2, i32, i32, 1, i64}, // 3: (i32, i32) -> i64
	)
	funcs := section(3, []byte{0}, []byte{1}, []byte{2}, []byte{3})
	memLimit := append([]byte{0x00}, appendUleb128(nil, uint64(minPages))...)
	memory := section(5, memLimit)
	exports := section(7,
		append(str("shiki_abi"), 0x00, 0),
		append(str("shiki_alloc"), 0x00, 1),
		append(str("shiki_free"), 0x00, 2),
		append(str("shiki_call"), 0x00, 3),
		append(str("memory"), 0x02, 0),
	)

	abiExpr := append([]byte{0x41}, appendSleb128(nil, 1)...)
	allocExpr := append([]byte{0x41}, appendSleb128(nil, int64(allocOffset))...)
	packed := int64(uint64(replyOffset)<<32 | uint64(len(reply)))
	callExpr := append([]byte{0x42}, appendSleb128(nil, packed)...)
	code := section(10,
		codeBody(abiExpr...),
		codeBody(allocExpr...),
		codeBody(),
		codeBody(callExpr...),
	)

	dataSeg := []byte{0x00, 0x41}
	dataSeg = appendSleb128(dataSeg, replyOffset)
	dataSeg = append(dataSeg, 0x0b)
	dataSeg = appendUleb128(dataSeg, uint64(len(reply)))
	dataSeg = append(dataSeg, reply...)
	data := section(11, dataSeg)

	m := append([]byte("\x00asm\x01\x00\x00\x00"), types...)
	m = append(m, funcs...)
	m = append(m, memory...)
	m = append(m, exports...)
	m = append(m, code...)
	m = append(m, data...)
	return m
}

// ManifestStub returns a minimal valid WebAssembly module whose shiki_call
// returns {"result":<manifestJSON>}.
func ManifestStub(manifestJSON string) []byte {
	return StaticReply([]byte(`{"result":` + manifestJSON + `}`))
}

// WithCustomSection appends a valid WebAssembly custom section to wasm,
// producing a distinct module digest without recompiling guest code.
func WithCustomSection(wasm []byte, name string, payload []byte) []byte {
	nameBytes := appendUleb128(nil, uint64(len(name)))
	nameBytes = append(nameBytes, name...)
	secLen := len(nameBytes) + len(payload)
	out := make([]byte, 0, len(wasm)+1+5+secLen)
	out = append(out, wasm...)
	out = append(out, 0x00)
	out = appendUleb128(out, uint64(secLen))
	out = append(out, nameBytes...)
	out = append(out, payload...)
	return out
}

func appendUleb128(dst []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func appendSleb128(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		done := (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0)
		if !done {
			b |= 0x80
		}
		dst = append(dst, b)
		if done {
			return dst
		}
	}
}

// Site serves h as every host a plugin contacts: the transport it returns
// sends all requests to one httptest server, whatever their URL's host.
func Site(t testing.TB, h http.Handler) http.RoundTripper {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return rewrite{srv: srv}
}

type rewrite struct{ srv *httptest.Server }

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme = "http"
	out.URL.Host = r.srv.Listener.Addr().String()
	out.Host = req.URL.Host
	resp, err := r.srv.Client().Transport.RoundTrip(out)
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}
