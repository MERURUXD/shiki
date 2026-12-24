package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
)

func init() {
	// Wait until tests run so CacheDir is created lazily.
}

func useSharedPluginCache(t *testing.T) {
	t.Helper()
	cacheDir := plugintest.CacheDir(t)
	prev := pluginRuntimeConfig
	pluginRuntimeConfig = func() plugin.Config {
		return plugin.Config{CacheDir: cacheDir, SharedCache: true}
	}
	t.Cleanup(func() { pluginRuntimeConfig = prev })
}

func TestKeygenAndBuild(t *testing.T) {
	useSharedPluginCache(t)
	ctx := context.Background()
	dir := t.TempDir()
	key := filepath.Join(dir, "repo.key")
	var out bytes.Buffer
	if err := run(ctx, []string{"keygen", key}, &out); err != nil {
		t.Fatal(err)
	}
	pub, err := sources.ParsePublicKey(out.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"keygen", key}, &out); err == nil {
		t.Fatal("keygen overwrote a key")
	}
	mod := filepath.Join(dir, "fiction.wasm")
	if err := os.WriteFile(mod, plugintest.Fiction(t, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	dist := filepath.Join(dir, "dist")
	if err := run(ctx, []string{"build", "-key", key, "-name", "测试", "-out", dist, mod}, &out); err != nil {
		t.Fatal(err)
	}
	published, _ := os.ReadFile(filepath.Join(dist, "repo.pub"))
	if key, err := sources.ParsePublicKey(string(published)); err != nil || !key.Equal(pub) {
		t.Fatalf("repo.pub = %q, %v", published, err)
	}
	data, _ := os.ReadFile(filepath.Join(dist, "index.json"))
	sig, _ := os.ReadFile(filepath.Join(dist, "index.json.sig"))
	ix, err := sources.VerifyIndex(pub, data, sig)
	if err != nil || ix.Name != "测试" || len(ix.Plugins) != 1 || ix.Plugins[0].URL != "fiction-1.0.0.wasm" {
		t.Fatalf("index = %+v, %v", ix, err)
	}
	if _, err := os.Stat(filepath.Join(dist, "fiction-1.0.0.wasm")); err != nil {
		t.Fatal(err)
	}
	if ic := ix.Plugins[0].Icon; ic == nil || ic.URL != "fiction-1.0.0.png" {
		t.Fatalf("icon = %+v", ic)
	}
	if b, _ := os.ReadFile(filepath.Join(dist, "fiction-1.0.0.png")); !bytes.HasPrefix(b, []byte("\x89PNG")) {
		t.Fatalf("icon file %q", b)
	}
	if b, _ := os.ReadFile(key); !strings.HasPrefix(string(b), keyPrefix) {
		t.Fatal("key file format")
	}

	// When a later module fails, an existing signed index and its files
	// stay in place. A first build also leaves no half-built output directory.
	broken := filepath.Join(dir, "missing.wasm")
	for _, target := range []string{dist, filepath.Join(dir, "new-dist")} {
		err := run(ctx, []string{"build", "-key", key, "-name", "changed", "-out", target, mod, broken}, &out)
		if !os.IsNotExist(err) {
			t.Fatalf("build with missing file = %v", err)
		}
		if target != dist {
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("failed build left an output directory: %v", err)
			}
		}
	}
	if got, err := os.ReadFile(filepath.Join(dist, "index.json")); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("failed update changed index: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dist, "index.json.sig")); err != nil || !bytes.Equal(got, sig) {
		t.Fatalf("failed update changed signature: %v", err)
	}
}

func TestBuildUpdatesRepositoryUnderReadOnlyParent(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "parent")
	dist := filepath.Join(parent, "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o755) })
	if f, err := os.CreateTemp(parent, "probe-"); err == nil {
		f.Close()
		os.Remove(f.Name())
		t.Skip("directory mode does not prevent this user from writing to the parent")
	} else if !os.IsPermission(err) {
		t.Fatal(err)
	}
	key, mod := filepath.Join(dir, "repo.key"), filepath.Join(dir, "fiction.wasm")
	var stdout bytes.Buffer
	if err := keygen(key, &stdout); err != nil {
		t.Fatal(err)
	}
	pub, err := sources.ParsePublicKey(stdout.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mod, plugintest.ManifestStub(`{"abi":1,"id":"fiction","version":"1.0.0","sources":[{"key":"fiction","name":"Fiction","lang":"zh"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var last int64
	for _, name := range []string{"Fiction", "Updated"} {
		stdout.Reset()
		if err := build(t.Context(), key, name, dist, []string{mod}, &stdout); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), "public key: "+sources.FormatPublicKey(pub)+"\n") ||
			!strings.Contains(stdout.String(), "fingerprint: "+sources.Fingerprint(pub)+"\n") {
			t.Fatalf("build printed %q, without the public key", stdout.String())
		}
		published, err := os.ReadFile(filepath.Join(dist, "repo.pub"))
		if err != nil || string(published) != sources.FormatPublicKey(pub)+"\n" {
			t.Fatalf("repo.pub = %q, %v", published, err)
		}
		data, err := os.ReadFile(filepath.Join(dist, "index.json"))
		if err != nil {
			t.Fatal(err)
		}
		sig, err := os.ReadFile(filepath.Join(dist, "index.json.sig"))
		if err != nil {
			t.Fatal(err)
		}
		ix, err := sources.VerifyIndex(pub, data, sig)
		if err != nil || ix.Name != name || ix.Sequence <= last {
			t.Fatalf("signed index = %+v after sequence %d, %v", ix, last, err)
		}
		last = ix.Sequence
	}
}

// TestNextSequence: an index is signed with its build time, kept above the
// sequence of the index it replaces.
func TestNextSequence(t *testing.T) {
	dir := t.TempDir()
	at := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		previous string // "" for no index
		want     int64
	}{
		{"", 1_800_000_000},
		{`{"format":1,"plugins":[]}`, 1_800_000_000},
		{`{"format":1,"sequence":1700000000}`, 1_800_000_000},
		{`{"format":1,"sequence":1800000000}`, 1_800_000_001},
		{`{"format":1,"sequence":1900000000}`, 1_900_000_001},
		{`not json`, 1_800_000_000},
	} {
		os.Remove(filepath.Join(dir, "index.json"))
		if tc.previous != "" {
			if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(tc.previous), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := nextSequence(dir, at); err != nil || got != tc.want {
			t.Errorf("after %q: %d, %v, want %d", tc.previous, got, err, tc.want)
		}
	}
}

func TestBuildRejectsInvalidLang(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "repo.key")
	var out bytes.Buffer
	if err := run(t.Context(), []string{"keygen", key}, &out); err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(dir, "bad-lang.wasm")
	if err := os.WriteFile(mod, plugintest.ManifestStub(`{"abi":1,"id":"fiction","version":"1.0.0","sources":[{"key":"fiction","name":"Fiction","lang":"zh_CN"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dist := filepath.Join(dir, "dist")
	err := run(t.Context(), []string{"build", "-key", key, "-name", "测试", "-out", dist, mod}, &out)
	if err == nil || !strings.Contains(err.Error(), "invalid language") {
		t.Fatalf("build with invalid lang = %v, want invalid language error", err)
	}
	if _, statErr := os.Stat(dist); !os.IsNotExist(statErr) {
		t.Fatalf("failed build created output directory: %v", statErr)
	}
}
