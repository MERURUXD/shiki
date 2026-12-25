package client_test

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki"
	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
)

func TestServerBackupsOverAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newServer(t, false)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	admin := client.New(ts.URL, ts.Client())
	tok, _ := os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile))
	if _, err := admin.Setup(ctx, "admin", "admin-pass-1", strings.TrimSpace(string(tok))); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass-1", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	reader := client.New(ts.URL, ts.Client())
	if _, err := reader.Login(ctx, "reader", "reader-pass-1"); err != nil {
		t.Fatal(err)
	}

	b := must[api.ServerBackup](t)(admin.CreateServerBackup(ctx))
	if b.Size == 0 || b.Auto || !strings.HasPrefix(b.Name, "shiki-") {
		t.Fatalf("backup = %+v", b)
	}
	if list := must[[]api.ServerBackup](t)(admin.ServerBackups(ctx)); len(list) != 1 || list[0] != b {
		t.Fatalf("list = %+v", list)
	}
	var buf bytes.Buffer
	if err := admin.DownloadServerBackup(ctx, b.Name, &buf); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil || len(zr.File) < 2 || zr.File[0].Name != "manifest.json" {
		t.Fatalf("archive: %v", err)
	}
	if bytes.Contains(buf.Bytes(), []byte("admin-pass-1")) {
		t.Fatal("archive holds a password")
	}

	if _, err := reader.ServerBackups(ctx); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("reader listed server backups: %v", err)
	}
	if err := reader.DownloadServerBackup(ctx, b.Name, &buf); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("reader downloaded a server backup: %v", err)
	}
	if err := admin.DownloadServerBackup(ctx, "..%2fshiki.db", &buf); !client.IsCode(err, api.CodeNotFound) {
		t.Fatalf("download outside the backups: %v", err)
	}
	if err := admin.DeleteServerBackup(ctx, b.Name); err != nil {
		t.Fatal(err)
	}
	if list := must[[]api.ServerBackup](t)(admin.ServerBackups(ctx)); len(list) != 0 {
		t.Fatalf("after delete: %+v", list)
	}
}

// TestRepairPluginOverAPI: the backup status names a plugin whose module is
// lost, and uploading the same module repairs it.
func TestRepairPluginOverAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newServer(t, false)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	admin := client.New(ts.URL, ts.Client())
	tok, _ := os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile))
	if _, err := admin.Setup(ctx, "admin", "admin-pass-1", strings.TrimSpace(string(tok))); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass-1", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	reader := client.New(ts.URL, ts.Client())
	if _, err := reader.Login(ctx, "reader", "reader-pass-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ServerBackupStatus(ctx); !client.IsCode(err, api.CodeForbidden) {
		t.Fatalf("reader got the backup status: %v", err)
	}

	wasm := plugintest.Fiction(t, nil)
	before := must[api.InstallResult](t)(admin.UploadPlugin(ctx, wasm)).Plugin
	mods, _ := filepath.Glob(filepath.Join(dir, "plugins", "*.wasm"))
	if len(mods) != 1 {
		t.Fatalf("modules: %v", mods)
	}
	if err := os.Remove(mods[0]); err != nil {
		t.Fatal(err)
	}
	_, err := admin.CreateServerBackup(ctx)
	if !client.IsCode(err, api.CodeUnavailable) || !strings.Contains(err.Error(), "fiction") || strings.Contains(err.Error(), ".wasm") {
		t.Fatalf("backup without a module = %v", err)
	}
	st := must[api.ServerBackupStatus](t)(admin.ServerBackupStatus(ctx))
	if st.LastFailure == nil || st.LastFailure.Auto || !slices.Equal(st.LastFailure.DamagedPlugins, []string{"fiction"}) {
		t.Fatalf("status = %+v", st.LastFailure)
	}

	if after := must[api.InstallResult](t)(admin.UploadPlugin(ctx, wasm)).Plugin; after.Version != before.Version || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("plugin after repair = %+v, was %+v", after, before)
	}
	must[api.ServerBackup](t)(admin.CreateServerBackup(ctx))
	if st := must[api.ServerBackupStatus](t)(admin.ServerBackupStatus(ctx)); st.LastFailure != nil {
		t.Errorf("status after a good backup = %+v", st.LastFailure)
	}
}
