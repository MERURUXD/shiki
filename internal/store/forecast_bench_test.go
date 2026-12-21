package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

type forecastBenchScale struct {
	name     string
	manga    int
	chapters int
}

var forecastBenchScales = []forecastBenchScale{
	{name: "small", manga: 10, chapters: 20},
	{name: "typical", manga: 200, chapters: 100},
}

func seedForecastBenchDB(tb testing.TB, sc forecastBenchScale) (*DB, model.UserID, time.Time) {
	tb.Helper()
	ctx := context.Background()
	db, err := Open(ctx, tb.TempDir()+"/shiki.db")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { db.Close() })

	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := db.InstallPlugin(ctx, PluginRecord{ID: "bench", Version: "1.0.0"}, []PluginSource{
		{Key: "bench-a", Name: "Bench A"},
		{Key: "bench-b", Name: "Bench B"},
	}); err != nil {
		tb.Fatal(err)
	}
	sources, err := db.Sources(ctx)
	if err != nil || len(sources) < 2 {
		tb.Fatalf("sources = %+v, %v", sources, err)
	}
	srcA, srcB := sources[0].ID, sources[1].ID

	base := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)
	at := base.AddDate(0, 0, sc.chapters*7+3)

	tx, err := db.w.BeginTx(ctx, nil)
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()

	cat1Res, err := tx.ExecContext(ctx, `INSERT INTO category (user_id, name, sort) VALUES (?, 'Reading', 0)`, u.ID)
	if err != nil {
		tb.Fatal(err)
	}
	cat1ID, _ := cat1Res.LastInsertId()
	cat2Res, err := tx.ExecContext(ctx, `INSERT INTO category (user_id, name, sort) VALUES (?, 'Archive', 1)`, u.ID)
	if err != nil {
		tb.Fatal(err)
	}
	cat2ID, _ := cat2Res.LastInsertId()

	insertManga, err := tx.PrepareContext(ctx, `INSERT INTO manga (id, source_id, url, title, status, created_at, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer insertManga.Close()

	insertLib, err := tx.PrepareContext(ctx, `INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer insertLib.Close()

	insertCat, err := tx.PrepareContext(ctx, `INSERT INTO category_manga (user_id, category_id, manga_id) VALUES (?, ?, ?)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer insertCat.Close()

	insertChapter, err := tx.PrepareContext(ctx, `INSERT INTO chapter (manga_id, url, name, number, source_order, uploaded_at, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer insertChapter.Close()

	insertWork, err := tx.PrepareContext(ctx, `INSERT INTO work (user_id, revision) VALUES (?, 1)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer insertWork.Close()

	insertMember, err := tx.PrepareContext(ctx, `INSERT INTO work_member (user_id, work_id, manga_id, is_primary) VALUES (?, ?, ?, ?)`)
	if err != nil {
		tb.Fatal(err)
	}
	defer insertMember.Close()

	fetchedMS := at.Add(-24 * time.Hour).UnixMilli()

	// 60% StatusOngoing, 20% StatusCompleted, 10% StatusOnHiatus, 10% StatusCancelled.
	// 20% of manga form dual-source works (pairs at i%10 == 0 and i%10 == 1) with a lagging secondary source.
	for i := 0; i < sc.manga; i++ {
		mid := model.MangaID(i + 1)
		var status model.MangaStatus
		switch i % 10 {
		case 0, 1, 2, 3, 4, 5:
			status = model.StatusOngoing
		case 6, 7:
			status = model.StatusCompleted
		case 8:
			status = model.StatusOnHiatus
		case 9:
			status = model.StatusCancelled
		}
		src := srcA
		chCount := sc.chapters
		if i%10 == 1 {
			src = srcB
			if chCount > 2 {
				chCount -= 2 // lagging secondary source for behind branch
			}
		}
		addedMS := base.Add(time.Duration(i) * time.Minute).UnixMilli()
		if _, err := insertManga.ExecContext(ctx, mid, src, fmt.Sprintf("/m/%d", mid), fmt.Sprintf("Manga %d", mid), status, addedMS, fetchedMS); err != nil {
			tb.Fatal(err)
		}
		if _, err := insertLib.ExecContext(ctx, u.ID, mid, addedMS); err != nil {
			tb.Fatal(err)
		}
		if i%2 == 0 {
			if _, err := insertCat.ExecContext(ctx, u.ID, cat1ID, mid); err != nil {
				tb.Fatal(err)
			}
		} else {
			if _, err := insertCat.ExecContext(ctx, u.ID, cat2ID, mid); err != nil {
				tb.Fatal(err)
			}
		}
		for j := 0; j < chCount; j++ {
			upMS := base.AddDate(0, 0, j*7).UnixMilli()
			if _, err := insertChapter.ExecContext(ctx, mid, fmt.Sprintf("/m/%d/%d", mid, j+1), fmt.Sprintf("第%d话", j+1), float64(j+1), chCount-j, upMS, upMS+3600_000); err != nil {
				tb.Fatal(err)
			}
		}
		if i%10 == 1 {
			res, err := insertWork.ExecContext(ctx, u.ID)
			if err != nil {
				tb.Fatal(err)
			}
			wid, _ := res.LastInsertId()
			primaryID := model.MangaID(i)
			if _, err := insertMember.ExecContext(ctx, u.ID, wid, primaryID, 1); err != nil {
				tb.Fatal(err)
			}
			if _, err := insertMember.ExecContext(ctx, u.ID, wid, mid, 0); err != nil {
				tb.Fatal(err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return db, u.ID, at
}

func BenchmarkForecastsFullLibrary(b *testing.B) {
	if testing.Short() {
		b.Skip("skipping benchmark in short mode")
	}
	ctx := context.Background()
	for _, sc := range forecastBenchScales {
		b.Run(sc.name, func(b *testing.B) {
			db, uid, at := seedForecastBenchDB(b, sc)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, err := db.Forecasts(ctx, uid, 0, 0, at)
				if err != nil {
					b.Fatal(err)
				}
				if len(got) == 0 {
					b.Fatal("expected non-empty forecasts")
				}
			}
		})
	}
}
