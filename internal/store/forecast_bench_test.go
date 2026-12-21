package store

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/workch"
)

type forecastBenchScale struct {
	name     string
	manga    int
	chapters int
}

var forecastBenchScales = []forecastBenchScale{
	{name: "empty", manga: 0, chapters: 0},
	{name: "small", manga: 10, chapters: 20},
	{name: "typical", manga: 200, chapters: 100},
	{name: "stress", manga: 1000, chapters: 100},
}

func seedForecastBenchDB(tb testing.TB, sc forecastBenchScale) (*DB, model.UserID, model.MangaID, model.WorkID, time.Time) {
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
	if sc.manga == 0 {
		return db, u.ID, 0, 0, at
	}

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
	var firstManga model.MangaID
	var firstWork model.WorkID

	// 60% StatusOngoing, 20% StatusCompleted, 10% StatusOnHiatus, 10% StatusCancelled.
	// 20% of manga form dual-source works (pairs at i%10 == 0 and i%10 == 1) with a lagging secondary source.
	for i := 0; i < sc.manga; i++ {
		mid := model.MangaID(i + 1)
		if firstManga == 0 {
			firstManga = mid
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

	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return db, u.ID, firstManga, firstWork, at
}

// baselineFinish reproduces the unoptimized forecastCard.finish logic for
// exact equivalence testing against the optimized implementation.
func (c *forecastCard) baselineFinish(at time.Time) Forecast {
	u := workch.Unify(int(c.Primary), c.sources, nil)
	const maxIntervals = 8
	dates := make(map[model.MangaID][]time.Time, len(c.Predictions))
	for _, source := range c.sources {
		uLocal := workch.Unify(source.Manga, []workch.Source{source}, nil)
		if len(uLocal.Sequences) != 1 {
			continue
		}
		seq := uLocal.Sequences[0]
		var seenDays map[time.Time]bool
		for _, e := range slices.Backward(seq.Entries) {
			if e.Conflict != 0 || e.Match == workch.Ambiguous || !forecastKind(seq.Scheme, e.Key.Kind) {
				continue
			}
			r, ok := c.release(e.Versions)
			if !ok {
				continue
			}
			if len(dates[r.Manga]) == 0 {
				dates[r.Manga] = []time.Time{r.At}
				seenDays = map[time.Time]bool{}
				if !r.At.IsZero() {
					seenDays[releaseDay(r.At)] = true
				}
			} else if !r.At.IsZero() && !dates[r.Manga][0].IsZero() && len(dates[r.Manga]) <= maxIntervals && !seenDays[releaseDay(r.At)] {
				dates[r.Manga] = append(dates[r.Manga], r.At)
				seenDays[releaseDay(r.At)] = true
			}
		}
	}
	for _, seq := range u.Sequences {
		var history []Release
		for _, e := range slices.Backward(seq.Entries) {
			if e.Conflict != 0 || e.Match == workch.Ambiguous || !forecastKind(seq.Scheme, e.Key.Kind) {
				continue
			}
			if r, ok := c.release(e.Versions); ok {
				if !r.At.IsZero() && (len(history) == 0 || r.At.Before(history[len(history)-1].At)) {
					history = append(history, r)
				}
			}
		}
		slices.Reverse(history)
		c.History = append(c.History, history...)
	}
	slices.SortFunc(c.History, func(a, b Release) int { return a.At.Compare(b.At) })
	c.History = slices.CompactFunc(c.History, func(a, b Release) bool {
		return a.Chapter == b.Chapter && a.Manga == b.Manga
	})
	behind := make(map[model.MangaID]bool)
	if len(u.Sequences) == 1 {
		seq := u.Sequences[0]
		latest := 0
		tips := make(map[model.MangaID]int)
		for _, e := range seq.Entries {
			if e.Conflict != 0 || e.Match == workch.Ambiguous || !forecastKind(seq.Scheme, e.Key.Kind) {
				continue
			}
			latest++
			for _, v := range e.Versions {
				tips[model.MangaID(v.Manga)] = latest
			}
		}
		for mid, tip := range tips {
			behind[mid] = tip < latest
		}
	}
	for i := range c.Predictions {
		p := &c.Predictions[i]
		ts := dates[p.Manga]
		switch {
		case p.Reason != "":
			continue
		case behind[p.Manga]:
			p.Reason = "behind"
		case len(ts) == 0:
			p.Reason = "insufficient_samples"
		case ts[0].IsZero():
			p.Reason = "missing_date"
		default:
			p.estimate(ts, at)
		}
	}
	return c.Forecast
}

func baselineForecasts(ctx context.Context, db *DB, uid model.UserID, work model.WorkID, manga model.MangaID, at time.Time) ([]Forecast, error) {
	if work < 0 || manga < 0 || work != 0 && manga != 0 {
		return nil, model.ErrInvalid
	}
	members, args := shelfMembers, []any{uid}
	if work != 0 {
		members = `WITH members AS (
			SELECT work_id, manga_id AS mid, is_primary AS preferred
			FROM work_member WHERE user_id = ?1 AND work_id = ?2
		) `
		args = append(args, work)
	} else if manga != 0 {
		members = `WITH target AS (
			SELECT work_id FROM work_member WHERE user_id = ?1 AND manga_id = ?2
		), members AS (
			SELECT work_id, manga_id AS mid, is_primary AS preferred
			FROM work_member WHERE user_id = ?1 AND work_id = (SELECT work_id FROM target)
			UNION ALL SELECT 0, ?2, 1 WHERE NOT EXISTS (SELECT 1 FROM target)
		) `
		args = append(args, manga)
	}
	rows, err := db.r.QueryContext(ctx, members+`
		SELECT b.work_id, b.mid, b.preferred, m.source_id, m.title, m.status,
			coalesce(c.id, 0), coalesce(c.name, ''), coalesce(c.scanlator, ''),
			c.uploaded_at, coalesce(c.fetched_at, 0)
		FROM members b JOIN manga m ON m.id = b.mid
		LEFT JOIN chapter c ON c.manga_id = b.mid AND c.missing_since IS NULL
		ORDER BY b.work_id, b.mid, c.source_order DESC, c.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Forecast
	var card forecastCard
	var last model.MangaID
	for rows.Next() {
		var w model.WorkID
		var mid model.MangaID
		var preferred bool
		var source model.SourceID
		var title string
		var status model.MangaStatus
		var ch workch.Chapter
		var uploaded sql.NullInt64
		var fetched int64
		if err := rows.Scan(&w, &mid, &preferred, &source, &title, &status, &ch.ID, &ch.Name, &ch.Scanlator, &uploaded, &fetched); err != nil {
			return nil, err
		}
		if mid != last {
			if last != 0 && (w == 0 || w != card.Work) {
				out = append(out, card.baselineFinish(at))
				card = forecastCard{}
			}
			last = mid
			card.Work = w
			if preferred {
				card.Primary = mid
			}
			card.sources = append(card.sources, workch.Source{Manga: int(mid), Title: title})
			card.Predictions = append(card.Predictions, Prediction{Source: source, Manga: mid, Reason: forecastStatus(status)})
			if card.releases == nil {
				card.releases = make(map[int]Release)
			}
		}
		if ch.ID == 0 {
			continue
		}
		s := &card.sources[len(card.sources)-1]
		s.Chapters = append(s.Chapters, ch)
		r := Release{Source: source, Manga: mid, Chapter: model.ChapterID(ch.ID)}
		if uploaded.Valid {
			if fetched > 0 {
				uploaded.Int64 = min(uploaded.Int64, fetched)
			}
			r.At = fromMillis(uploaded.Int64)
			if r.At.After(at) {
				r.At = time.Time{}
			}
		}
		card.releases[ch.ID] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if last != 0 {
		out = append(out, card.baselineFinish(at))
	} else if work != 0 || manga != 0 {
		return nil, model.ErrNotFound
	}
	return out, nil
}

func TestForecastsOptimizedEquivalence(t *testing.T) {
	ctx := t.Context()
	for _, sc := range forecastBenchScales {
		t.Run(sc.name, func(t *testing.T) {
			db, uid, firstManga, firstWork, at := seedForecastBenchDB(t, sc)
			gotFull, err := db.Forecasts(ctx, uid, 0, 0, at)
			if err != nil {
				t.Fatal(err)
			}
			wantFull, err := baselineForecasts(ctx, db, uid, 0, 0, at)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotFull, wantFull) {
				t.Fatalf("full forecasts mismatch for %s", sc.name)
			}
			if firstManga != 0 {
				gotDetail, err := db.Forecasts(ctx, uid, 0, firstManga, at)
				if err != nil {
					t.Fatal(err)
				}
				wantDetail, err := baselineForecasts(ctx, db, uid, 0, firstManga, at)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(gotDetail, wantDetail) {
					t.Fatalf("detail manga forecast mismatch for %s", sc.name)
				}
			}
			if firstWork != 0 {
				gotWork, err := db.Forecasts(ctx, uid, firstWork, 0, at)
				if err != nil {
					t.Fatal(err)
				}
				wantWork, err := baselineForecasts(ctx, db, uid, firstWork, 0, at)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(gotWork, wantWork) {
					t.Fatalf("detail work forecast mismatch for %s", sc.name)
				}
			}

			// Verify LibraryItemsByIDs matches filtered LibraryItems (including duplicates and unknown IDs).
			allItems, err := db.LibraryItems(ctx, uid)
			if err != nil {
				t.Fatal(err)
			}
			if empty, err := db.LibraryItemsByIDs(ctx, uid, nil); err != nil || len(empty) != 0 {
				t.Fatalf("LibraryItemsByIDs(nil) = %+v, %v", empty, err)
			}
			if len(allItems) > 0 {
				queryIDs := []model.MangaID{allItems[0].MangaID, allItems[len(allItems)-1].MangaID, allItems[0].MangaID, 999999}
				wantSet := map[model.MangaID]bool{allItems[0].MangaID: true, allItems[len(allItems)-1].MangaID: true}
				var wantItems []LibraryItem
				for _, it := range allItems {
					if wantSet[it.MangaID] {
						wantItems = append(wantItems, it)
					}
				}
				gotItems, err := db.LibraryItemsByIDs(ctx, uid, queryIDs)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(gotItems, wantItems) {
					t.Fatalf("LibraryItemsByIDs mismatch for %s:\ngot:  %+v\nwant: %+v", sc.name, gotItems, wantItems)
				}
			}
		})
	}

	// Verify multi-source work mixing a terminal source and an ongoing source.
	t.Run("mixed_terminal_and_ongoing_work", func(t *testing.T) {
		f := newFixture(t)
		src2, err := f.db.UpsertSource(ctx, model.Source{Key: "second-mix", Kind: model.SourcePlugin, Name: "Second Mix", Lang: "zh"})
		if err != nil {
			t.Fatal(err)
		}
		b := addWorkManga(t, f.db, src2, "/second-mix")
		if err := f.db.UpdateMangaDetails(ctx, f.manga, model.MangaInfo{Title: "Primary Completed", Status: model.StatusCompleted}); err != nil {
			t.Fatal(err)
		}
		if err := f.db.UpdateMangaDetails(ctx, b, model.MangaInfo{Title: "Secondary Ongoing", Status: model.StatusOngoing}); err != nil {
			t.Fatal(err)
		}
		forecastSync(t, f, f.manga, forecastChapters(0, 7, 14, 21, 28))
		forecastSync(t, f, b, forecastChapters(2, 9, 16, 23, 30))
		w := createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
		at := forecastEpoch.AddDate(0, 0, 32)

		got, err := f.db.Forecasts(ctx, f.alice, w.ID, 0, at)
		if err != nil {
			t.Fatal(err)
		}
		want, err := baselineForecasts(ctx, f.db, f.alice, w.ID, 0, at)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("mixed terminal+ongoing work mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
	})
}

func BenchmarkForecastsFullLibrary(b *testing.B) {
	ctx := context.Background()
	for _, sc := range forecastBenchScales {
		b.Run(sc.name, func(b *testing.B) {
			db, uid, _, _, at := seedForecastBenchDB(b, sc)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, err := db.Forecasts(ctx, uid, 0, 0, at)
				if err != nil {
					b.Fatal(err)
				}
				if sc.manga > 0 && len(got) == 0 {
					b.Fatal("expected non-empty forecasts")
				}
			}
		})
	}
}
