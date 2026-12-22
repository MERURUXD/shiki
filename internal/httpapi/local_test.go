package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/localcomic"
)

func testLocalPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestLocalMediaErrorMappingAndNilSources(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	base := t.TempDir()
	rootPath := filepath.Join(base, "LocalShelf")
	chapterDir := filepath.Join(rootPath, "FictionalBook", "Ch01")
	if err := os.MkdirAll(chapterDir, 0700); err != nil {
		t.Fatal(err)
	}
	imgBytes := testLocalPNG(t)
	if err := os.WriteFile(filepath.Join(chapterDir, "1.png"), imgBytes, 0600); err != nil {
		t.Fatal(err)
	}

	var lc *localcomic.Manager
	e := newEnv(t, func(cfg *Config) {
		var err error
		lc, err = localcomic.Open(cfg.DB, dataDir, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Explicitly leave cfg.Sources == nil to verify local media works without plugin support.
		cfg.Sources = nil
		cfg.LocalComics = lc
	})
	tok := e.setupAdmin().AccessToken

	root, err := lc.Add(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	if n, f, err := lc.Rescan(ctx, root.ID, nil); err != nil || n != 1 || f != 0 {
		t.Fatalf("rescan: n=%d f=%d err=%v", n, f, err)
	}
	books, _, err := lc.Browse(ctx, "", 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse: %+v %v", books, err)
	}
	mid := books[0].ID
	chapters, err := e.db.Chapters(ctx, mid)
	if err != nil || len(chapters) != 1 {
		t.Fatalf("chapters: %+v %v", chapters, err)
	}
	cid := chapters[0].ID

	// Non-local manga should still return 503 unavailable when Sources == nil.
	remoteMid, remoteChs := e.seedManga("RemoteBook", 1)
	var apiErr api.Error
	e.want(http.StatusServiceUnavailable, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages", remoteChs[0]), tok, nil, &apiErr)
	if apiErr.Code != api.CodeUnavailable {
		t.Fatalf("remote pages with nil Sources = %+v, want unavailable", apiErr)
	}
	apiErr = api.Error{}
	e.want(http.StatusServiceUnavailable, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages/0", remoteChs[0]), tok, nil, &apiErr)
	if apiErr.Code != api.CodeUnavailable {
		t.Fatalf("remote pageImage with nil Sources = %+v, want unavailable", apiErr)
	}
	apiErr = api.Error{}
	e.want(http.StatusServiceUnavailable, "GET", fmt.Sprintf("/api/v1/manga/%d/cover", remoteMid), tok, nil, &apiErr)
	if apiErr.Code != api.CodeUnavailable {
		t.Fatalf("remote cover with nil Sources = %+v, want unavailable", apiErr)
	}

	// Local media endpoints must succeed even when Sources == nil.
	var pages []api.Page
	e.want(http.StatusOK, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages", cid), tok, nil, &pages)
	if len(pages) != 1 {
		t.Fatalf("pages = %+v", pages)
	}
	e.want(http.StatusOK, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages/0", cid), tok, nil, nil)
	e.want(http.StatusOK, "GET", fmt.Sprintf("/api/v1/manga/%d/cover", mid), tok, nil, nil)

	// Negative page index -> 400 invalid.
	apiErr = api.Error{}
	e.want(http.StatusBadRequest, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages/-1", cid), tok, nil, &apiErr)
	if apiErr.Code != api.CodeInvalid {
		t.Fatalf("negative page = %+v, want invalid", apiErr)
	}

	// Out-of-bounds page index -> 404 not_found (must not collapse to 503 unavailable).
	apiErr = api.Error{}
	e.want(http.StatusNotFound, "GET", fmt.Sprintf("/api/v1/chapters/%d/pages/99", cid), tok, nil, &apiErr)
	if apiErr.Code != api.CodeNotFound {
		t.Fatalf("out-of-bounds page = %+v, want not_found", apiErr)
	}

	// Pre-canceled request context must not produce a 503 unavailable response.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/chapters/%d/pages/0", cid), nil).WithContext(canceledCtx)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code == http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), api.CodeUnavailable) {
		t.Fatalf("canceled request returned 503 unavailable: status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Offline local root -> 503 unavailable without leaking filesystem path.
	offlinePath := filepath.Join(base, "LocalShelfOffline")
	if err := os.Rename(rootPath, offlinePath); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		fmt.Sprintf("/api/v1/chapters/%d/pages", cid),
		fmt.Sprintf("/api/v1/chapters/%d/pages/0", cid),
		fmt.Sprintf("/api/v1/manga/%d/cover", mid),
	} {
		apiErr = api.Error{}
		e.want(http.StatusServiceUnavailable, "GET", path, tok, nil, &apiErr)
		if apiErr.Code != api.CodeUnavailable {
			t.Fatalf("offline %s = %+v, want unavailable", path, apiErr)
		}
		if strings.Contains(apiErr.Message, base) || strings.Contains(apiErr.Message, "LocalShelf") {
			t.Fatalf("offline %s leaked filesystem path: %q", path, apiErr.Message)
		}
	}
	if err := os.Rename(offlinePath, rootPath); err != nil {
		t.Fatal(err)
	}

	// Deleted chapter and book after rescan -> 404 not_found.
	if err := os.RemoveAll(chapterDir); err != nil {
		t.Fatal(err)
	}
	if n, f, err := lc.Rescan(ctx, root.ID, nil); err != nil || n != 0 || f != 0 {
		t.Fatalf("rescan after delete: n=%d f=%d err=%v", n, f, err)
	}
	for _, path := range []string{
		fmt.Sprintf("/api/v1/chapters/%d/pages", cid),
		fmt.Sprintf("/api/v1/chapters/%d/pages/0", cid),
		fmt.Sprintf("/api/v1/manga/%d/cover", mid),
	} {
		apiErr = api.Error{}
		e.want(http.StatusNotFound, "GET", path, tok, nil, &apiErr)
		if apiErr.Code != api.CodeNotFound {
			t.Fatalf("missing %s = %+v, want not_found", path, apiErr)
		}
	}
}
