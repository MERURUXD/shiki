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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/datadir"
	"github.com/MERURUXD/shiki/internal/fsutil"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/store"
)

// Format is the archive layout version written into every manifest.
const Format = 1

const (
	manifestName = "manifest.json"
	dbName       = "shiki.db"
	pluginsDir   = "plugins"
)

const (
	maxManifestBytes = 1 << 20
	maxModuleBytes   = 64 << 20
	maxDatabaseBytes = 32 << 30
	maxArchiveBytes  = 64 << 30
)

// archiveBudget bounds uncompressed data on both backup and restore, so
// backups produced by this build meet the restore size limits.
type archiveBudget struct {
	remaining uint64
}

func (b *archiveBudget) reserve(name string, size uint64) error {
	limit := uint64(maxModuleBytes)
	switch name {
	case manifestName:
		limit = maxManifestBytes
	case dbName:
		limit = maxDatabaseBytes
	}
	if size > limit {
		return fmt.Errorf("snapshot: %s exceeds its %d-byte size limit", name, limit)
	}
	if size > b.remaining {
		return fmt.Errorf("snapshot: %s exceeds the remaining archive size limit", name)
	}
	b.remaining -= size
	return nil
}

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
	// PinPluginFiles holds existing module files until the snapshot has
	// copied them. An offline source with no plugin writer may omit it.
	PinPluginFiles func() (release func())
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
	man, err := stage(ctx, src, dbFile)
	if err != nil {
		return Manifest{}, err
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
	budget := archiveBudget{remaining: maxArchiveBytes}
	if err := budget.reserve(manifestName, uint64(len(mb))); err != nil {
		return Manifest{}, err
	}
	if err := addBytes(zw, manifestName, mb); err != nil {
		return Manifest{}, err
	}
	if err := addFile(ctx, zw, &budget, dbName, dbFile); err != nil {
		return Manifest{}, err
	}
	for _, p := range man.Plugins {
		if err := addFile(ctx, zw, &budget, pluginsDir+"/"+p, filepath.Join(tmp, p)); err != nil {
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
	return man, syncDir(dir)
}

// syncDir makes a rename into a directory durable. Tests replace it.
var syncDir = fsutil.SyncDir

func stage(ctx context.Context, src Source, dbFile string) (Manifest, error) {
	if src.PinPluginFiles != nil {
		release := src.PinPluginFiles()
		defer release()
	}
	if err := src.DB.Snapshot(ctx, dbFile); err != nil {
		return Manifest{}, err
	}
	meta, err := store.ReadSnapshotMetadata(ctx, dbFile)
	if err != nil {
		return Manifest{}, err
	}
	man := Manifest{Format: Format, Shiki: src.Version, Schema: meta.Schema, CreatedAt: time.Now().UTC(), Plugins: []string{}}
	var damaged DamagedPluginsError
	for _, p := range meta.Plugins {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		name, err := moduleFilename(p)
		if err != nil {
			return Manifest{}, err
		}
		if src.PluginDir == "" {
			return Manifest{}, fmt.Errorf("snapshot: no plugin directory for %s", name)
		}
		dst, err := os.OpenFile(filepath.Join(filepath.Dir(dbFile), name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return Manifest{}, err
		}
		err = checkModule(filepath.Join(src.PluginDir, name), p.SHA256, dst)
		closeErr := dst.Close()
		var bad *moduleError
		if errors.As(err, &bad) {
			// Go on, to name every plugin that needs repair at once.
			damaged.IDs = append(damaged.IDs, p.ID)
			damaged.Err = errors.Join(damaged.Err, err)
			continue
		}
		if err := errors.Join(err, closeErr); err != nil {
			return Manifest{}, err
		}
		man.Plugins = append(man.Plugins, name)
	}
	if len(damaged.IDs) > 0 {
		return Manifest{}, &damaged
	}
	return man, nil
}

// DamagedPluginsError means a backup was not made because module files of
// installed plugins are missing, unreadable or altered. Its message is fit
// for clients; Err has the details, which name files.
type DamagedPluginsError struct {
	IDs []string
	Err error
}

func (e *DamagedPluginsError) Error() string {
	return "no backup made: module files are missing or damaged for plugins " + strings.Join(e.IDs, ", ") +
		"; install the same versions again to repair them"
}

func (e *DamagedPluginsError) Unwrap() []error { return []error{model.ErrUnavailable, e.Err} }

// moduleError is a fault of the module file itself, as opposed to one of
// copying it elsewhere.
type moduleError struct{ err error }

func (e *moduleError) Error() string { return e.err.Error() }
func (e *moduleError) Unwrap() error { return e.err }

// moduleReader marks read errors as faults of the module file.
type moduleReader struct{ r io.Reader }

func (r moduleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		err = &moduleError{err}
	}
	return n, err
}

func moduleFilename(p store.PluginHash) (string, error) {
	hash, err := hex.DecodeString(p.SHA256)
	if !plugin.ValidID(p.ID) || err != nil || len(hash) != sha256.Size || strings.ToLower(p.SHA256) != p.SHA256 {
		return "", errors.New("snapshot: invalid plugin registration in database")
	}
	return plugin.ModuleFilename(p.ID, p.SHA256), nil
}

// checkModule copies a module to dst and checks its hash. It returns a
// *moduleError when the file itself is at fault.
func checkModule(file, expected string, dst io.Writer) error {
	info, err := os.Lstat(file)
	if err != nil {
		return &moduleError{fmt.Errorf("snapshot: finding registered plugin %s: %w", filepath.Base(file), err)}
	}
	if !info.Mode().IsRegular() {
		return &moduleError{fmt.Errorf("snapshot: registered plugin %s is not a regular file", filepath.Base(file))}
	}
	f, err := os.Open(file)
	if err != nil {
		return &moduleError{fmt.Errorf("snapshot: opening registered plugin %s: %w", filepath.Base(file), err)}
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(dst, hash), moduleReader{f}); err != nil {
		return fmt.Errorf("snapshot: reading plugin %s: %w", filepath.Base(file), err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != expected {
		return &moduleError{fmt.Errorf("snapshot: plugin %s does not match its registered SHA-256", filepath.Base(file))}
	}
	return nil
}

func addBytes(zw *zip.Writer, name string, b []byte) error {
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func addFile(ctx context.Context, zw *zip.Writer, budget *archiveBudget, name, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := budget.reserve(name, uint64(info.Size())); err != nil {
		return err
	}
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()})
	if err != nil {
		return err
	}
	_, err = io.Copy(w, ctxReader{ctx, f})
	return err
}

// ErrNewer means an archive was made by a newer Shiki than this one.
var ErrNewer = errors.New("snapshot: archive is newer than this build")

// Restore puts the server in archive back at dataDir while holding the same
// data directory lock as the server. An existing dataDir is renamed aside;
// Restore returns where it went, or "" when there was none. The archive
// is checked, unpacked and closed before anything is moved, so it may lie
// in dataDir itself, as scheduled backups do; it then moves aside with
// the rest.
func Restore(ctx context.Context, archive, dataDir string) (aside string, err error) {
	lock, err := datadir.Acquire(dataDir)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	dataDir = lock.Path()
	if _, err := os.Lstat(dataDir); err == nil {
		removeStaged(dataDir)
	}
	parent := filepath.Dir(dataDir)
	tmp, err := os.MkdirTemp(parent, "."+filepath.Base(dataDir)+stagedInfix+"*")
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
	if err := fsutil.WriteFileAtomic(filepath.Join(tmp, datadir.DownloadsRestoredFile), nil, 0o600); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return restoreDirectory(tmp, dataDir, os.Rename)
}

// Names beside the data directory: the previous one moved aside, and
// the archive unpacked before it takes its place.
const (
	asideInfix  = ".before-restore-"
	stagedInfix = ".restore-"
)

func restoreDirectory(tmp, dataDir string, rename func(string, string) error) (string, error) {
	var aside string
	if _, err := os.Stat(dataDir); err == nil {
		aside = dataDir + asideInfix + time.Now().Format("20060102-150405")
		if err := rename(dataDir, aside); err != nil {
			return "", fmt.Errorf("snapshot: moving the old data directory aside (is the server still running?): %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := rename(tmp, dataDir); err != nil {
		err = fmt.Errorf("snapshot: promoting the restored data directory: %w", err)
		if aside != "" {
			if rollbackErr := rename(aside, dataDir); rollbackErr != nil {
				err = errors.Join(err, fmt.Errorf("snapshot: restoring the previous data directory from %q: %w", aside, rollbackErr))
			}
		}
		return "", err
	}
	if err := syncDir(filepath.Dir(dataDir)); err != nil {
		return aside, fmt.Errorf("snapshot: restored, but syncing %q failed: %w", filepath.Dir(dataDir), err)
	}
	return aside, nil
}

// removeStaged removes archives that a restore of dataDir unpacked beside
// it but never put in its place: it was stopped while unpacking. Call it
// holding the data directory lock, with dataDir present.
func removeStaged(dataDir string) {
	parent, prefix := filepath.Dir(dataDir), "."+filepath.Base(dataDir)+stagedInfix
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, d := range entries {
		// os.MkdirTemp puts a decimal number in place of its "*", so
		// another data directory's staging cannot match.
		name := d.Name()
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok || !d.IsDir() {
			continue
		}
		if _, err := strconv.ParseUint(rest, 10, 64); err == nil {
			os.RemoveAll(filepath.Join(parent, name))
		}
	}
}

// InterruptedRestoreError means the data directory is missing while a
// restore's copy of the previous one lies beside it: a restore stopped
// between moving the old directory aside and putting the restored one in
// its place, or failed to put the old one back.
type InterruptedRestoreError struct {
	DataDir string
	Aside   string // the previous data directory
	Staged  string // the unpacked archive, if it is still there
}

func (e *InterruptedRestoreError) Error() string {
	// Paths stay unescaped so that Windows ones can be copied as shown.
	msg := fmt.Sprintf(`snapshot: data directory "%s" is missing and "%s" holds the data from before a restore; `+
		"move it back to keep that data, or run the restore again", e.DataDir, e.Aside)
	if e.Staged != "" {
		msg += fmt.Sprintf(` (the unpacked archive is in "%s")`, e.Staged)
	}
	return msg + "; to start with no data, create the empty directory"
}

// CheckInterrupted returns an *InterruptedRestoreError when dataDir is
// missing and a directory moved aside by Restore is next to it, so that a
// server does not mistake an interrupted restore for its first start and
// create an empty one. When dataDir is present, it removes what a restore
// stopped while unpacking left beside it. Call it holding the data
// directory lock.
func CheckInterrupted(dataDir string) error {
	if _, err := os.Lstat(dataDir); err == nil {
		removeStaged(dataDir)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent, base := filepath.Dir(dataDir), filepath.Base(dataDir)
	entries, err := os.ReadDir(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	e := &InterruptedRestoreError{DataDir: dataDir}
	// Entries come sorted and the suffix is a timestamp: the last is newest.
	for _, d := range entries {
		switch name := d.Name(); {
		case !d.IsDir():
		case strings.HasPrefix(name, base+asideInfix):
			e.Aside = filepath.Join(parent, name)
		case strings.HasPrefix(name, "."+base+stagedInfix):
			e.Staged = filepath.Join(parent, name)
		}
	}
	if e.Aside == "" {
		return nil
	}
	return e
}

// unpack extracts archive into dir after checking its manifest, its file
// names and its schema.
func unpack(ctx context.Context, archive, dir string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	defer zr.Close()
	budget := archiveBudget{remaining: maxArchiveBytes}
	man, err := readManifest(ctx, zr, &budget)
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
		if err := budget.reserve(f.Name, f.UncompressedSize64); err != nil {
			return err
		}
		if err := extract(ctx, f, filepath.Join(dir, filepath.FromSlash(f.Name))); err != nil {
			return err
		}
	}
	if len(want) > 0 {
		return fmt.Errorf("snapshot: archive is missing %d of its files", len(want))
	}
	meta, err := store.ReadSnapshotMetadata(ctx, filepath.Join(dir, dbName))
	if err != nil {
		return err
	}
	if meta.Schema != man.Schema {
		return fmt.Errorf("snapshot: database is at schema %d, manifest says %d", meta.Schema, man.Schema)
	}
	if meta.Schema > store.SchemaVersion() {
		return fmt.Errorf("%w: schema %d, this build knows %d", ErrNewer, meta.Schema, store.SchemaVersion())
	}
	for _, p := range meta.Plugins {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := moduleFilename(p)
		if err != nil {
			return err
		}
		if err := checkModule(filepath.Join(dir, pluginsDir, name), p.SHA256, io.Discard); err != nil {
			return err
		}
	}
	return nil
}

func readManifest(ctx context.Context, zr *zip.ReadCloser, budget *archiveBudget) (Manifest, error) {
	var man Manifest
	var member *zip.File
	for _, f := range zr.File {
		if f.Name != manifestName {
			continue
		}
		if member != nil {
			return man, errors.New("snapshot: duplicate manifest in archive")
		}
		member = f
	}
	if member == nil {
		return man, errors.New("snapshot: not a Shiki server backup (no manifest)")
	}
	if err := budget.reserve(member.Name, member.UncompressedSize64); err != nil {
		return man, err
	}
	var raw bytes.Buffer
	if err := copyMember(ctx, &raw, member); err != nil {
		return man, fmt.Errorf("snapshot: reading manifest: %w", err)
	}
	if err := json.Unmarshal(raw.Bytes(), &man); err != nil {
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

// safeName is a plain file name: no directories, nothing hidden, and no
// name that IsLocal rejects, such as a reserved device name on Windows.
func safeName(n string) bool {
	return filepath.IsLocal(n) && n == path.Base(n) && n == filepath.Base(n) && !strings.HasPrefix(n, ".") && !strings.ContainsAny(n, `\:`)
}

func extract(ctx context.Context, f *zip.File, dst string) error {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := copyMember(ctx, out, f); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// The caller has reserved the declared size. Read through EOF to verify
// the ZIP checksum, with a one-byte probe to detect excess data.
func copyMember(ctx context.Context, dst io.Writer, f *zip.File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	size := int64(f.UncompressedSize64)
	n, err := io.Copy(dst, io.LimitReader(ctxReader{ctx, rc}, size+1))
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("snapshot: %s does not match its declared size", f.Name)
	}
	return nil
}

// ctxReader stops a long copy, such as a large database, once ctx ends: a
// server that shuts down waits for the backup it is making.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
