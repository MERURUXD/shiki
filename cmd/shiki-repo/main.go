// Command shiki-repo builds signed Shiki plugin repositories.
//
//	shiki-repo keygen KEYFILE
//	shiki-repo build -key KEYFILE -name NAME -out DIR MODULE.wasm...
//
// keygen writes a new private key and prints its public key. build copies
// the modules and the icons they ship into DIR, writes a signed index.json
// listing exactly them and publishes the public key as repo.pub; serve DIR
// over HTTPS and give admins DIR's index.json URL. Admins who want to check
// what they trust also need the key's fingerprint, by another channel.
//
// Each index is signed with a sequence, the Unix time it was built at, or
// one more than the sequence of the index already in DIR if that is not
// lower: servers refuse an index older than one they have accepted.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/datadir"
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

func lockRepository(out string) (*datadir.Lock, string, error) {
	if _, err := os.Stat(out); errors.Is(err, os.ErrNotExist) {
		lock, err := datadir.Acquire(out)
		if err != nil {
			return nil, "", err
		}
		out = lock.Path()
		_, err = os.Stat(out)
		if errors.Is(err, os.ErrNotExist) {
			// Stage next to a new repository so the first publication can rename
			// the completed directory into place.
			return lock, filepath.Dir(out), nil
		}
		lock.Close()
		if err != nil {
			return nil, "", err
		}
	} else if err != nil {
		return nil, "", err
	}
	// Updating an existing repository only requires write access to it.
	lock, err := datadir.AcquireInPlace(out)
	if err != nil {
		return nil, "", err
	}
	return lock, lock.Path(), nil
}

// pluginRuntimeConfig constructs the plugin runtime config for build; tests
// override it to share a compilation cache.
var pluginRuntimeConfig = func() plugin.Config { return plugin.Config{} }

func build(ctx context.Context, keyPath, name, out string, modules []string, stdout io.Writer) error {
	key, err := readKey(keyPath)
	if err != nil {
		return err
	}
	lock, stageParent, err := lockRepository(out)
	if err != nil {
		return err
	}
	defer lock.Close()
	out = lock.Path()
	stage, err := os.MkdirTemp(stageParent, ".shiki-repo-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	rt, err := plugin.NewRuntime(ctx, pluginRuntimeConfig())
	if err != nil {
		return err
	}
	defer rt.Close(ctx)
	ix := sources.Index{Name: name}
	seen := map[string]bool{}
	var assets []sources.IndexFile
	var built strings.Builder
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
		if err := m.ValidateLangs(); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if seen[m.ID] {
			return fmt.Errorf("%s: plugin %s listed twice", path, m.ID)
		}
		seen[m.ID] = true
		file := m.ID + "-" + m.Version + ".wasm"
		if err := fsutil.WriteFileAtomic(filepath.Join(stage, file), wasm, 0o644); err != nil {
			return err
		}
		e := sources.IndexEntryFor(m, hexSum(wasm), int64(len(wasm)), file)
		assets = append(assets, sources.IndexFile{URL: file, SHA256: e.SHA256})
		if len(m.Icon) > 0 {
			icon := m.ID + "-" + m.Version + iconExt[plugin.IconType(m.Icon)]
			if err := fsutil.WriteFileAtomic(filepath.Join(stage, icon), m.Icon, 0o644); err != nil {
				return err
			}
			e.Icon = &sources.IndexFile{URL: icon, SHA256: hexSum(m.Icon)}
			assets = append(assets, *e.Icon)
		}
		ix.Plugins = append(ix.Plugins, e)
		fmt.Fprintf(&built, "%s %s (%d sources)\n", m.ID, m.Version, len(m.Sources))
	}
	if ix.Sequence, err = nextSequence(out, time.Now()); err != nil {
		return err
	}
	data, sig, err := sources.SignIndex(key, ix)
	if err != nil {
		return err
	}
	published := []byte(sources.FormatPublicKey(key.Public().(ed25519.PublicKey)) + "\n")
	if err := publishIndex(out, stage, assets, data, sig, published); err != nil {
		return err
	}
	fmt.Fprint(stdout, built.String())
	// For admins to check against, and keygen printed the key only once.
	pub := key.Public().(ed25519.PublicKey)
	fmt.Fprintln(stdout, "public key:", sources.FormatPublicKey(pub))
	fmt.Fprintln(stdout, "fingerprint:", sources.Fingerprint(pub))
	return nil
}

// nextSequence is the sequence of an index built at now into out: its Unix
// time, or one more than the sequence of the index out holds, so that it
// stays above it even if the clock went back or two builds share a second.
// An index out holds that does not parse was never accepted by a server.
func nextSequence(out string, now time.Time) (int64, error) {
	seq := now.Unix()
	b, err := os.ReadFile(filepath.Join(out, "index.json"))
	if errors.Is(err, os.ErrNotExist) {
		return seq, nil
	}
	if err != nil {
		return 0, err
	}
	var prev sources.Index
	if json.Unmarshal(b, &prev) == nil && prev.Sequence >= seq {
		seq = prev.Sequence + 1
	}
	return seq, nil
}

func publishIndex(out, stage string, assets []sources.IndexFile, data, sig, publicKey []byte) (err error) {
	// The key goes first, so that a new one is in place by the time an index
	// signed with it is.
	names := []string{sources.PublicKeyFile, "index.json.sig", "index.json"}
	replacements := [][]byte{publicKey, sig, data}
	if _, err := os.Stat(out); errors.Is(err, os.ErrNotExist) {
		for i, name := range names {
			if err := fsutil.WriteFileAtomic(filepath.Join(stage, name), replacements[i], 0o644); err != nil {
				return err
			}
		}
		if err := os.Chmod(stage, 0o755); err != nil {
			return err
		}
		return os.Rename(stage, out)
	} else if err != nil {
		return err
	}

	// Previously published module versions stay immutable, so the old
	// signed index remains valid until the new one is ready.
	var missing []string
	for _, asset := range assets {
		path := filepath.Join(out, asset.URL)
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			missing = append(missing, asset.URL)
			continue
		}
		if err != nil {
			return err
		}
		hash := sha256.New()
		_, err = io.Copy(hash, f)
		f.Close()
		if err != nil {
			return err
		}
		if hex.EncodeToString(hash.Sum(nil)) != asset.SHA256 {
			return fmt.Errorf("%s already exists with different content; publish a new plugin version", path)
		}
	}

	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = filepath.Join(out, name)
	}
	previous := make([][]byte, len(paths))
	for i, path := range paths {
		previous[i], err = os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	added, written := 0, 0
	defer func() {
		if err == nil {
			return
		}
		for i := written - 1; i >= 0; i-- {
			if previous[i] != nil {
				err = errors.Join(err, fsutil.WriteFileAtomic(paths[i], previous[i], 0o644))
			} else if e := os.Remove(paths[i]); e != nil && !errors.Is(e, os.ErrNotExist) {
				err = errors.Join(err, e)
			}
		}
		for _, name := range missing[:added] {
			err = errors.Join(err, os.Remove(filepath.Join(out, name)))
		}
	}()
	for _, name := range missing {
		if err := os.Rename(filepath.Join(stage, name), filepath.Join(out, name)); err != nil {
			return err
		}
		added++
	}
	for i, path := range paths {
		written++ // A parent-directory sync can fail after the file was replaced.
		if err := fsutil.WriteFileAtomic(path, replacements[i], 0o644); err != nil {
			return err
		}
	}
	return nil
}
