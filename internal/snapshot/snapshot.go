// Package snapshot makes and restores full server backups: the database
// and the installed plugin modules in one zip archive.
//
// An archive holds everything a server needs to come back as it was,
// including password hashes and secret source settings, so it is for
// admins only and written readable by its owner only. Login sessions are
// left out. The image cache, downloaded chapters and the setup token are
// not included: the first two can be fetched again, and a restored server
// forgets downloads whose files it does not find.
package snapshot

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/store"
)

// Format is the archive layout version written into every manifest.
const Format = 1

const (
	manifestName = "manifest.json"
	dbName       = "shiki.db"
	pluginsDir   = "plugins"
)

// Manifest describes an archive.
type Manifest struct {
	Format    int       `json:"format"`
	Shiki     string    `json:"shiki"`  // version of the Shiki that wrote it
	Schema    int       `json:"schema"` // database schema version
	CreatedAt time.Time `json:"createdAt"`
	Plugins   []string  `json:"plugins"` // module files
}

// Source is what an archive is made from.
type Source struct {
	DB *store.DB
	// PluginDir holds the installed plugin modules.
	PluginDir string
	Version   string
}

// Write makes an archive at dst, through a temporary file in the same
// directory so that dst is either complete or absent.
func Write(ctx context.Context, src Source, dst string) (Manifest, error) {
	dir := filepath.Dir(dst)
	tmp, err := os.MkdirTemp(dir, ".tmp-snapshot-*")
	if err != nil {
		return Manifest{}, err
	}
	defer os.RemoveAll(tmp)
	dbFile := filepath.Join(tmp, dbName)
	if err := src.DB.Snapshot(ctx, dbFile); err != nil {
		return Manifest{}, err
	}
	schema, err := store.FileSchemaVersion(ctx, dbFile)
	if err != nil {
		return Manifest{}, err
	}
	man := Manifest{Format: Format, Shiki: src.Version, Schema: schema, CreatedAt: time.Now().UTC(), Plugins: []string{}}
	if src.PluginDir != "" {
		entries, err := os.ReadDir(src.PluginDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return Manifest{}, err
		}
		for _, e := range entries {
			if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".wasm") {
				man.Plugins = append(man.Plugins, e.Name())
			}
		}
	}

	f, err := os.CreateTemp(dir, ".tmp-*.zip")
	if err != nil {
		return Manifest{}, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if err := f.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return Manifest{}, err
	}
	zw := zip.NewWriter(f)
	mb, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	if err := addBytes(zw, manifestName, mb); err != nil {
		return Manifest{}, err
	}
	if err := addFile(zw, dbName, dbFile); err != nil {
		return Manifest{}, err
	}
	for _, p := range man.Plugins {
		if err := addFile(zw, pluginsDir+"/"+p, filepath.Join(src.PluginDir, p)); err != nil {
			return Manifest{}, err
		}
	}
	if err := zw.Close(); err != nil {
		return Manifest{}, err
	}
	if err := f.Sync(); err != nil {
		return Manifest{}, err
	}
	if err := f.Close(); err != nil {
		return Manifest{}, err
	}
	if err := os.Rename(f.Name(), dst); err != nil {
		return Manifest{}, err
	}
	ok = true
	return man, nil
}

func addBytes(zw *zip.Writer, name string, b []byte) error {
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func addFile(zw *zip.Writer, name, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		return err
	}
	_, err = io.Copy(w, f)
	return err
}

// ErrNewer means an archive was made by a newer Shiki than this one.
var ErrNewer = errors.New("snapshot: archive is newer than this build")

// Restore puts the server in archive back at dataDir. The server must not
// be running. An existing dataDir is not overwritten but renamed aside;
// Restore returns where it went, or "" when there was none. The archive
// is checked, unpacked and closed before anything is moved, so it may lie
// in dataDir itself, as scheduled backups do; it then moves aside with
// the rest.
func Restore(ctx context.Context, archive, dataDir string) (aside string, err error) {
	dataDir = filepath.Clean(dataDir)
	parent := filepath.Dir(dataDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(parent, "."+filepath.Base(dataDir)+".restore-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(tmp)
		}
	}()
	if err := unpack(ctx, archive, tmp); err != nil {
		return "", err
	}
	if _, err := os.Stat(dataDir); err == nil {
		aside = fmt.Sprintf("%s.before-restore-%s", dataDir, time.Now().Format("20060102-150405"))
		if err := os.Rename(dataDir, aside); err != nil {
			return "", fmt.Errorf("snapshot: moving the old data directory aside (is the server still running?): %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(tmp, dataDir); err != nil {
		if aside != "" {
			err = errors.Join(err, os.Rename(aside, dataDir))
		}
		return "", err
	}
	return aside, nil
}

// unpack extracts archive into dir after checking its manifest, its file
// names and its schema.
func unpack(ctx context.Context, archive, dir string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	defer zr.Close()
	man, err := readManifest(zr)
	if err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(dir, pluginsDir), 0o700); err != nil {
		return err
	}
	want := map[string]bool{dbName: true}
	for _, p := range man.Plugins {
		if !safeName(p) || !strings.HasSuffix(p, ".wasm") {
			return fmt.Errorf("snapshot: bad plugin file name %q", p)
		}
		want[pluginsDir+"/"+p] = true
	}
	for _, f := range zr.File {
		if f.Name == manifestName {
			continue
		}
		if !want[f.Name] {
			return fmt.Errorf("snapshot: unexpected file %q in archive", f.Name)
		}
		delete(want, f.Name)
		if err := extract(f, filepath.Join(dir, filepath.FromSlash(f.Name))); err != nil {
			return err
		}
	}
	if len(want) > 0 {
		return fmt.Errorf("snapshot: archive is missing %d of its files", len(want))
	}
	v, err := store.FileSchemaVersion(ctx, filepath.Join(dir, dbName))
	if err != nil {
		return err
	}
	if v != man.Schema {
		return fmt.Errorf("snapshot: database is at schema %d, manifest says %d", v, man.Schema)
	}
	if v > store.SchemaVersion() {
		return fmt.Errorf("%w: schema %d, this build knows %d", ErrNewer, v, store.SchemaVersion())
	}
	return nil
}

func readManifest(zr *zip.ReadCloser) (Manifest, error) {
	var man Manifest
	for _, f := range zr.File {
		if f.Name != manifestName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return man, err
		}
		defer rc.Close()
		if err := json.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&man); err != nil {
			return man, fmt.Errorf("snapshot: bad manifest: %w", err)
		}
		if man.Format > Format {
			return man, fmt.Errorf("%w: archive format %d, this build reads %d", ErrNewer, man.Format, Format)
		}
		if man.Format != Format {
			return man, fmt.Errorf("snapshot: bad manifest: format %d", man.Format)
		}
		return man, nil
	}
	return man, errors.New("snapshot: not a Shiki server backup (no manifest)")
}

// safeName is a plain file name: no directories, nothing hidden.
func safeName(n string) bool {
	return n != "" && n == path.Base(n) && n == filepath.Base(n) && !strings.HasPrefix(n, ".") && !strings.ContainsAny(n, `\:`)
}

func extract(f *zip.File, dst string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rc); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
