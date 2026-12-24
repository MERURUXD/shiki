package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
)

func TestErrorFormatting(t *testing.T) {
	noPlugin := &Error{Code: "failed", Message: "sdk: no plugin registered"}
	if got, want := noPlugin.Error(), "plugin: sdk: no plugin registered"; got != want {
		t.Errorf("Error() with empty Plugin = %q, want %q", got, want)
	}
	withPlugin := &Error{Plugin: "fiction", Code: "failed", Message: "boom"}
	if got, want := withPlugin.Error(), "plugin fiction: boom"; got != want {
		t.Errorf("Error() with Plugin = %q, want %q", got, want)
	}
}

func newTestPluginForManifest(t *testing.T, rt *Runtime, wasm []byte) *Plugin {
	t.Helper()
	sum := sha256.Sum256(wasm)
	p := &Plugin{
		rt:       rt,
		wasm:     bytes.Clone(wasm),
		wasmSHA:  hex.EncodeToString(sum[:]),
		sem:      make(chan struct{}, rt.cfg.MaxInstances),
		lastUsed: time.Now(),
	}
	rt.mu.Lock()
	rt.plugins[p] = struct{}{}
	rt.mu.Unlock()
	t.Cleanup(p.Close)
	return p
}

func buildSDKManifestErrorModule(t *testing.T, dir, mode string) []byte {
	t.Helper()
	sdkDir, err := filepath.Abs(filepath.Join("..", "..", "sdk"))
	if err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module shiki.test/manifesterrpool\n\ngo 1.27.3\n\nrequire github.com/MERURUXD/shiki/sdk v0.0.0\n\nreplace github.com/MERURUXD/shiki/sdk => %s\n", filepath.ToSlash(sdkDir))
	mainGo := `package main

import (
	"errors"

	"github.com/MERURUXD/shiki/sdk"
)

var mode = "panic_info"

func init() {
	switch mode {
	case "bad_login":
		sdk.Register(sdk.Plugin{ID: "bad-login", Version: "1.0.0", Sources: []sdk.Source{badLoginSource{}}})
	case "panic_info":
		sdk.Register(sdk.Plugin{ID: "panic-info", Version: "1.0.0", Sources: []sdk.Source{panicInfoSource{}}})
	case "no_register":
	}
}

func main() {}

type stubSource struct{}

func (stubSource) Popular(*sdk.Env, int) (sdk.MangaPage, error)            { return sdk.MangaPage{}, errors.New("unused") }
func (stubSource) Latest(*sdk.Env, int) (sdk.MangaPage, error)             { return sdk.MangaPage{}, errors.New("unused") }
func (stubSource) Search(*sdk.Env, sdk.SearchQuery) (sdk.MangaPage, error) { return sdk.MangaPage{}, errors.New("unused") }
func (stubSource) Details(*sdk.Env, string) (sdk.Manga, error)             { return sdk.Manga{}, errors.New("unused") }
func (stubSource) Chapters(*sdk.Env, string) ([]sdk.Chapter, error)        { return nil, errors.New("unused") }
func (stubSource) Pages(*sdk.Env, string) ([]sdk.Page, error)              { return nil, errors.New("unused") }

type badLoginSource struct{ stubSource }

func (badLoginSource) Info() sdk.SourceInfo {
	return sdk.SourceInfo{
		Key:   "bad-login",
		Name:  "Bad Login",
		Lang:  "en",
		Hosts: []string{"api.fiction.test"},
		Login: []sdk.Field{{Key: "user", Type: sdk.FieldText, Name: "User"}},
	}
}

type panicInfoSource struct{ stubSource }

func (panicInfoSource) Info() sdk.SourceInfo { panic("boom") }
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o600); err != nil {
		t.Fatal(err)
	}
	return plugintest.Build(t, dir, map[string]string{"mode": mode})
}

func buildRawManifestModule(t *testing.T, dir, mode string) []byte {
	t.Helper()
	goMod := "module shiki.test/rawmanifestpool\n\ngo 1.27.3\n"
	mainGo := `package main

import "unsafe"

var mode = "empty"

var pinned = map[uint32][]byte{}

//go:wasmexport shiki_abi
func shikiABI() uint32 { return 1 }

//go:wasmexport shiki_alloc
func shikiAlloc(size uint32) uint32 {
	if size == 0 {
		size = 1
	}
	return pin(make([]byte, size))
}

//go:wasmexport shiki_free
func shikiFree(p uint32) { delete(pinned, p) }

//go:wasmexport shiki_call
func shikiCall(p, n uint32) uint64 {
	var out []byte
	switch mode {
	case "empty":
		out = []byte(` + "`" + `{"result":null,"error":null}` + "`" + `)
	case "malformed":
		out = []byte("{not-json")
	}
	return uint64(pin(out))<<32 | uint64(len(out))
}

func pin(b []byte) uint32 {
	p := uint32(uintptr(unsafe.Pointer(unsafe.SliceData(b))))
	pinned[p] = b
	return p
}

func main() {}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o600); err != nil {
		t.Fatal(err)
	}
	return plugintest.Build(t, dir, map[string]string{"mode": mode})
}

// TestReadManifestIsolatesUnhealthyInstances verifies that readManifest does
// not return an instance to p.idle when the manifest reply is malformed JSON,
// an SDK error (including panic), empty, or fails manifest validation, while
// returning healthy instances to p.idle on success.
func TestReadManifestIsolatesUnhealthyInstances(t *testing.T) {
	rt, err := NewRuntime(context.Background(), Config{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(context.Background()) })

	sdkDir := t.TempDir()
	rawDir := t.TempDir()

	unhealthyCases := []struct {
		name string
		wasm []byte
	}{
		{name: "bad_login", wasm: buildSDKManifestErrorModule(t, sdkDir, "bad_login")},
		{name: "panic_info", wasm: buildSDKManifestErrorModule(t, sdkDir, "panic_info")},
		{name: "no_register", wasm: buildSDKManifestErrorModule(t, sdkDir, "no_register")},
		{name: "empty_reply", wasm: buildRawManifestModule(t, rawDir, "empty")},
		{name: "malformed_json", wasm: buildRawManifestModule(t, rawDir, "malformed")},
		{name: "invalid_manifest", wasm: plugintest.Fiction(t, map[string]string{"pluginID": "BadID"})},
	}

	for _, tc := range unhealthyCases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPluginForManifest(t, rt, tc.wasm)
			if _, err := p.readManifest(context.Background()); err == nil {
				t.Fatal("readManifest succeeded, want error")
			}
			live, idle := PoolCounts(p)
			if live != 0 || idle != 0 {
				t.Fatalf("after failed readManifest: live=%d idle=%d, want 0, 0", live, idle)
			}
		})
	}

	t.Run("healthy_manifest_returns_to_idle", func(t *testing.T) {
		p := newTestPluginForManifest(t, rt, plugintest.Fiction(t, nil))
		if _, err := p.readManifest(context.Background()); err != nil {
			t.Fatalf("readManifest failed: %v", err)
		}
		live, idle := PoolCounts(p)
		if live != 1 || idle != 1 {
			t.Fatalf("after healthy readManifest: live=%d idle=%d, want 1, 1", live, idle)
		}
	})
}
