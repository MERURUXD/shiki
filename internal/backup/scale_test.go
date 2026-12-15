package backup

import (
	"context"
	"database/sql"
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
// library: listing it, exporting it, syncing the chapters of the manga
// still running, reading the updates feed, sites moving chapters to new
// URLs, and how far the WAL grows while a long read holds it. Libraries
// are a few hundred to a few thousand manga, of which about a hundred are
// still getting chapters.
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
			dir := b.TempDir()
			db, err := store.Open(ctx, filepath.Join(dir, "shiki.db"))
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
			if _, err := Import(ctx, db, u.ID, lib, Options{}, nil); err != nil {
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
			// Reading statistics sum the time of every imported session.
			b.Run("stats", func(b *testing.B) {
				for range b.N {
					if s, err := db.Stats(ctx, u.ID, store.StatsQuery{Top: 10}); err != nil || len(s.TopManga) == 0 {
						b.Fatalf("stats: %+v, %v", s.Library, err)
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
			b.Run("updates-page", func(b *testing.B) {
				for range b.N {
					if es, _, err := db.Updates(ctx, u.ID, store.UpdateCursor{}, 50); err != nil || len(es) == 0 {
						b.Fatalf("updates: %d, %v", len(es), err)
					}
				}
			})
			// One page of history, one entry per manga.
			b.Run("history-page", func(b *testing.B) {
				for range b.N {
					if es, _, err := db.History(ctx, u.ID, store.HistoryQuery{Limit: 50}); err != nil || len(es) != 50 {
						b.Fatalf("history: %d, %v", len(es), err)
					}
				}
			})
			// A site moves one chapter of every running manga to a new URL;
			// the read ones carry state over, which checks every table that
			// can reference the old chapter.
			moved := 0
			b.Run("sync-moved-one-active", func(b *testing.B) {
				for range b.N {
					moved++
					for _, m := range all[:min(active, n)] {
						l := list(m, next-1)
						l[0].URL = fmt.Sprintf("%s/0-moved-%d", m.URL, moved)
						res, err := db.SyncChapters(ctx, m.ID, l)
						if err != nil || res.Transferred != 1 {
							b.Fatalf("sync: %+v, %v", res, err)
						}
					}
				}
			})
			// While a long read (an export, a backup) holds a snapshot,
			// checkpoints cannot get past it and the WAL keeps every write.
			b.Run("wal-under-reader", func(b *testing.B) {
				path := filepath.Join(dir, "shiki.db")
				reader, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=query_only(1)")
				if err != nil {
					b.Fatal(err)
				}
				defer reader.Close()
				walSize := func() int64 {
					fi, err := os.Stat(path + "-wal")
					if err != nil {
						b.Fatal(err)
					}
					return fi.Size()
				}
				for range b.N {
					tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
					if err != nil {
						b.Fatal(err)
					}
					var c int
					if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM chapter`).Scan(&c); err != nil {
						b.Fatal(err)
					}
					before := walSize()
					for range 10 {
						for _, m := range all[:min(active, n)] {
							if _, err := db.SyncChapters(ctx, m.ID, list(m, next)); err != nil {
								b.Fatal(err)
							}
						}
						next++
					}
					held := walSize()
					tx.Rollback()
					for _, m := range all[:min(active, n)] {
						if _, err := db.SyncChapters(ctx, m.ID, list(m, next)); err != nil {
							b.Fatal(err)
						}
					}
					next++
					fmt.Fprintf(os.Stderr, "wal with %d manga: %d KiB, %d KiB after 10 rounds under a reader, %d KiB after it ends and one more round\n",
						n, before>>10, held>>10, walSize()>>10)
				}
			})
			// Listing a library whose chapters are partly downloaded: two
			// chapters of each of up to a thousand manga.
			var downloaded []model.ChapterID
			for _, m := range all[:min(1000, n)] {
				chs, _, err := db.ChaptersOf(ctx, u.ID, []model.MangaID{m.ID})
				if err != nil {
					b.Fatal(err)
				}
				for _, c := range chs[:2] {
					downloaded = append(downloaded, c.ID)
				}
			}
			if _, err := db.EnqueueDownloads(ctx, downloaded); err != nil {
				b.Fatal(err)
			}
			for _, id := range downloaded {
				if ok, err := db.StartDownload(ctx, id); err != nil || !ok {
					b.Fatalf("start download: %v, %v", ok, err)
				}
				if ok, err := db.FinishDownload(ctx, id, strconv.Itoa(int(id)), 10, 1000); err != nil || !ok {
					b.Fatalf("finish download: %v, %v", ok, err)
				}
			}
			b.Run("list-downloaded", func(b *testing.B) {
				for range b.N {
					if _, err := db.LibraryItems(ctx, u.ID); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
