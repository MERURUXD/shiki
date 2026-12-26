package store

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

type workMarksBenchSeed struct {
	uid            model.UserID
	ungroupedManga []model.MangaID
	groupedWorks   []model.WorkID
	groupedPrimary map[model.WorkID]model.MangaID
	allMangaCount  int
}

func seedWorkMarksBench(tb testing.TB, db *DB, markedManga int) workMarksBenchSeed {
	tb.Helper()
	ctx := context.Background()
	u, err := db.CreateUser(ctx, "bench-user", model.RoleUser, "hash")
	if err != nil {
		tb.Fatal(err)
	}
	uid := u.ID
	totalManga := max(markedManga, 1)

	if _, err := db.w.ExecContext(ctx, `INSERT INTO source (id, key, kind, name) VALUES (1, 'bench-src', 'plugin', 'Bench Source')`); err != nil {
		tb.Fatal(err)
	}
	if _, err := db.w.ExecContext(ctx, fmt.Sprintf(`WITH RECURSIVE m(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM m WHERE i < %d)
		INSERT INTO manga (id, source_id, url, title, created_at)
		SELECT i, 1, '/bench/' || i, 'Bench Manga ' || i, 1700000000000 FROM m`, totalManga)); err != nil {
		tb.Fatal(err)
	}

	seed := workMarksBenchSeed{
		uid:            uid,
		groupedPrimary: make(map[model.WorkID]model.MangaID),
		allMangaCount:  totalManga,
	}

	if markedManga == 0 {
		seed.ungroupedManga = []model.MangaID{1}
		return seed
	}

	// Put first half of manga in library so both category_manga and category_external_manga are exercised.
	libCount := max(markedManga/2, 1)
	if _, err := db.w.ExecContext(ctx, fmt.Sprintf(`WITH RECURSIVE m(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM m WHERE i < %d)
		INSERT INTO library_entry (user_id, manga_id, added_at)
		SELECT %d, i, 1700000000000 FROM m`, libCount, uid)); err != nil {
		tb.Fatal(err)
	}

	var favCat, laterCat model.CategoryID
	if err := db.w.QueryRowContext(ctx, `SELECT id FROM category WHERE user_id = ? AND preset_key = 'favorite'`, uid).Scan(&favCat); err != nil {
		tb.Fatal(err)
	}
	if err := db.w.QueryRowContext(ctx, `SELECT id FROM category WHERE user_id = ? AND preset_key = 'later'`, uid).Scan(&laterCat); err != nil {
		tb.Fatal(err)
	}

	// Group ~20% of manga into 2-member works, leaving ~80% ungrouped.
	numWorks := markedManga / 10
	groupedEnd := numWorks * 2
	tx, err := db.w.BeginTx(ctx, nil)
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()

	for w := 1; w <= numWorks; w++ {
		wid := model.WorkID(w)
		m1 := model.MangaID(2*w - 1)
		m2 := model.MangaID(2 * w)
		if _, err := tx.ExecContext(ctx, `INSERT INTO work (id, user_id, revision) VALUES (?, ?, 1)`, wid, uid); err != nil {
			tb.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO work_member (user_id, work_id, manga_id, is_primary) VALUES (?, ?, ?, 1), (?, ?, ?, 0)`,
			uid, wid, m1, uid, wid, m2); err != nil {
			tb.Fatal(err)
		}
		nsfw := "0"
		if w%2 == 0 {
			nsfw = "1"
		}
		val := fmt.Sprintf(`{"nsfw":%q,"tags":"{\"add\":[\"Tag%d\"],\"hide\":[]}"}`, nsfw, w%20)
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'global', 0, ?, ?)`,
			uid, workMarkKey(wid), val); err != nil {
			tb.Fatal(err)
		}
		seed.groupedWorks = append(seed.groupedWorks, wid)
		seed.groupedPrimary[wid] = m1
	}

	for i := 1; i <= markedManga; i++ {
		mid := model.MangaID(i)
		inLib := i <= libCount
		table := "category_external_manga"
		if inLib {
			table = "category_manga"
		}
		if i%2 == 1 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+` (user_id, category_id, manga_id, added_at) VALUES (?, ?, ?, ?)`,
				uid, favCat, mid, int64(1700000000000+i)); err != nil {
				tb.Fatal(err)
			}
		}
		if i%3 == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+` (user_id, category_id, manga_id, added_at) VALUES (?, ?, ?, ?)`,
				uid, laterCat, mid, int64(1700000000000+i)); err != nil {
				tb.Fatal(err)
			}
		}
		if i > groupedEnd {
			seed.ungroupedManga = append(seed.ungroupedManga, mid)
			nsfw := "0"
			if i%4 == 0 {
				nsfw = "1"
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'global', 0, ?, ?)`,
				uid, legacyWorkMarkKey("nsfw", mid), nsfw); err != nil {
				tb.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'global', 0, ?, ?)`,
				uid, legacyWorkMarkKey("tags", mid), fmt.Sprintf(`{"add":["Tag%d"],"hide":[]}`, i%20)); err != nil {
				tb.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return seed
}

