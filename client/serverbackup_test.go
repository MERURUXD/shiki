package client_test

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki"
	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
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
