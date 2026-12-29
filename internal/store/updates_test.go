package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// tick lets the millisecond clock move on, so that "after" is strict.
func tick() { time.Sleep(20 * time.Millisecond) }

func updateURLs(t *testing.T, db *DB, uid model.UserID) []string {
	t.Helper()
	es, _, err := db.Updates(context.Background(), uid, UpdateCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Chapter.URL)
	}
	return out
}

func TestUpdates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if u := updateURLs(t, f.db, f.alice); len(u) != 0 {
		t.Fatalf("chapters fetched before the manga was added: %v", u)
	}
	f.db.RemoveFromLibrary(ctx, f.bob, f.manga)
	f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{f.chapters[0]}, StatePatch{Read: ptr(true)})
	before, _ := f.db.Chapter(ctx, f.chapters[1])

	tick()
	// fiction/1 moves to new/1 and fiction/3 is new.
	if _, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/2", Name: "第2话", Number: 2}, {URL: "new/1", Name: "第1话", Number: 1}, {URL: "fiction/3", Name: "第3话", Number: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if u := updateURLs(t, f.db, f.alice); len(u) != 1 || u[0] != "fiction/3" {
		t.Fatalf("updates = %v", u)
	}
	if u := updateURLs(t, f.db, f.bob); len(u) != 0 {
		t.Fatalf("updates outside the library: %v", u)
	}
	if after, _ := f.db.Chapter(ctx, f.chapters[1]); !after.FetchedAt.Equal(before.FetchedAt) {
		t.Fatal("a sync moved the first-seen time of a known chapter")
	}

	// Added to the library before its chapters were ever fetched: the
	// first batch is not news.
	src, _ := f.db.Manga(ctx, f.manga)
	ms, _ := f.db.AddBrowsedManga(ctx, src.SourceID, []model.MangaInfo{{URL: "/comic/other", Title: "Other"}})
	f.db.AddToLibrary(ctx, f.alice, ms[0].ID)
	tick()
	res, _ := f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "other/1", Name: "1", Number: 1}})
	f.db.PatchChapterStates(ctx, f.alice, res.IDs, StatePatch{Read: ptr(true)})
	tick()
	f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "other/1", Name: "1", Number: 1}, {URL: "other/2", Name: "2", Number: 2}})
	if u := updateURLs(t, f.db, f.alice); len(u) != 2 || u[0] != "other/2" || u[1] != "fiction/3" {
		t.Fatalf("updates = %v", u)
	}

	page, next, err := f.db.Updates(ctx, f.alice, UpdateCursor{}, 1)
	if err != nil || len(page) != 1 || next.Chapter != page[0].Chapter.ID || page[0].Manga.Title != "Other" || page[0].State.Read {
		t.Fatalf("page 1 = %+v, %+v, %v", page, next, err)
	}
	page, next, err = f.db.Updates(ctx, f.alice, next, 1)
	if err != nil || len(page) != 1 || page[0].Chapter.URL != "fiction/3" || !next.FetchedAt.IsZero() {
		t.Fatalf("page 2 = %+v, %+v, %v", page, next, err)
	}

	if _, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/2", Name: "第2话", Number: 2}, {URL: "new/1", Name: "第1话", Number: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if u := updateURLs(t, f.db, f.alice); len(u) != 1 || u[0] != "other/2" {
		t.Fatalf("updates after a chapter was withdrawn = %v, want [other/2]", u)
	}
}

func TestUpdatesUnreadURLChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("single-source manga", func(t *testing.T) {
		f := newFixture(t)
		before, err := f.db.Chapter(ctx, f.chapters[0])
		if err != nil {
			t.Fatal(err)
		}

		tick()
		res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
			{URL: "fiction/2", Name: "第2话", Number: 2, SourceOrder: 0},
			{URL: "new/1", Name: "第1话", Number: 1, SourceOrder: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.New) != 0 || res.Transferred != 0 {
			t.Fatalf("unread URL change = %+v, want empty New and Transferred=0", res)
		}
		if u := updateURLs(t, f.db, f.alice); len(u) != 0 {
			t.Fatalf("updates after unread URL change = %v, want empty", u)
		}
		moved, err := f.db.Chapter(ctx, res.IDs[1])
		if err != nil {
			t.Fatal(err)
		}
		if !moved.FetchedAt.Equal(before.FetchedAt) {
			t.Fatalf("moved FetchedAt = %v, want predecessor %v", moved.FetchedAt, before.FetchedAt)
		}
	})

	t.Run("work member source", func(t *testing.T) {
		f := newFixture(t)
		src2, err := f.db.UpsertSource(ctx, model.Source{Key: "fake-mirror", Kind: model.SourcePlugin, Name: "Fake Mirror", Lang: "zh"})
		if err != nil {
			t.Fatal(err)
		}
		ms, err := f.db.AddBrowsedManga(ctx, src2, []model.MangaInfo{{URL: "/comic/fiction-mirror", Title: "Fiction Mirror"}})
		if err != nil {
			t.Fatal(err)
		}
		member := ms[0].ID
		initial, err := f.db.SyncChapters(ctx, member, []model.ChapterInfo{
			{URL: "mirror/1", Name: "第1话", Number: 1, SourceOrder: 1},
			{URL: "mirror/2", Name: "第2话", Number: 2, SourceOrder: 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, member); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, f.manga, []model.MangaID{f.manga, member}); err != nil {
			t.Fatal(err)
		}
		before, err := f.db.Chapter(ctx, initial.IDs[0])
		if err != nil {
			t.Fatal(err)
		}

		tick()
		res, err := f.db.SyncChapters(ctx, member, []model.ChapterInfo{
			{URL: "mirror-v2/1", Name: "第1话", Number: 1, SourceOrder: 1},
			{URL: "mirror/2", Name: "第2话", Number: 2, SourceOrder: 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.New) != 0 || res.Transferred != 0 {
			t.Fatalf("work member unread URL change = %+v, want empty New and Transferred=0", res)
		}
		if u := updateURLs(t, f.db, f.alice); len(u) != 0 {
			t.Fatalf("updates after work member unread URL change = %v, want empty", u)
		}
		moved, err := f.db.Chapter(ctx, res.IDs[0])
		if err != nil {
			t.Fatal(err)
		}
		if !moved.FetchedAt.Equal(before.FetchedAt) {
			t.Fatalf("work member moved FetchedAt = %v, want predecessor %v", moved.FetchedAt, before.FetchedAt)
		}
	})
}

// TestUpdatesPagesMatchFullScan pages through random libraries, with equal
// times, withdrawn chapters and another user's manga, and compares every
// entry with a plain scan of all chapters.
func TestUpdatesPagesMatchFullScan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for seed := range uint64(8) {
		rng := rand.New(rand.NewPCG(seed, 1))
		f := newFixture(t)
		first, err := f.db.Manga(ctx, f.manga)
		if err != nil {
			t.Fatal(err)
		}
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
		// Few distinct times, so many chapters tie across manga and pages.
		span := []int64{3, 40, 1000}[seed%3]
		for i := range 25 {
			var id int64
			if err := f.db.w.QueryRowContext(ctx, `INSERT INTO manga (source_id, url, title, created_at) VALUES (?, ?, 'M', 0) RETURNING id`,
				first.SourceID, fmt.Sprint("/m/", i)).Scan(&id); err != nil {
				t.Fatal(err)
			}
			for _, uid := range []model.UserID{f.alice, f.bob} {
				if rng.IntN(4) > 0 {
					if _, err := f.db.w.ExecContext(ctx, `INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)`,
						uid, id, base+rng.Int64N(span)-span/2); err != nil {
						t.Fatal(err)
					}
				}
			}
			for j := range rng.IntN(20) {
				var missing any
				if rng.IntN(4) == 0 {
					missing = base
				}
				if _, err := f.db.w.ExecContext(ctx, `INSERT INTO chapter (manga_id, url, name, fetched_at, missing_since) VALUES (?, ?, 'C', ?, ?)`,
					id, fmt.Sprint(j), base+rng.Int64N(span), missing); err != nil {
					t.Fatal(err)
				}
			}
		}
		rows, err := f.db.r.QueryContext(ctx, `SELECT c.id FROM chapter c JOIN library_entry e ON e.user_id = ? AND e.manga_id = c.manga_id
			WHERE c.missing_since IS NULL AND c.fetched_at > e.added_at
				AND c.fetched_at > (SELECT min(f.fetched_at) FROM chapter f WHERE f.manga_id = c.manga_id)
			ORDER BY c.fetched_at DESC, c.id DESC`, f.alice)
		if err != nil {
			t.Fatal(err)
		}
		var want []model.ChapterID
		for rows.Next() {
			var id model.ChapterID
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			want = append(want, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(want) < 20 {
			t.Fatalf("seed %d: only %d updates", seed, len(want))
		}
		for _, limit := range []int{1, 2, 7, 24, 500} {
			var got []model.ChapterID
			var after UpdateCursor
			for {
				page, next, err := f.db.Updates(ctx, f.alice, after, limit)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range page {
					got = append(got, e.Chapter.ID)
				}
				if next.FetchedAt.IsZero() {
					break
				}
				if len(page) != limit || len(got) > len(want) {
					t.Fatalf("seed %d, limit %d: page of %d after %d entries", seed, limit, len(page), len(got))
				}
				after = next
			}
			if !slices.Equal(got, want) {
				t.Fatalf("seed %d, limit %d: updates = %v, want %v", seed, limit, got, want)
			}
		}
	}
}

func TestUpdatesExcludingSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)

	hiddenSrc, err := f.db.UpsertSource(ctx, model.Source{Key: "local:upd-hidden", Kind: model.SourcePlugin, Name: "HiddenLocal", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	visManga2, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{{URL: "/comic/vis-upd-2", Title: "VisUpd2"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncChapters(ctx, visManga2[0].ID, []model.ChapterInfo{{URL: "vis2/1", Name: "1", Number: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, visManga2[0].ID); err != nil {
		t.Fatal(err)
	}

	// Create 4 distinct hidden-source manga so they exceed limit=2 and would raise oldest CTE if not filtered in followed.
	var hidMids []model.MangaID
	for i := range 4 {
		ms, err := f.db.AddBrowsedManga(ctx, hiddenSrc, []model.MangaInfo{{
			URL: fmt.Sprintf("/local/upd-%d", i+1), Title: fmt.Sprintf("HidUpd%d", i+1),
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: fmt.Sprintf("hid%d/1", i+1), Name: "1", Number: 1}}); err != nil {
			t.Fatal(err)
		}
		for _, uid := range []model.UserID{f.alice, f.bob} {
			if err := f.db.AddToLibrary(ctx, uid, ms[0].ID); err != nil {
				t.Fatal(err)
			}
		}
		hidMids = append(hidMids, ms[0].ID)
	}
	// Remove f.manga from bob so bob only has hidden-source manga.
	if err := f.db.RemoveFromLibrary(ctx, f.bob, f.manga); err != nil {
		t.Fatal(err)
	}

	// Older visible updates first (2 chapters across 2 visible manga).
	tick()
	v1, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/1", Name: "第1话", Number: 1},
		{URL: "fiction/2", Name: "第2话", Number: 2},
		{URL: "fiction/3", Name: "第3话", Number: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	tick()
	v2, err := f.db.SyncChapters(ctx, visManga2[0].ID, []model.ChapterInfo{
		{URL: "vis2/1", Name: "1", Number: 1},
		{URL: "vis2/2", Name: "2", Number: 2},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Newer hidden updates across 4 distinct hidden manga.
	for i, mid := range hidMids {
		tick()
		if _, err := f.db.SyncChapters(ctx, mid, []model.ChapterInfo{
			{URL: fmt.Sprintf("hid%d/1", i+1), Name: "1", Number: 1},
			{URL: fmt.Sprintf("hid%d/2", i+1), Name: "2", Number: 2},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Limit=1 tests both after.IsZero() (?2) and !after.IsZero() (?4) placeholder alignment.
	p1, next, err := f.db.UpdatesExcludingSource(ctx, f.alice, UpdateCursor{}, 1, hiddenSrc)
	if err != nil || len(p1) != 1 || next.FetchedAt.IsZero() || p1[0].Chapter.ID != v2.IDs[1] {
		t.Fatalf("limit=1 page 1 = %+v, next=%+v, err=%v", p1, next, err)
	}
	p2, next, err := f.db.UpdatesExcludingSource(ctx, f.alice, next, 1, hiddenSrc)
	if err != nil || len(p2) != 1 || !next.FetchedAt.IsZero() || p2[0].Chapter.ID != v1.IDs[2] {
		t.Fatalf("limit=1 page 2 = %+v, next=%+v, err=%v", p2, next, err)
	}

	// Limit=2 returns both older visible updates despite 4 newer hidden manga.
	both, next, err := f.db.UpdatesExcludingSource(ctx, f.alice, UpdateCursor{}, 2, hiddenSrc)
	if err != nil || len(both) != 2 || !next.FetchedAt.IsZero() {
		t.Fatalf("limit=2 = %d entries, next=%+v, err=%v", len(both), next, err)
	}
	if both[0].Chapter.ID != v2.IDs[1] || both[1].Chapter.ID != v1.IDs[2] {
		t.Fatalf("limit=2 chapters = [%d, %d]", both[0].Chapter.ID, both[1].Chapter.ID)
	}

	// All-hidden user returns empty entries and zero next.
	empty, next, err := f.db.UpdatesExcludingSource(ctx, f.bob, UpdateCursor{}, 2, hiddenSrc)
	if err != nil || len(empty) != 0 || !next.FetchedAt.IsZero() {
		t.Fatalf("all-hidden = %d entries, next=%+v, err=%v", len(empty), next, err)
	}

	// excludeSource=0 (Updates) still returns all 6 updates.
	all, _, err := f.db.Updates(ctx, f.alice, UpdateCursor{}, 10)
	if err != nil || len(all) != 6 {
		t.Fatalf("exclude=0 updates = %d, err=%v (want 6)", len(all), err)
	}
}
