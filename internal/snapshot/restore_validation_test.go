package snapshot

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

func TestRestoreDirectoryRollsBackFailedPromotion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target, stage := filepath.Join(dir, "data"), filepath.Join(dir, "stage")
	for _, path := range []string{target, stage} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(target, "old-data")
	if err := os.WriteFile(marker, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := errors.New("promotion blocked")
	_, err := restoreDirectory(stage, target, func(from, to string) error {
		if from == stage {
			return blocked
		}
		return os.Rename(from, to)
	})
	if !errors.Is(err, blocked) {
		t.Fatalf("restore error = %v", err)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "original" {
		t.Fatalf("previous data was not restored: %q, %v", got, err)
	}
}

func openValidationDB(t *testing.T, _ context.Context, dbPath string) *store.DB {
	t.Helper()
	return storetest.OpenAt(t, dbPath)
}

func insertOrphanedLibraryEntry(t *testing.T, ctx context.Context, db *store.DB, dbPath string) {
	t.Helper()
	admin, err := db.CreateFirstAdmin(ctx, "fiction", "fictional-hash")
	if err != nil {
		t.Fatal(err)
	}

	// An offline editor can leave orphaned rows if foreign keys are disabled.
	file := url.URL{Path: filepath.ToSlash(dbPath)}
	raw, err := sql.Open("sqlite", "file:"+file.EscapedPath()+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx, "INSERT INTO library_entry VALUES (?, 99, 0)", admin.ID); err != nil {
		t.Fatal(err)
	}
	var check string
	if err := raw.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&check); err != nil || check != "ok" {
		t.Fatalf("fixture quick_check = %q, %v", check, err)
	}
}

func TestWriteRejectsOrphanedLibraryEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fiction#library.db")
	db := openValidationDB(t, ctx, dbPath)
	archive := filepath.Join(dir, "backup.zip")
	if _, err := Write(ctx, Source{DB: db}, archive); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	insertOrphanedLibraryEntry(t, ctx, db, dbPath)
	if _, err := Write(ctx, Source{DB: db}, archive); err == nil || !strings.Contains(err.Error(), "foreign key violations") {
		t.Errorf("write with an orphaned library entry returned %v, want a foreign key violation", err)
	}
	if got, err := os.ReadFile(archive); err != nil || !bytes.Equal(got, original) {
		t.Errorf("prior backup was not preserved: read error = %v, bytes match = %t", err, bytes.Equal(got, original))
	}
}

func TestRestoreRejectsOrphanedLibraryEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fiction#library.db")
	db := openValidationDB(t, ctx, dbPath)
	insertOrphanedLibraryEntry(t, ctx, db, dbPath)
	archive := filepath.Join(dir, "backup.zip")
	writeValidationArchive(t, ctx, db, archive, validationManifest(t))
	target := filepath.Join(dir, "data")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "original.txt")
	if err := os.WriteFile(marker, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	aside, err := Restore(ctx, archive, target)
	if aside != "" || err == nil || !strings.Contains(err.Error(), "foreign key violations") {
		t.Fatalf("restore with an orphaned library entry returned (%q, %v)", filepath.Base(aside), err)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "original" {
		t.Fatalf("original data after refused restore = %q, %v", got, err)
	}
}

func TestRestoreRejectsDuplicateManifest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	db := openValidationDB(t, ctx, filepath.Join(dir, dbName))
	archive := filepath.Join(dir, "backup.zip")
	manifest := validationManifest(t)
	writeValidationArchive(t, ctx, db, archive, manifest, manifest)
	if _, err := Restore(ctx, archive, filepath.Join(dir, "data")); err == nil || !strings.Contains(err.Error(), "duplicate manifest") {
		t.Fatalf("restore with duplicate manifests returned %v, want duplicate manifest rejection", err)
	}
}

func TestUnpackRejectsOversizeManifest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	db := openValidationDB(t, ctx, filepath.Join(dir, dbName))
	manifest := validationManifest(t)
	manifest = append(manifest, strings.Repeat(" ", (1<<20)+1-len(manifest))...)

	archive := filepath.Join(dir, "backup.zip")
	writeValidationArchive(t, ctx, db, archive, manifest)
	dest := t.TempDir()
	err := unpack(ctx, archive, dest)
	if err == nil || !strings.Contains(err.Error(), manifestName) || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("unpack accepted or misdiagnosed the oversize manifest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, dbName)); !os.IsNotExist(err) {
		t.Errorf("database was unpacked after an oversize manifest: %v", err)
	}
}

func validationManifest(t *testing.T) []byte {
	t.Helper()
	manifest, err := json.Marshal(Manifest{Format: Format, Schema: store.SchemaVersion()})
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func writeValidationArchive(t *testing.T, ctx context.Context, db *store.DB, archive string, manifests ...[]byte) {
	t.Helper()
	dbCopy := filepath.Join(t.TempDir(), dbName)
	if err := db.Snapshot(ctx, dbCopy); err != nil {
		t.Fatal(err)
	}
	dbBytes, err := os.ReadFile(dbCopy)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	addMember := func(name string, data []byte) {
		t.Helper()
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for _, manifest := range manifests {
		addMember(manifestName, manifest)
	}
	addMember(dbName, dbBytes)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveBudgetEnforcesMemberAndTotalLimits(t *testing.T) {
	t.Parallel()
	const module = pluginsDir + "/fiction.wasm"
	budget := archiveBudget{remaining: maxArchiveBytes}
	if err := budget.reserve(dbName, maxDatabaseBytes+1); err == nil {
		t.Error("budget accepted a database larger than the database limit")
	}
	if err := budget.reserve(module, maxModuleBytes+1); err == nil {
		t.Error("budget accepted a module larger than the module limit")
	}
	budget.remaining = maxModuleBytes + 1
	if err := budget.reserve(module, maxModuleBytes); err != nil {
		t.Fatalf("budget refused a module at the module limit: %v", err)
	}
	if err := budget.reserve(dbName, 2); err == nil {
		t.Error("budget accepted a database larger than the remaining archive limit")
	}
	if err := budget.reserve(dbName, 1); err != nil {
		t.Errorf("budget rejected a database that fit the remaining archive limit: %v", err)
	}
}
