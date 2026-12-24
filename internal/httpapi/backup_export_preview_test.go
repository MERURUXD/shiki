package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
)

func TestBackupExportPreviewMatchesExport(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	ctx := context.Background()
	src, err := e.db.ResolveMihonSource(ctx, 0, "Offline")
	if err != nil {
		t.Fatal(err)
	}
	mapped, err := e.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/offline", Title: "Mapped at zero"}})
	if err != nil {
		t.Fatal(err)
	}
	skipped, _ := e.seedManga("無對應來源", 0)
	other, _ := e.seedManga("Only in admin library", 0)
	e.want(http.StatusNoContent, "PUT", fmt.Sprintf("/api/v1/library/%d", mapped[0].ID), reader, nil, nil)
	e.want(http.StatusNoContent, "PUT", fmt.Sprintf("/api/v1/library/%d", skipped), reader, nil, nil)
	e.want(http.StatusNoContent, "PUT", fmt.Sprintf("/api/v1/library/%d", other), admin, nil, nil)

	const preview = "/api/v1/backup/export/preview"
	e.want(http.StatusUnauthorized, "GET", preview, "", nil, nil)
	var p api.BackupExportPreview
	e.want(http.StatusOK, "GET", preview, reader, nil, &p)
	if p.Skipped != 1 || !reflect.DeepEqual(p.SkippedTitles, []string{"無對應來源"}) || p.Truncated {
		t.Fatalf("preview = %+v", p)
	}

	req, err := http.NewRequest("GET", e.url+"/api/v1/backup/export", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+reader)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Shiki-Skipped") != strconv.Itoa(p.Skipped) {
		t.Fatalf("export = %d, skipped %q (want %d)", resp.StatusCode, resp.Header.Get("X-Shiki-Skipped"), p.Skipped)
	}
	b, err := mihon.Decode(resp.Body, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Manga) != 1 || b.Manga[0].Source != 0 || b.Manga[0].Title != "Mapped at zero" {
		t.Fatalf("exported manga = %+v", b.Manga)
	}
}

func TestBackupExportPreviewBoundsTitles(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin := e.setupAdmin()
	ctx := context.Background()
	const path = "/api/v1/backup/export/preview"
	var p api.BackupExportPreview
	e.want(http.StatusOK, "GET", path, admin.AccessToken, nil, &p)
	if p.Skipped != 0 || p.SkippedTitles == nil || len(p.SkippedTitles) != 0 || p.Truncated {
		t.Fatalf("empty preview = %+v", p)
	}
	src, err := e.db.UpsertSource(ctx, model.Source{Key: "test:unmapped", Kind: model.SourcePlugin, Name: "Unmapped"})
	if err != nil {
		t.Fatal(err)
	}
	var input []model.MangaInfo
	for i := range 101 {
		input = append(input, model.MangaInfo{URL: fmt.Sprintf("/m/%d", i), Title: fmt.Sprintf("Title %d", i)})
	}
	manga, err := e.db.AddBrowsedManga(ctx, src, input)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range manga {
		if err := e.db.AddToLibrary(ctx, model.UserID(admin.User.ID), m.ID); err != nil {
			t.Fatal(err)
		}
	}
	e.want(http.StatusOK, "GET", path, admin.AccessToken, nil, &p)
	if p.Skipped != 101 || len(p.SkippedTitles) != 100 || !p.Truncated {
		t.Fatalf("preview count = %d, list size = %d, truncated = %t", p.Skipped, len(p.SkippedTitles), p.Truncated)
	}
	if p.SkippedTitles[0] != "Title 0" || p.SkippedTitles[99] != "Title 99" {
		t.Fatalf("first and last titles = %q, %q", p.SkippedTitles[0], p.SkippedTitles[99])
	}
}
