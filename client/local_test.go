package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki"
	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

func TestLocalComicsOverAPI(t *testing.T) {
	t.Parallel()
	for _, embedded := range []bool{true, false} {
		name := "server"
		if embedded {
			name = "embedded"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir, root := t.TempDir(), t.TempDir()
			folder := filepath.Join(root, "Fiction", "Ch.1")
			if err := os.MkdirAll(folder, 0700); err != nil {
				t.Fatal(err)
			}
			var data bytes.Buffer
			if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(folder, "1.png")
			if err := os.WriteFile(file, data.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			srv, err := shiki.New(ctx, shiki.Options{DataDir: dir, Embedded: embedded, LocalRoots: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()
			c := client.NewInProcess(srv.Handler())
			var other *client.Client
			if !embedded {
				tcp := httptest.NewServer(srv.Handler())
				defer tcp.Close()
				c = client.New(tcp.URL, tcp.Client())
				token := must[[]byte](t)(os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile)))
				must[api.Session](t)(c.Setup(ctx, "admin", "admin-pass-1", strings.TrimSpace(string(token))))
				must[api.User](t)(c.CreateUser(ctx, api.CreateUserRequest{Name: "other", Password: "other-pass-1", Role: "user"}))
				other = client.New(tcp.URL, tcp.Client())
				must[api.Session](t)(other.Login(ctx, "other", "other-pass-1"))
				if _, err := other.LocalRoots(ctx); !client.IsCode(err, api.CodeForbidden) {
					t.Fatalf("roots: %v", err)
				}
				if _, err := c.AddLocalRoot(ctx, t.TempDir()); err == nil {
					t.Fatal("registered an unauthorized path")
				}
			}
			r := must[api.LocalRoot](t)(c.AddLocalRoot(ctx, root))
			scan := func() {
				t.Helper()
				j := waitJob(t, c, must[api.Job](t)(c.ScanLocalRoot(ctx, r.ID)))
				if j.State != api.JobSucceeded {
					t.Fatalf("scan = %+v", j)
				}
			}
			scan()
			var source int64
			for _, src := range must[[]api.Source](t)(c.Sources(ctx)) {
				if src.Kind == "local" && src.Available {
					source = src.ID
				}
			}
			if source == 0 {
				t.Fatal("local source missing")
			}
			req := api.BrowseRequest{Listing: api.ListingPopular, Page: 1}
			books := must[api.BrowsePage](t)(c.Browse(ctx, source, req))
			if len(books.Manga) != 1 || strings.Contains(books.Manga[0].URL, root) {
				t.Fatalf("books = %+v", books)
			}
			mid := books.Manga[0].ID
			d := must[api.MangaDetail](t)(c.RefreshManga(ctx, mid))
			if len(d.Chapters) != 1 {
				t.Fatal(d.Chapters)
			}
			ch := d.Chapters[0].ID
			pages := must[[]api.Page](t)(c.Pages(ctx, ch))
			if len(pages) != 1 {
				t.Fatal(pages)
			}
			if d.Manga.Cover == "" {
				t.Fatal("missing cover")
			}
			cover, err := c.Open(ctx, d.Manga.Cover, "")
			if err != nil {
				t.Fatal(err)
			}
			cover.Body.Close()
			if other != nil {
				for _, queue := range []func(context.Context, ...int64) (int, error){other.EnqueueDownloads, other.EnqueueKeptDownloads} {
					if _, err := queue(ctx, ch); !client.IsCode(err, api.CodeNotFound) {
						t.Errorf("local download %v", err)
					}
				}
				if _, err := other.SetDownloadAhead(ctx, ch, ch); !client.IsCode(err, api.CodeNotFound) {
					t.Errorf("local ahead %v", err)
				}
				if q := must[[]api.Download](t)(other.Downloads(ctx)); len(q) != 0 {
					t.Errorf("local queue entries %d", len(q))
				}
				now := time.Now()
				if _, err := other.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{ch}, ReadAt: &now}); !client.IsCode(err, api.CodeNotFound) {
					t.Errorf("other state %v", err)
				}
				if _, err := other.RecordReading(ctx, api.ReadingSession{ChapterID: ch, StartedAt: now}); !client.IsCode(err, api.CodeNotFound) {
					t.Errorf("other reading %v", err)
				}
				if history := must[api.HistoryPage](t)(other.History(ctx, "", 10)); len(history.Entries) > 0 {
					t.Error("local history visible")
				}
				if got, err := other.MangaSummaries(ctx, mid); err != nil || len(got) != 0 {
					t.Fatalf("other summaries %v %v", got, err)
				}
				if got, err := other.ChaptersOf(ctx, mid); err != nil || len(got) != 0 {
					t.Fatalf("other chapters %v %v", got, err)
				}
				if err := other.AddToLibrary(ctx, mid); !client.IsCode(err, api.CodeNotFound) {
					t.Fatalf("other add %v", err)
				}
				if err := other.EditWorkLibrary(ctx, api.WorkLibraryEdit{Action: "add", Targets: []api.WorkLibraryTarget{{MangaID: mid}}}); !client.IsCode(err, api.CodeNotFound) {
					t.Fatalf("other work add %v", err)
				}
				if _, err := other.Open(ctx, d.Manga.Cover, ""); !client.IsCode(err, api.CodeNotFound) {
					t.Fatalf("other cover: %v", err)
				}
				if _, err := other.Manga(ctx, mid); !client.IsCode(err, api.CodeNotFound) {
					t.Fatalf("other detail: %v", err)
				}
				if _, err := other.Browse(ctx, source, req); !client.IsCode(err, api.CodeNotFound) {
					t.Fatalf("other browse: %v", err)
				}
				if _, err := other.Pages(ctx, ch); !client.IsCode(err, api.CodeNotFound) {
					t.Fatalf("other pages: %v", err)
				}
				if _, err := other.Open(ctx, pages[0].URL, ""); !client.IsCode(err, api.CodeNotFound) {
					t.Fatalf("other image: %v", err)
				}
			}
			if err := c.AddToLibrary(ctx, mid); err != nil {
				t.Fatal(err)
			}
			must[api.UserSettings](t)(c.UpdateSettings(ctx, api.UserSettingsPatch{UpdateSkipUnread: new(false), UpdateSkipUnstarted: new(false)}))
			job := waitJob(t, c, must[api.Job](t)(c.UpdateLibrary(ctx, api.LibraryUpdateRequest{})))
			var result api.LibraryUpdateResult
			if job.State != api.JobSucceeded || json.Unmarshal(job.Result, &result) != nil || result.Skipped != 1 || result.Unavailable != 0 || must[api.LibraryUpdateStatus](t)(c.LibraryUpdateStatus(ctx)).LastUpdatedAt == nil {
				t.Errorf("bulk update %v %s", job.State, job.Result)
			}
			resp, err := c.Open(ctx, pages[0].URL, "")
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || !bytes.Equal(body, data.Bytes()) {
				t.Fatalf("image: %v", err)
			}
			must[[]api.MangaUnread](t)(c.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{ch}, Read: new(true)}))
			eventCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			events := must[<-chan api.Event](t)(c.Events(eventCtx))
			if err := os.WriteFile(filepath.Join(folder, "2.png"), data.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			scan()
			for _, want := range []string{api.EventLibrary, api.EventManga} {
				if got := nextChange(t, events); got.Type != want {
					t.Fatalf("change %v want %s", got, want)
				}
			}
			cancel()
			again := must[api.MangaDetail](t)(c.Manga(ctx, mid))
			if len(again.Chapters) != 1 || again.Chapters[0].ID != ch || !again.Chapters[0].State.Read {
				t.Fatal("rescan lost identity or progress")
			}
			if err := c.RemoveLocalRoot(ctx, r.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Open(ctx, pages[0].URL, ""); err == nil {
				t.Fatal("removed root still readable")
			}
			if b, err := os.ReadFile(file); err != nil || !bytes.Equal(b, data.Bytes()) {
				t.Fatal("original changed")
			}
		})
	}
}

