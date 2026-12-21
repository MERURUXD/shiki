package settings

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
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
	{name: "empty", manga: 0, chapters: 0},
	{name: "small", manga: 10, chapters: 20},
	{name: "typical", manga: 200, chapters: 100},
	{name: "stress", manga: 1000, chapters: 100},
}

func seedForecastCheckBench(tb testing.TB, sc forecastCheckBenchScale) (*store.DB, *Service, model.UserID, model.MangaID, model.WorkID, model.MangaID, time.Time) {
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
	var firstWork model.WorkID

	for i := 0; i < sc.manga; i++ {
		mid := model.MangaID(i + 1)
		if i == 2 || (sc.manga < 3 && targetManga == 0) {
			targetManga = mid // standalone ongoing manga when sc.manga >= 3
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
			if firstWork == 0 {
				firstWork = model.WorkID(wid)
			}
			primaryID := model.MangaID(i)
			if _, err := insertMember.ExecContext(ctx, u.ID, wid, primaryID, 1); err != nil {
				tb.Fatal(err)
			}
			if _, err := insertMember.ExecContext(ctx, u.ID, wid, mid, 0); err != nil {
				tb.Fatal(err)
			}
		}
	}

	// Add one uncollected manga (not in library_entry) for detail queries.
	uncollectedID := model.MangaID(sc.manga + 1)
	if _, err := insertManga.ExecContext(ctx, uncollectedID, srcA, "/m/uncollected", "Uncollected", model.StatusOngoing, base.UnixMilli(), fetchedMS); err != nil {
		tb.Fatal(err)
	}
	for j := 0; j < max(sc.chapters, 5); j++ {
		upMS := base.AddDate(0, 0, j*7).UnixMilli()
		if _, err := insertChapter.ExecContext(ctx, uncollectedID, fmt.Sprintf("/m/uncollected/%d", j+1), fmt.Sprintf("第%d话", j+1), float64(j+1), max(sc.chapters, 5)-j, upMS, upMS+3600_000); err != nil {
			tb.Fatal(err)
		}
	}

	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	if targetManga == 0 {
		targetManga = uncollectedID
	}
	return db, svc, u.ID, targetManga, firstWork, uncollectedID, at
}

func baselineForecastChecks(ctx context.Context, s *Service, uid model.UserID, forecasts []store.Forecast, at time.Time) (map[model.MangaID]time.Time, error) {
	period := s.Server().LibraryUpdateInterval()
	if period <= 0 || len(forecasts) == 0 {
		return nil, nil
	}
	run, ok, err := s.db.TaskRun(ctx, "library.update")
	if err != nil {
		return nil, err
	}
	tick := at
	if ok && run.Add(period).After(at) {
		tick = run.Add(period)
	}
	u, err := s.User(ctx, uid)
	if err != nil {
		return nil, err
	}
	cats, err := s.db.Categories(ctx, uid)
	if err != nil {
		return nil, err
	}
	items, err := s.db.LibraryItems(ctx, uid)
	if err != nil {
		return nil, err
	}
	ids, _ := u.UpdateTargets(items, cats, nil)
	var due map[model.MangaID]time.Time
	if u.SmartUpdates && len(ids) > 0 {
		last := make(map[model.MangaID]time.Time, len(items))
		for _, it := range items {
			last[it.MangaID] = it.Manga.FetchedAt
		}
		due = make(map[model.MangaID]time.Time)
		for _, f := range forecasts {
			for _, p := range f.Predictions {
				due[p.Manga] = checkAfter(p, last[p.Manga], at)
			}
		}
	}
	sources, err := s.db.Sources(ctx)
	if err != nil {
		return nil, err
	}
	installed := make(map[model.SourceID]bool, len(sources))
	for _, src := range sources {
		installed[src.ID] = src.PluginID != ""
	}
	next := make(map[model.MangaID]time.Time, len(ids))
	for _, id := range ids {
		next[id] = tick
		if due[id].After(tick) {
			next[id] = tick.Add(((due[id].Sub(tick)-1)/period + 1) * period)
		}
	}
	for _, f := range forecasts {
		for _, p := range f.Predictions {
			if !installed[p.Source] {
				delete(next, p.Manga)
			}
		}
	}
	// Restrict baseline map to target manga IDs present in forecasts to match
	// what HTTP callers read (checks[p.Manga]).
	targetSet := make(map[model.MangaID]bool)
	for _, f := range forecasts {
		for _, p := range f.Predictions {
			targetSet[p.Manga] = true
		}
	}
	filtered := make(map[model.MangaID]time.Time)
	for id, t := range next {
		if targetSet[id] {
			filtered[id] = t
		}
	}
	return filtered, nil
}

