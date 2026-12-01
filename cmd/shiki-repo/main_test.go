package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
)

func TestKeygenAndBuild(t *testing.T) {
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
}
