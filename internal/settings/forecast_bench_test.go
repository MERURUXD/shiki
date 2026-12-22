package settings

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
	_ "modernc.org/sqlite"
)

type forecastCheckBenchScale struct {
	name     string
	manga    int
	chapters int
}

var forecastCheckBenchScales = []forecastCheckBenchScale{
	{name: "small", manga: 10, chapters: 20},
	{name: "typical", manga: 200, chapters: 100},
}

func seedForecastCheckBench(tb testing.TB, sc forecastCheckBenchScale) (*store.DB, *Service, model.UserID, model.MangaID, time.Time) {
	tb.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(tb.TempDir(), "shiki.db")
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { db.Close() })

	svc, err := Open(ctx, db, nil)
	if err != nil {
		tb.Fatal(err)
	}
	u, err := db.EnsureLocalUser(ctx)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := svc.UpdateServer(ctx, func(s *Server) { s.LibraryUpdateIntervalHours = 6 }); err != nil {
		tb.Fatal(err)
	}
	if _, err := svc.UpdateUser(ctx, u.ID, func(usr *User) {
		usr.UpdateSkipUnread = false
		usr.UpdateSkipUnstarted = false
		usr.SmartUpdates = true
	}); err != nil {
		tb.Fatal(err)
	}
	if _, err := db.InstallPlugin(ctx, store.PluginRecord{ID: "bench", Version: "1.0.0"}, []store.PluginSource{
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
	if err := db.SetTaskRun(ctx, "library.update", at.Add(-time.Hour)); err != nil {
		tb.Fatal(err)
	}

	raw, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		tb.Fatal(err)
	}
	defer raw.Close()

	tx, err := raw.BeginTx(ctx, nil)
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
	var targetManga model.MangaID

	for i := 0; i < sc.manga; i++ {
		mid := model.MangaID(i + 1)
		if i == 2 {
			targetManga = mid // standalone ongoing manga
		}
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
				chCount -= 2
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
	return db, svc, u.ID, targetManga, at
}

func BenchmarkForecastDetailChecks(b *testing.B) {
	if testing.Short() {
		b.Skip("skipping benchmark in short mode")
	}
	ctx := context.Background()
	for _, sc := range forecastCheckBenchScales {
		b.Run(sc.name, func(b *testing.B) {
			db, svc, uid, targetManga, at := seedForecastCheckBench(b, sc)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				forecasts, err := db.Forecasts(ctx, uid, 0, targetManga, at)
				if err != nil {
					b.Fatal(err)
				}
				checks, err := svc.ForecastChecks(ctx, uid, forecasts, at)
				if err != nil {
					b.Fatal(err)
				}
				if checks[targetManga].IsZero() {
					b.Fatalf("expected non-zero next check for manga %d", targetManga)
				}
			}
		})
	}
}