func TestForecastChecksOptimizedEquivalence(t *testing.T) {
	ctx := t.Context()
	for _, sc := range forecastCheckBenchScales {
		t.Run(sc.name, func(t *testing.T) {
			db, svc, uid, targetManga, firstWork, uncollectedID, at := seedForecastCheckBench(t, sc)

			// 1. Full library forecasts
			fullForecasts, err := db.Forecasts(ctx, uid, 0, 0, at)
			if err != nil {
				t.Fatal(err)
			}
			gotFull, err := svc.ForecastChecks(ctx, uid, fullForecasts, at)
			if err != nil {
				t.Fatal(err)
			}
			wantFull, err := baselineForecastChecks(ctx, svc, uid, fullForecasts, at)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotFull, wantFull) {
				t.Fatalf("full ForecastChecks mismatch for %s:\ngot:  %v\nwant: %v", sc.name, gotFull, wantFull)
			}

			// 2. Single manga detail forecasts
			detailForecasts, err := db.Forecasts(ctx, uid, 0, targetManga, at)
			if err != nil {
				t.Fatal(err)
			}
			gotDetail, err := svc.ForecastChecks(ctx, uid, detailForecasts, at)
			if err != nil {
				t.Fatal(err)
			}
			wantDetail, err := baselineForecastChecks(ctx, svc, uid, detailForecasts, at)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotDetail, wantDetail) {
				t.Fatalf("detail ForecastChecks mismatch for %s:\ngot:  %v\nwant: %v", sc.name, gotDetail, wantDetail)
			}

			// 3. Dual-source work detail forecasts
			if firstWork != 0 {
				workForecasts, err := db.Forecasts(ctx, uid, firstWork, 0, at)
				if err != nil {
					t.Fatal(err)
				}
				gotWork, err := svc.ForecastChecks(ctx, uid, workForecasts, at)
				if err != nil {
					t.Fatal(err)
				}
				wantWork, err := baselineForecastChecks(ctx, svc, uid, workForecasts, at)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(gotWork, wantWork) {
					t.Fatalf("work ForecastChecks mismatch for %s:\ngot:  %v\nwant: %v", sc.name, gotWork, wantWork)
				}
			}

			// 4. Uncollected manga detail forecasts (not in library_entry)
			uncolForecasts, err := db.Forecasts(ctx, uid, 0, uncollectedID, at)
			if err != nil {
				t.Fatal(err)
			}
			gotUncol, err := svc.ForecastChecks(ctx, uid, uncolForecasts, at)
			if err != nil {
				t.Fatal(err)
			}
			wantUncol, err := baselineForecastChecks(ctx, svc, uid, uncolForecasts, at)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotUncol, wantUncol) || len(gotUncol) != 0 {
				t.Fatalf("uncollected ForecastChecks mismatch for %s: got=%v want=%v", sc.name, gotUncol, wantUncol)
			}

			// 5. Scheduled full-library check (forecasts == nil path)
			sched, err := svc.scheduledFor(ctx, uid, at)
			if err != nil {
				t.Fatal(err)
			}
			if sc.manga == 0 && len(sched) != 0 {
				t.Fatalf("expected empty scheduledFor for empty library, got %v", sched)
			}
		})
	}
}

func BenchmarkForecastDetailChecks(b *testing.B) {
	ctx := context.Background()
	for _, sc := range forecastCheckBenchScales {
		b.Run(sc.name, func(b *testing.B) {
			db, svc, uid, targetManga, _, _, at := seedForecastCheckBench(b, sc)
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
				if sc.manga > 0 && checks[targetManga].IsZero() {
					b.Fatalf("expected non-zero next check for manga %d", targetManga)
				}
			}
		})
	}
}
