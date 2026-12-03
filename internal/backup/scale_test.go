package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// BenchmarkLibraryScale measures what grows with the size of one user's
// library: listing it, exporting it, and syncing the chapters of the manga
// still running. Libraries are a few hundred to a few thousand manga, of
// which about a hundred are still getting chapters.
//
//	SHIKI_SCALE=500 go test ./internal/backup -run '^$' -bench LibraryScale -benchtime 2x
func BenchmarkLibraryScale(b *testing.B) {
	const chapters, active = 100, 100
	sizes := []int{500, 2000, 5000}
	if v := os.Getenv("SHIKI_SCALE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			b.Fatal(err)
		}
		sizes = []int{n}
	}
	for _, n := range sizes {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			ctx := context.Background()
			db, err := store.Open(ctx, filepath.Join(b.TempDir(), "shiki.db"))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { db.Close() })
			u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
			if err != nil {
				b.Fatal(err)
			}
			lib := &mihon.Backup{}
			for i := range n {
				m := mihon.Manga{Source: copyID, URL: "/comic/" + strconv.Itoa(i), Title: "M" + strconv.Itoa(i), Favorite: true}
				for j := range chapters {
					url := m.URL + "/" + strconv.Itoa(j)
					m.Chapters = append(m.Chapters, mihon.Chapter{URL: url, Name: strconv.Itoa(j), Read: j < chapters/2, ChapterNumber: float32(j)})
					if j < chapters/2 {
						m.History = append(m.History, mihon.History{URL: url, LastRead: 1700000000000 + int64(j), ReadDuration: 1000})
					}
				}
				lib.Manga = append(lib.Manga, m)
			}
			start := time.Now()
			if _, err := Import(ctx, db, u.ID, lib, nil); err != nil {
				b.Fatal(err)
			}
			fmt.Fprintf(os.Stderr, "import of %d manga: %v\n", n, time.Since(start))
			entries, err := db.Library(ctx, u.ID)
			if err != nil || len(entries) != n {
				b.Fatalf("library: %d entries, %v", len(entries), err)
			}

			b.Run("list", func(b *testing.B) {
				for range b.N {
					if _, err := db.LibraryItems(ctx, u.ID); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("export", func(b *testing.B) {
				for range b.N {
					if _, _, err := Export(ctx, db, u.ID); err != nil {
						b.Fatal(err)
					}
				}
			})
			all := make([]model.Manga, n)
			for i, e := range entries {
				if all[i], err = db.Manga(ctx, e.MangaID); err != nil {
					b.Fatal(err)
				}
			}
			list := func(m model.Manga, count int) []model.ChapterInfo {
				out := make([]model.ChapterInfo, 0, count)
				for j := range count {
					out = append(out, model.ChapterInfo{URL: m.URL + "/" + strconv.Itoa(j), Name: strconv.Itoa(j),
						Number: float64(j), SourceOrder: count - 1 - j, UploadedAt: time.Unix(1700000000, 0)})
				}
				return out
			}
			// A whole-library update syncs every manga; most lists have not
			// changed since the last one.
			b.Run("sync-unchanged-all", func(b *testing.B) {
				for range b.N {
					for _, m := range all {
						if _, err := db.SyncChapters(ctx, m.ID, list(m, chapters)); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
			// Each run lists one more chapter for every running manga.
			next := chapters + 1
			b.Run("sync-new-active", func(b *testing.B) {
				for range b.N {
					for _, m := range all[:min(active, n)] {
						if _, err := db.SyncChapters(ctx, m.ID, list(m, next)); err != nil {
							b.Fatal(err)
						}
					}
					next++
				}
			})
		})
	}
}
