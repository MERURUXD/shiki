package store

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestShelfDownloadedUnreadWithdrawnVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		alternate bool
	}{{"same source", false}, {"other source", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(true)}); err != nil {
				t.Fatal(err)
			}
			two := model.ChapterInfo{URL: "fiction/2", Name: "第2话", Number: 2}
			mid := f.manga
			if tc.alternate {
				if _, err := f.db.SyncChaptersByURL(ctx, mid, []model.ChapterInfo{two}); err != nil {
					t.Fatal(err)
				}
				src, err := f.db.UpsertSource(ctx, model.Source{Key: "alternate", Kind: model.SourcePlugin, Name: "Alternate", Lang: "en"})
				if err != nil {
					t.Fatal(err)
				}
				mid = addWorkManga(t, f.db, src, "/alternate")
				createTestWork(t, f.db, f.alice, f.manga, f.manga, mid)
			}
			live, err := f.db.SyncChaptersByURL(ctx, mid, []model.ChapterInfo{
				{URL: "/replacement", Name: "第1话", Number: 1, SourceOrder: 1}, two,
			})
			if err != nil {
				t.Fatal(err)
			}
			// Only the live copy is on the device. The withdrawn read
			// affects downloadedUnread alone.
			one := ShelfScope{DeviceChapterIDs: live.IDs[:1]}
			checkShelfRuleCounts(t, f, one,
				shelfRuleCheck{"downloadedUnread", "gte", 1, shelfUnknown},
				shelfRuleCheck{"downloadedUnread", "eq", 0, shelfUnknown},
				shelfRuleCheck{"downloadedUnread", "lte", 0, shelfUnknown},
				shelfRuleCheck{"downloaded", "eq", 1, shelfYes},
				shelfRuleCheck{"unread", "eq", 2, shelfYes})

			// Chapter two alone is exact. With both copies it still proves
			// a lower bound of one, even when chapter one is uncertain.
			checkShelfComparisons(t, f, ShelfScope{DeviceChapterIDs: live.IDs[1:]}, "downloadedUnread", 1, true)
			both := ShelfScope{DeviceChapterIDs: live.IDs}
			checkShelfComparisons(t, f, both, "downloadedUnread", 1, false)
			checkShelfComparisons(t, f, both, "downloaded", 2, true)
			checkShelfRuleCounts(t, f, ShelfScope{}, shelfRuleCheck{"downloadedUnread", "eq", 0, shelfYes})

			// A page position alone shows progress and leaves the chapter unread.
			if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(false), LastPage: ptr(3)}); err != nil {
				t.Fatal(err)
			}
			checkShelfRuleCounts(t, f, one, shelfRuleCheck{"started", "is", 0, shelfYes},
				shelfRuleCheck{"downloadedUnread", "eq", 1, shelfYes})
		})
	}
}

func TestShelfDownloadedUnreadWithdrawnBatch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	s, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Offline unread", Match: "all",
		Rules: []ShelfRule{{Field: "downloadedUnread", Op: "gte", Number: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	var ids []model.ChapterID
	for i := range 20 {
		mid := addWorkManga(t, f.db, f.source, fmt.Sprintf("/work/%d", i))
		if err := f.db.AddToLibrary(ctx, f.alice, mid); err != nil {
			t.Fatal(err)
		}
		replace := func(url string) model.ChapterID {
			t.Helper()
			res, err := f.db.SyncChaptersByURL(ctx, mid, []model.ChapterInfo{{URL: url, Name: "Chapter 1", Number: 1}})
			if err != nil {
				t.Fatal(err)
			}
			return res.IDs[0]
		}
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{replace("/old")}, StatePatch{Read: ptr(true)}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, replace("/new"))
	}

	spy := &querySpyConnector{drv: f.db.r.Driver(), dsn: dsn(f.db.path, true)}
	db := *f.db
	db.r = sql.OpenDB(spy)
	t.Cleanup(func() { _ = db.r.Close() })
	queries := func(n int) int {
		t.Helper()
		results, err := db.ShelvesForDevice(ctx, f.alice, ShelfScope{DeviceChapterIDs: ids[:n]})
		if err != nil {
			t.Fatal(err)
		}
		j := slices.IndexFunc(results, func(r ShelfResult) bool { return r.ID == s.ID })
		if j < 0 {
			t.Fatalf("missing saved shelf %d", s.ID)
		}
		if got := results[j]; len(got.Matched) != 0 || len(got.Unknown) != n {
			t.Errorf("expected %d uncertain replacements, got matched=%v unknown=%v", n, got.Matched, got.Unknown)
		}
		return len(spy.reset())
	}
	base, one, batch := queries(0), queries(1), queries(len(ids))
	t.Logf("queries for 0, 1 and %d affected works: %d, %d, %d", len(ids), base, one, batch)
	if one > base+1 || batch > one {
		t.Error("withdrawn reads should require at most one extra query per evaluation")
	}
}
