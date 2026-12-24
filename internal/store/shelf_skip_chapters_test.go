package store

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

type syntheticShelfEnv struct {
	db             *DB
	uid            model.UserID
	firstMangaID   model.MangaID
	firstChapterID model.ChapterID
	mixedShelfID   int64
}

// seedSyntheticShelfLibrary builds a synthetic SQLite library with the given
// number of works and chapters per work. When mixed is false, all valid user
// shelves (plus the default system NSFW shelf) use only metadata/client rules;
// an invalid shelf containing a chapter-dependent rule is also included to
// verify it does not trigger chapter scans. When mixed is true, an additional
// valid shelf using chapter-dependent rules is saved.
func seedSyntheticShelfLibrary(tb testing.TB, works, chaptersPerWork int, mixed bool) syntheticShelfEnv {
	tb.Helper()
	ctx := context.Background()
	db := openTest(tb)

	user, err := db.CreateUser(ctx, "synth-reader", model.RoleUser, "pw-hash")
	if err != nil {
		tb.Fatal(err)
	}
	srcA, err := db.UpsertSource(ctx, model.Source{
		Key:  "synth-src-a",
		Kind: model.SourcePlugin,
		Name: "Synth A",
		Lang: "en",
	})
	if err != nil {
		tb.Fatal(err)
	}
	srcB, err := db.UpsertSource(ctx, model.Source{
		Key:           "synth-src-b",
		Kind:          model.SourcePlugin,
		Name:          "Synth B",
		Lang:          "ja",
		ContentRating: "adult",
	})
	if err != nil {
		tb.Fatal(err)
	}
	catMain, err := db.CreateCategory(ctx, user.ID, "Synth Main")
	if err != nil {
		tb.Fatal(err)
	}
	catTemp, err := db.CreateCategory(ctx, user.ID, "Synth Deleted")
	if err != nil {
		tb.Fatal(err)
	}

	nowMs := time.Now().UnixMilli()
	oldReadMs := time.Now().Add(-72 * time.Hour).UnixMilli()
	recentFetchMs := time.Now().Add(-24 * time.Hour).UnixMilli()

	var firstManga model.MangaID
	var firstChapter model.ChapterID

	if works > 0 {
		err = db.tx(ctx, func(tx *sql.Tx) error {
			insertManga, err := tx.PrepareContext(ctx, `
				INSERT INTO manga (source_id, url, title, author, genres, initialized, created_at, fetched_at)
				VALUES (?, ?, ?, ?, ?, 1, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertManga.Close()

			insertLib, err := tx.PrepareContext(ctx, `
				INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertLib.Close()

			insertCat, err := tx.PrepareContext(ctx, `
				INSERT INTO category_manga (user_id, category_id, manga_id) VALUES (?, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertCat.Close()

			insertMeta, err := tx.PrepareContext(ctx, `
				INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'global', 0, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertMeta.Close()

			insertChapters, err := tx.PrepareContext(ctx, `
				WITH RECURSIVE seq(c) AS (
					SELECT 0
					UNION ALL
					SELECT c + 1 FROM seq WHERE c + 1 < ?
				)
				INSERT INTO chapter (manga_id, url, name, scanlator, number, source_order, fetched_at)
				SELECT ?, '/synth/work-' || ? || '/ch-' || (c + 1), 'Ch. ' || (c + 1), 'SynthScan', CAST(c + 1 AS REAL), ? - c, ?
				FROM seq`)
			if err != nil {
				return err
			}
			defer insertChapters.Close()

			insertState, err := tx.PrepareContext(ctx, `
				INSERT INTO chapter_state (user_id, chapter_id, read, last_page, last_read_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertState.Close()

			insertDownload, err := tx.PrepareContext(ctx, `
				INSERT INTO download (chapter_id, state, position, file, pages, size, queued_at, completed_at)
				VALUES (?, 'done', ?, ?, 12, 1024, ?, ?)`)
			if err != nil {
				return err
			}
			defer insertDownload.Close()

			authors := []string{"Synth Author A", "Synth Author B", "Synth Author C", "Synth Author D"}
			genresList := []string{
				`["Adventure","Fantasy"]`,
				`["Drama","Mystery"]`,
				`["Comedy","Slice of Life"]`,
				`["Sci-Fi","Action"]`,
			}

			for i := range works {
				src := srcA
				if i%5 == 0 {
					src = srcB
				}
				res, err := insertManga.ExecContext(ctx,
					src,
					fmt.Sprintf("/synth/work-%d", i),
					fmt.Sprintf("Synthetic Work %d", i),
					authors[i%len(authors)],
					genresList[i%len(genresList)],
					nowMs,
					recentFetchMs,
				)
				if err != nil {
					return err
				}
				midInt, err := res.LastInsertId()
				if err != nil {
					return err
				}
				mid := model.MangaID(midInt)
				if firstManga == 0 {
					firstManga = mid
				}
				if _, err := insertLib.ExecContext(ctx, user.ID, mid, nowMs); err != nil {
					return err
				}
				if i%2 == 0 {
					if _, err := insertCat.ExecContext(ctx, user.ID, catMain.ID, mid); err != nil {
						return err
					}
				}
				if i%3 == 0 {
					if _, err := insertMeta.ExecContext(ctx, user.ID, legacyWorkMarkKey("favorite", mid), "1"); err != nil {
						return err
					}
				}
				if i%4 == 0 {
					if _, err := insertMeta.ExecContext(ctx, user.ID, legacyWorkMarkKey("later", mid), "1"); err != nil {
						return err
					}
				}
				if i%6 == 0 {
					if _, err := insertMeta.ExecContext(ctx, user.ID, legacyWorkMarkKey("tags", mid), `{"add":["SynthPick"]}`); err != nil {
						return err
					}
				}
				if chaptersPerWork > 0 {
					chRes, err := insertChapters.ExecContext(ctx, chaptersPerWork, mid, i, chaptersPerWork, recentFetchMs)
					if err != nil {
						return err
					}
					lastCID, err := chRes.LastInsertId()
					if err != nil {
						return err
					}
					c0 := model.ChapterID(lastCID - int64(chaptersPerWork) + 1)
					if firstChapter == 0 {
						firstChapter = c0
					}
					// Mark the first chapter read on every other work, and download the first two chapters on every third work.
					if i%2 == 0 {
						if _, err := insertState.ExecContext(ctx, user.ID, c0, 1, 10, oldReadMs, oldReadMs); err != nil {
							return err
						}
					}
					if i%3 == 0 {
						for c := range min(2, chaptersPerWork) {
							if _, err := insertDownload.ExecContext(ctx, c0+model.ChapterID(c), i*chaptersPerWork+c, fmt.Sprintf("synth-%d-%d.cbz", i, c), nowMs, nowMs); err != nil {
								return err
							}
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			tb.Fatal(err)
		}
	}

	// Pure metadata + client-only shelves.
	metaShelfA, err := db.SaveShelf(ctx, user.ID, Shelf{
		Name:     "Synth Favorites & Fantasy",
		Position: 1,
		Match:    "all",
		Rules: []ShelfRule{
			{Field: "category", Op: "is", Number: int64(catMain.ID)},
			{Field: "source", Op: "is", Number: int64(srcA)},
			{Field: "genre", Op: "is", Text: "fantasy"},
			{Field: "favorite", Op: "is"},
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := db.SaveShelf(ctx, user.ID, Shelf{
		Name:     "Synth Author & Tag & Client",
		Position: 2,
		Match:    "any",
		Rules: []ShelfRule{
			{Field: "author", Op: "is", Text: "Synth Author B"},
			{Field: "tag", Op: "is", Text: "SynthPick"},
			{Field: "later", Op: "is"},
			{Field: "estimatedMinutes", Op: "lte", Number: 25},
		},
	}); err != nil {
		tb.Fatal(err)
	}

	// Save a shelf referencing catTemp + a chapter rule, then delete catTemp so
	// the shelf becomes InvalidCategory == true.
	if _, err := db.SaveShelf(ctx, user.ID, Shelf{
		Name:     "Synth Invalid Chapter Shelf",
		Position: 3,
		Match:    "all",
		Rules: []ShelfRule{
			{Field: "category", Op: "is", Number: int64(catTemp.ID)},
			{Field: "unread", Op: "gte", Number: 3},
		},
	}); err != nil {
		tb.Fatal(err)
	}
	if err := db.DeleteCategory(ctx, user.ID, catTemp.ID); err != nil {
		tb.Fatal(err)
	}

	if firstManga != 0 {
		if err := db.SetShelfOverrides(ctx, user.ID, metaShelfA.ID, []model.MangaID{firstManga}, ShelfInclude); err != nil {
			tb.Fatal(err)
		}
	}

	var mixedShelfID int64
	if mixed {
		mixedShelfID = addSyntheticMixedShelves(tb, db, user.ID)
	}

	return syntheticShelfEnv{
		db:             db,
		uid:            user.ID,
		firstMangaID:   firstManga,
		firstChapterID: firstChapter,
		mixedShelfID:   mixedShelfID,
	}
}

func TestShelvesNeedChapters(t *testing.T) {
	t.Parallel()
	metadataRules := []ShelfRule{
		{Field: "category", Op: "is", Number: 1},
		{Field: "source", Op: "is", Number: 2},
		{Field: "author", Op: "is", Text: "Synth Author"},
		{Field: "tag", Op: "is", Text: "SynthTag"},
		{Field: "genre", Op: "is", Text: "Drama"},
		{Field: "favorite", Op: "is"},
		{Field: "later", Op: "isNot"},
		{Field: "nsfw", Op: "is"},
		{Field: "estimatedMinutes", Op: "lte", Number: 30},
	}
	for _, r := range metadataRules {
		if shelfRuleNeedsChapters(r.Field) {
			t.Errorf("shelfRuleNeedsChapters(%q) = true, want false", r.Field)
		}
		s := Shelf{Name: "Meta " + r.Field, Match: "all", Rules: []ShelfRule{r}}
		if shelvesNeedChapters([]Shelf{s}) {
			t.Errorf("shelvesNeedChapters([%s]) = true, want false", r.Field)
		}
	}

	chapterRules := []ShelfRule{
		{Field: "started", Op: "is"},
		{Field: "lastReadDays", Op: "lte", Number: 7},
		{Field: "updatedDays", Op: "lte", Number: 14},
		{Field: "unread", Op: "gte", Number: 1},
		{Field: "downloaded", Op: "gte", Number: 1},
		{Field: "downloadedUnread", Op: "eq", Number: 0},
	}
	for _, r := range chapterRules {
		if !shelfRuleNeedsChapters(r.Field) {
			t.Errorf("shelfRuleNeedsChapters(%q) = false, want true", r.Field)
		}
		s := Shelf{Name: "Chapter " + r.Field, Match: "all", Rules: []ShelfRule{r}}
		if !shelvesNeedChapters([]Shelf{s}) {
			t.Errorf("shelvesNeedChapters([%s]) = false, want true", r.Field)
		}
	}

	// Unknown / future rule fields must conservatively require chapters.
	for _, field := range []string{"", "futureChapterMetric", "unknown"} {
		if !shelfRuleNeedsChapters(field) {
			t.Errorf("shelfRuleNeedsChapters(%q) = false, want true (conservative fallback)", field)
		}
	}

	// Empty shelf list needs no chapters.
	if shelvesNeedChapters(nil) || shelvesNeedChapters([]Shelf{}) {
		t.Error("shelvesNeedChapters(empty) = true, want false")
	}

	// Invalid shelves (InvalidCategory or validateShelf failure) do not trigger chapter scans.
	invalidShelves := []Shelf{
		{
			Name:            "Invalid category with chapter rule",
			Match:           "all",
			InvalidCategory: true,
			Rules:           []ShelfRule{{Field: "unread", Op: "gte", Number: 1}},
		},
		{
			Name:  "", // fails validateShelf
			Match: "all",
			Rules: []ShelfRule{{Field: "started", Op: "is"}},
		},
		{
			Name:  "Invalid rule op",
			Match: "all",
			Rules: []ShelfRule{{Field: "unread", Op: "is"}}, // fails validateShelf
		},
	}
	if shelvesNeedChapters(invalidShelves) {
		t.Error("shelvesNeedChapters(invalid shelves only) = true, want false")
	}

	// Combination of valid metadata shelves + invalid chapter shelves -> false.
	validMeta := Shelf{Name: "All Meta", Match: "any", Rules: metadataRules}
	if shelvesNeedChapters(append([]Shelf{validMeta}, invalidShelves...)) {
		t.Error("shelvesNeedChapters(valid metadata + invalid chapter) = true, want false")
	}

	// Adding one valid chapter shelf flips result to true.
	validChapter := Shelf{Name: "Valid Chapter", Match: "all", Rules: []ShelfRule{{Field: "started", Op: "is"}}}
	if !shelvesNeedChapters([]Shelf{validMeta, invalidShelves[0], validChapter}) {
		t.Error("shelvesNeedChapters(with one valid chapter shelf) = false, want true")
	}
}

func TestShelvesMetadataOnlySkipsChapterScan(t *testing.T) {
	env := seedSyntheticShelfLibrary(t, 50, 50, false)
	ctx := context.Background()

	// Warm up statement caches once.
	if _, err := env.db.Shelves(ctx, env.uid); err != nil {
		t.Fatal(err)
	}

	allocs := testing.AllocsPerRun(5, func() {
		if _, err := env.db.Shelves(ctx, env.uid); err != nil {
			t.Fatal(err)
		}
	})
	// Scanning 50 works x 50 chapters (2,500 chapters) + workch.Unify allocates
	// >100k objects per call; skipping chapter loading keeps allocations well
	// below 15k for 50 works.
	const maxMetadataOnlyAllocs = 15_000
	if allocs > maxMetadataOnlyAllocs {
		t.Fatalf("metadata-only DB.Shelves allocated %.0f objects/op (want <= %d): chapter scan was not skipped", allocs, maxMetadataOnlyAllocs)
	}

	rules := []ShelfRule{{Field: "tag", Op: "is", Text: "Fantasy"}, {Field: "favorite", Op: "isNot"}}
	allocs = testing.AllocsPerRun(5, func() {
		if _, err := env.db.PreviewShelf(ctx, env.uid, 0, "any", rules); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > maxMetadataOnlyAllocs {
		t.Fatalf("metadata-only DB.PreviewShelf allocated %.0f objects/op (want <= %d): chapter scan was not skipped", allocs, maxMetadataOnlyAllocs)
	}
}

func addSyntheticMixedShelves(tb testing.TB, db *DB, uid model.UserID) int64 {
	tb.Helper()
	ctx := context.Background()
	if _, err := db.SaveShelf(ctx, uid, Shelf{
		Name:     "Synth Catch Up",
		Position: 4,
		Match:    "all",
		Rules: []ShelfRule{
			{Field: "started", Op: "is"},
			{Field: "unread", Op: "gte", Number: 1},
			{Field: "lastReadDays", Op: "lte", Number: 30},
			{Field: "updatedDays", Op: "lte", Number: 30},
			{Field: "downloaded", Op: "gte", Number: 0},
			{Field: "downloadedUnread", Op: "gte", Number: 0},
		},
	}); err != nil {
		tb.Fatal(err)
	}
	// Background-eligible chapter-dependent shelf (no downloaded/clientOnly rules)
	// so DB.DownloadWork evaluates chapter facts for ShelfMatch.
	bgShelf, err := db.SaveShelf(ctx, uid, Shelf{
		Name:     "Synth Background Catch Up",
		Position: 5,
		Match:    "all",
		Rules: []ShelfRule{
			{Field: "started", Op: "is"},
			{Field: "unread", Op: "gte", Number: 1},
			{Field: "lastReadDays", Op: "lte", Number: 30},
			{Field: "updatedDays", Op: "lte", Number: 30},
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return bgShelf.ID
}

func TestShelvesOptimizationEquivalence(t *testing.T) {
	t.Parallel()
	// Run the largest scale first so it overlaps with the rest of the package.
	scales := []struct {
		name     string
		works    int
		chapters int
	}{
		{name: "1000x100", works: 1000, chapters: 100},
		{name: "200x100", works: 200, chapters: 100},
		{name: "10x20", works: 10, chapters: 20},
		{name: "0x0", works: 0, chapters: 0},
	}

	evalReference := func(t *testing.T, env syntheticShelfEnv, facts []shelfFacts) []ShelfResult {
		t.Helper()
		ctx := context.Background()
		var want []ShelfResult
		err := env.db.readTx(ctx, func(tx *sql.Tx) error {
			shelves, err := listShelves(ctx, tx, env.uid)
			if err != nil || len(shelves) == 0 {
				return err
			}
			at := time.Now()
			for _, s := range shelves {
				want = append(want, s.evaluate(facts, at, validateShelf(s) == nil))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("reference full-load Shelves: %v", err)
		}
		return want
	}

	checkDownloadWork := func(t *testing.T, env syntheticShelfEnv, chapters int, mixed bool) {
		t.Helper()
		if env.firstMangaID == 0 || chapters == 0 {
			return
		}
		w, err := env.db.DownloadWork(context.Background(), env.uid, env.firstMangaID, env.mixedShelfID)
		if err != nil {
			t.Fatalf("DB.DownloadWork: %v", err)
		}
		if len(w.Unified.Sequences) != 1 || len(w.Unified.Sequences[0].Entries) != chapters {
			t.Fatalf("DownloadWork.Unified entries = %+v, want %d", w.Unified, chapters)
		}
		if len(w.Numbers) != chapters || len(w.Read) != chapters {
			t.Fatalf("DownloadWork maps len = (%d, %d), want (%d, %d)", len(w.Numbers), len(w.Read), chapters, chapters)
		}
		if w.Reading != env.firstMangaID {
			t.Fatalf("DownloadWork.Reading = %d, want %d", w.Reading, env.firstMangaID)
		}
		if !w.Read[env.firstChapterID] {
			t.Fatalf("DownloadWork.Read[%d] = false, want true", env.firstChapterID)
		}
		if mixed && !w.ShelfMatch {
			t.Fatalf("DownloadWork.ShelfMatch = false, want true for mixed shelf %d", env.mixedShelfID)
		}
	}

	for _, sc := range scales {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			env := seedSyntheticShelfLibrary(t, sc.works, sc.chapters, false)

			// Load full shelf facts once: adding mixed shelves does not alter
			// manga/chapter/state/download facts, so both MetadataOnly and Mixed
			// can verify against the same full-load baseline.
			metaGot, err := env.db.Shelves(ctx, env.uid)
			if err != nil {
				t.Fatalf("DB.Shelves (MetadataOnly): %v", err)
			}
			checkDownloadWork(t, env, sc.chapters, false)

			// Add mixed shelves and run Mixed DB.Shelves concurrently with
			// loading the full-load reference facts (both read-only on db.r).
			env.mixedShelfID = addSyntheticMixedShelves(t, env.db, env.uid)
			var (
				facts    []shelfFacts
				factsErr error
				mixedGot []ShelfResult
				mixedErr error
				wg       sync.WaitGroup
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				factsErr = env.db.readTx(ctx, func(tx *sql.Tx) error {
					var err error
					facts, err = loadShelfFacts(ctx, tx, env.uid)
					return err
				})
			}()
			go func() {
				defer wg.Done()
				mixedGot, mixedErr = env.db.Shelves(ctx, env.uid)
			}()
			wg.Wait()
			if factsErr != nil {
				t.Fatalf("reference loadShelfFacts: %v", factsErr)
			}
			if mixedErr != nil {
				t.Fatalf("DB.Shelves (Mixed): %v", mixedErr)
			}

			mixedWant := evalReference(t, env, facts)
			if !reflect.DeepEqual(mixedGot, mixedWant) {
				t.Fatalf("DB.Shelves (Mixed) mismatch against full-load baseline:\ngot:  %+v\nwant: %+v", mixedGot, mixedWant)
			}
			// MetadataOnly had the exact same shelves minus the 2 mixed shelves appended at the end.
			metaWant := mixedWant[:len(metaGot)]
			if !reflect.DeepEqual(metaGot, metaWant) {
				t.Fatalf("DB.Shelves (MetadataOnly) mismatch against full-load baseline:\ngot:  %+v\nwant: %+v", metaGot, metaWant)
			}
			checkDownloadWork(t, env, sc.chapters, true)
		})
	}
}

func BenchmarkShelves(b *testing.B) {
	cases := []struct {
		name     string
		works    int
		chapters int
		mixed    bool
	}{
		{name: "MetadataOnly/0x0", works: 0, chapters: 0, mixed: false},
		{name: "MetadataOnly/10x20", works: 10, chapters: 20, mixed: false},
		{name: "MetadataOnly/200x100", works: 200, chapters: 100, mixed: false},
		{name: "MetadataOnly/1000x100", works: 1000, chapters: 100, mixed: false},
		{name: "Mixed/10x20", works: 10, chapters: 20, mixed: true},
		{name: "Mixed/1000x100", works: 1000, chapters: 100, mixed: true},
	}

	ctx := context.Background()
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			env := seedSyntheticShelfLibrary(b, tc.works, tc.chapters, tc.mixed)
			// Warm up once before timing.
			if _, err := env.db.Shelves(ctx, env.uid); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := env.db.Shelves(ctx, env.uid); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