func BenchmarkSetWorkMarks(b *testing.B) {
	scenarios := []struct {
		name        string
		markedManga int
		edits       int
	}{
		{name: "M0_E1", markedManga: 0, edits: 1},
		{name: "M10_E1", markedManga: 10, edits: 1},
		{name: "M500_E1", markedManga: 500, edits: 1},
		{name: "M500_E20", markedManga: 500, edits: 20},
		{name: "M3000_E1", markedManga: 3000, edits: 1},
		{name: "M3000_E100", markedManga: 3000, edits: 100},
	}

	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			ctx := context.Background()
			db, err := Open(ctx, b.TempDir()+"/shiki.db")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { db.Close() })
			seed := seedWorkMarksBench(b, db, sc.markedManga)

			// Build two alternating batches so every iteration actually writes.
			type target struct {
				mid     model.MangaID
				wid     model.WorkID
				feature string
				valA    string
				valB    string
			}
			targets := make([]target, 0, sc.edits)
			if sc.edits == 1 {
				mid := seed.ungroupedManga[0]
				initVal := ""
				if sc.markedManga > 0 {
					initVal = "0"
					if int(mid)%4 == 0 {
						initVal = "1"
					}
				}
				nextVal := "1"
				if initVal == "1" {
					nextVal = "0"
				}
				targets = append(targets, target{mid: mid, wid: 0, feature: "nsfw", valA: nextVal, valB: initVal})
			} else {
				// Mix grouped works and ungrouped manga across all 4 features.
				workEdits := min(len(seed.groupedWorks), sc.edits/4)
				for i := range workEdits {
					wid := seed.groupedWorks[i]
					mid := seed.groupedPrimary[wid]
					initVal := "0"
					if int(wid)%2 == 0 {
						initVal = "1"
					}
					nextVal := "1"
					if initVal == "1" {
						nextVal = "0"
					}
					targets = append(targets, target{mid: mid, wid: wid, feature: "nsfw", valA: nextVal, valB: initVal})
				}
				for i := 0; len(targets) < sc.edits; i++ {
					mid := seed.ungroupedManga[i%len(seed.ungroupedManga)]
					switch i % 3 {
					case 0:
						initVal := "0"
						if int(mid)%4 == 0 {
							initVal = "1"
						}
						nextVal := "1"
						if initVal == "1" {
							nextVal = "0"
						}
						targets = append(targets, target{mid: mid, wid: 0, feature: "nsfw", valA: nextVal, valB: initVal})
					case 1:
						initVal := fmt.Sprintf(`{"add":["Tag%d"],"hide":[]}`, int(mid)%20)
						nextVal := fmt.Sprintf(`{"add":["Tag%d","Extra"],"hide":[]}`, int(mid)%20)
						targets = append(targets, target{mid: mid, wid: 0, feature: "tags", valA: nextVal, valB: initVal})
					case 2:
						initVal := ""
						if int(mid)%2 == 1 {
							initVal = strconv.FormatInt(int64(1700000000000+int(mid)), 10)
						}
						nextVal := strconv.FormatInt(int64(1800000000000+int(mid)), 10)
						targets = append(targets, target{mid: mid, wid: 0, feature: "favorite", valA: nextVal, valB: initVal})
					}
				}
			}

			batchA := make([]WorkMarkEdit, len(targets))
			batchB := make([]WorkMarkEdit, len(targets))
			for i, t := range targets {
				batchA[i] = WorkMarkEdit{MangaID: t.mid, WorkID: t.wid, Feature: t.feature, Previous: t.valB, Value: t.valA}
				batchB[i] = WorkMarkEdit{MangaID: t.mid, WorkID: t.wid, Feature: t.feature, Previous: t.valA, Value: t.valB}
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				batch := batchA
				if i%2 == 1 {
					batch = batchB
				}
				changed, err := db.SetWorkMarks(ctx, seed.uid, batch)
				if err != nil {
					b.Fatal(err)
				}
				if !changed {
					b.Fatal("expected changed = true")
				}
			}
		})
	}
}

func BenchmarkListMetaTargeted(b *testing.B) {
	scenarios := []struct {
		name        string
		markedManga int
		keys        int
	}{
		{name: "M10_K5", markedManga: 10, keys: 5},
		{name: "M500_K5", markedManga: 500, keys: 5},
		{name: "M3000_K10", markedManga: 3000, keys: 10},
	}

	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			ctx := context.Background()
			db, err := Open(ctx, b.TempDir()+"/shiki.db")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { db.Close() })
			seed := seedWorkMarksBench(b, db, sc.markedManga)

			keys := make([]string, 0, sc.keys)
			for i := 0; i < len(seed.groupedWorks) && len(keys) < sc.keys/2; i++ {
				keys = append(keys, workMarkKey(seed.groupedWorks[i]))
			}
			for i := 0; len(keys) < sc.keys; i++ {
				mid := seed.ungroupedManga[i%len(seed.ungroupedManga)]
				switch i % 3 {
				case 0:
					keys = append(keys, legacyWorkMarkKey("favorite", mid))
				case 1:
					keys = append(keys, legacyWorkMarkKey("later", mid))
				case 2:
					keys = append(keys, legacyWorkMarkKey("nsfw", mid))
				}
			}
			filter := MetaFilter{Scope: model.MetaGlobal, Keys: keys}

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, err := db.ListMeta(ctx, seed.uid, filter)
				if err != nil {
					b.Fatal(err)
				}
				if len(got) == 0 {
					b.Fatal("expected non-empty meta result")
				}
			}
		})
	}
}