func TestLocalComicMediaErrorContract(t *testing.T) {
	t.Parallel()
	for _, embedded := range []bool{true, false} {
		name := "server"
		if embedded {
			name = "embedded"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			base := t.TempDir()
			root := filepath.Join(base, "Shelf")
			folder := filepath.Join(root, "FictionalBook", "Ch01")
			if err := os.MkdirAll(folder, 0700); err != nil {
				t.Fatal(err)
			}
			var data bytes.Buffer
			if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(folder, "1.png"), data.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}

			srv, err := shiki.New(ctx, shiki.Options{DataDir: dir, Embedded: embedded, LocalRoots: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			c := client.NewInProcess(srv.Handler())
			if !embedded {
				tcp := httptest.NewServer(srv.Handler())
				defer tcp.Close()
				c = client.New(tcp.URL, tcp.Client())
				token := must[[]byte](t)(os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile)))
				must[api.Session](t)(c.Setup(ctx, "admin", "admin-pass-1", strings.TrimSpace(string(token))))
			}

			r := must[api.LocalRoot](t)(c.AddLocalRoot(ctx, root))
			j := waitJob(t, c, must[api.Job](t)(c.ScanLocalRoot(ctx, r.ID)))
			if j.State != api.JobSucceeded {
				t.Fatalf("scan = %+v", j)
			}
			var source int64
			for _, src := range must[[]api.Source](t)(c.Sources(ctx)) {
				if src.Kind == "local" && src.Available {
					source = src.ID
				}
			}
			if source == 0 {
				t.Fatal("local source missing")
			}
			books := must[api.BrowsePage](t)(c.Browse(ctx, source, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
			if len(books.Manga) != 1 {
				t.Fatalf("books = %+v", books)
			}
			mid := books.Manga[0].ID
			d := must[api.MangaDetail](t)(c.Manga(ctx, mid))
			if len(d.Chapters) != 1 {
				t.Fatalf("chapters = %+v", d.Chapters)
			}
			ch := d.Chapters[0].ID
			pages := must[[]api.Page](t)(c.Pages(ctx, ch))
			if len(pages) != 1 {
				t.Fatalf("pages = %+v", pages)
			}

			// Normal page -> 200 OK.
			resp, err := c.Open(ctx, pages[0].URL, "")
			if err != nil {
				t.Fatalf("page 0: %v", err)
			}
			resp.Body.Close()

			// Negative page -> 400 invalid.
			negURL := strings.TrimSuffix(pages[0].URL, "/0") + "/-1"
			if _, err := c.Open(ctx, negURL, ""); !client.IsCode(err, api.CodeInvalid) {
				t.Fatalf("page -1: got %v, want %s", err, api.CodeInvalid)
			}

			// Out-of-range page -> 404 not_found.
			oobURL := strings.TrimSuffix(pages[0].URL, "/0") + "/99"
			if _, err := c.Open(ctx, oobURL, ""); !client.IsCode(err, api.CodeNotFound) {
				t.Fatalf("page 99: got %v, want %s", err, api.CodeNotFound)
			}

			// Offline root -> 503 unavailable.
			offline := filepath.Join(base, "ShelfOffline")
			if err := os.Rename(root, offline); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Open(ctx, pages[0].URL, ""); !client.IsCode(err, api.CodeUnavailable) {
				t.Fatalf("offline page 0: got %v, want %s", err, api.CodeUnavailable)
			}
			if _, err := c.Pages(ctx, ch); !client.IsCode(err, api.CodeUnavailable) {
				t.Fatalf("offline pages: got %v, want %s", err, api.CodeUnavailable)
			}
			if _, err := c.Open(ctx, d.Manga.Cover, ""); !client.IsCode(err, api.CodeUnavailable) {
				t.Fatalf("offline cover: got %v, want %s", err, api.CodeUnavailable)
			}
			if err := os.Rename(offline, root); err != nil {
				t.Fatal(err)
			}

			// Removed root -> 404 not_found.
			if err := c.RemoveLocalRoot(ctx, r.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Open(ctx, pages[0].URL, ""); !client.IsCode(err, api.CodeNotFound) {
				t.Fatalf("removed root page 0: got %v, want %s", err, api.CodeNotFound)
			}
			if _, err := c.Open(ctx, d.Manga.Cover, ""); !client.IsCode(err, api.CodeNotFound) {
				t.Fatalf("removed root cover: got %v, want %s", err, api.CodeNotFound)
			}
		})
	}
}

func TestLocalMigrateOverAPI(t *testing.T) {
	t.Parallel()
	for _, embedded := range []bool{true, false} {
		name := "server"
		if embedded {
			name = "embedded"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir, root := t.TempDir(), t.TempDir()
			var data bytes.Buffer
			if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
				t.Fatal(err)
			}
			for _, book := range []string{"FictionalAlpha", "FictionalBeta"} {
				for _, ch := range []string{"Ch01", "Ch02"} {
					folder := filepath.Join(root, book, ch)
					if err := os.MkdirAll(folder, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(folder, "1.png"), data.Bytes(), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}

			srv, err := shiki.New(ctx, shiki.Options{DataDir: dir, Embedded: embedded, LocalRoots: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			c := client.NewInProcess(srv.Handler())
			var other *client.Client
			if !embedded {
				tcp := httptest.NewServer(srv.Handler())
				defer tcp.Close()
				c = client.New(tcp.URL, tcp.Client())
				token := must[[]byte](t)(os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile)))
				must[api.Session](t)(c.Setup(ctx, "admin", "admin-pass-1", strings.TrimSpace(string(token))))
				must[api.User](t)(c.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass-1", Role: "user"}))
				other = client.New(tcp.URL, tcp.Client())
				must[api.Session](t)(other.Login(ctx, "reader", "reader-pass-1"))
			}

			r := must[api.LocalRoot](t)(c.AddLocalRoot(ctx, root))
			j := waitJob(t, c, must[api.Job](t)(c.ScanLocalRoot(ctx, r.ID)))
			if j.State != api.JobSucceeded {
				t.Fatalf("scan = %+v", j)
			}

			var localSource int64
			for _, src := range must[[]api.Source](t)(c.Sources(ctx)) {
				if src.Kind == "local" && src.Available {
					localSource = src.ID
				}
			}
			if localSource == 0 {
				t.Fatal("local source missing")
			}

			books := must[api.BrowsePage](t)(c.Browse(ctx, localSource, api.BrowseRequest{Listing: api.ListingPopular, Page: 1}))
			if len(books.Manga) != 2 {
				t.Fatalf("books = %+v, want 2", books.Manga)
			}
			fromID, toID := books.Manga[0].ID, books.Manga[1].ID

			if err := c.AddToLibrary(ctx, fromID); err != nil {
				t.Fatal(err)
			}
			cat := must[api.Category](t)(c.CreateCategory(ctx, "FictionalShelf"))
			if err := c.SetMangaCategories(ctx, fromID, []int64{cat.ID}); err != nil {
				t.Fatal(err)
			}

			fromDetail := must[api.MangaDetail](t)(c.Manga(ctx, fromID))
			var ch1ID int64
			for _, ch := range fromDetail.Chapters {
				if ch.Number == 1 {
					ch1ID = ch.ID
				}
			}
			if ch1ID == 0 {
				t.Fatalf("chapter 1 not found in %+v", fromDetail.Chapters)
			}
			must[[]api.MangaUnread](t)(c.PatchChapters(ctx, api.PatchChapters{
				ChapterIDs: []int64{ch1ID},
				Read:       new(true),
				Bookmarked: new(true),
			}))

			if other != nil {
				if _, err := other.Migrate(ctx, fromID, api.MigrateRequest{TargetID: toID}); !client.IsCode(err, api.CodeNotFound) {
					t.Fatalf("non-admin migrate local = %v, want %s", err, api.CodeNotFound)
				}
			}

			res := must[api.MigrateResult](t)(c.Migrate(ctx, fromID, api.MigrateRequest{
				TargetID:  toID,
				RemoveOld: true,
			}))
			if res.MangaID != fromID || res.TargetID != toID || res.Matched != 1 {
				t.Fatalf("migrate result = %+v, want matched=1", res)
			}

			toDetail := must[api.MangaDetail](t)(c.Manga(ctx, toID))
			if !toDetail.InLibrary {
				t.Fatalf("target manga not in library after migrate")
			}
			if len(toDetail.Categories) != 1 || toDetail.Categories[0] != cat.ID {
				t.Fatalf("target categories = %+v, want [%d]", toDetail.Categories, cat.ID)
			}
			var foundRead bool
			for _, ch := range toDetail.Chapters {
				if ch.Number == 1 && ch.State.Read && ch.State.Bookmarked {
					foundRead = true
				}
			}
			if !foundRead {
				t.Fatalf("target chapter 1 state not migrated: %+v", toDetail.Chapters)
			}

			afterFrom := must[api.MangaDetail](t)(c.Manga(ctx, fromID))
			if afterFrom.InLibrary {
				t.Fatalf("source manga still in library despite removeOld=true")
			}
		})
	}
}
