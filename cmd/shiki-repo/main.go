// Command shiki-repo builds signed Shiki plugin repositories.
//
//	shiki-repo keygen KEYFILE
//	shiki-repo build -key KEYFILE -name NAME -out DIR MODULE.wasm...
//
// keygen writes a new private key and prints the public key admins add the
// repository with. build copies the modules and the icons they ship into
// DIR and writes a signed index.json listing exactly them; serve DIR over
// HTTPS and give admins DIR's index.json URL.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/MERURUXD/shiki/internal/fsutil"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/sources"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "shiki-repo:", err)
		os.Exit(1)
	}
}

const usage = "usage: shiki-repo keygen KEYFILE | shiki-repo build -key KEYFILE -name NAME -out DIR MODULE.wasm..."

func run(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "keygen":
		if len(args) != 2 {
			return errors.New(usage)
		}
		return keygen(args[1], stdout)
	case "build":
		fs := flag.NewFlagSet("build", flag.ContinueOnError)
		key := fs.String("key", "", "private key file")
		name := fs.String("name", "", "repository name")
		out := fs.String("out", "", "output directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *key == "" || *out == "" || fs.NArg() == 0 {
			return errors.New(usage)
		}
		return build(ctx, *key, *name, *out, fs.Args(), stdout)
	}
	return errors.New(usage)
}

const keyPrefix = "ed25519-private:"

func keygen(path string, stdout io.Writer) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s exists; refusing to overwrite a key", path)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(path, []byte(keyPrefix+base64.StdEncoding.EncodeToString(priv)+"\n"), 0o600); err != nil {
		return err
	}
	fmt.Fprintln(stdout, sources.FormatPublicKey(pub))
	return nil
}

func readKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(string(b)), keyPrefix))
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("%s is not a shiki-repo key", path)
	}
	return ed25519.PrivateKey(raw), nil
}

// iconExt names icon files by the types plugin.IconType accepts.
var iconExt = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp"}

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func build(ctx context.Context, keyPath, name, out string, modules []string, stdout io.Writer) error {
	key, err := readKey(keyPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	rt, err := plugin.NewRuntime(ctx, plugin.Config{})
	if err != nil {
		return err
	}
	defer rt.Close(ctx)
	ix := sources.Index{Name: name}
	seen := map[string]bool{}
	for _, path := range modules {
		wasm, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		p, err := rt.Load(ctx, wasm)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		m := p.Manifest()
		p.Close()
		if seen[m.ID] {
			return fmt.Errorf("%s: plugin %s listed twice", path, m.ID)
		}
		seen[m.ID] = true
		file := m.ID + "-" + m.Version + ".wasm"
		if err := fsutil.WriteFileAtomic(filepath.Join(out, file), wasm, 0o644); err != nil {
			return err
		}
		e := sources.IndexEntryFor(m, hexSum(wasm), int64(len(wasm)), file)
		if len(m.Icon) > 0 {
			icon := m.ID + "-" + m.Version + iconExt[plugin.IconType(m.Icon)]
			if err := fsutil.WriteFileAtomic(filepath.Join(out, icon), m.Icon, 0o644); err != nil {
				return err
			}
			e.Icon = &sources.IndexFile{URL: icon, SHA256: hexSum(m.Icon)}
		}
		ix.Plugins = append(ix.Plugins, e)
		fmt.Fprintf(stdout, "%s %s (%d sources)\n", m.ID, m.Version, len(m.Sources))
	}
	data, sig, err := sources.SignIndex(key, ix)
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(out, "index.json"), data, 0o644); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(out, "index.json.sig"), sig, 0o644)
}
