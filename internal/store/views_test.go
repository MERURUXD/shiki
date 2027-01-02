package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestMangaSummaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	c1, c2 := f.chapters[0], f.chapters[1]
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	// A third chapter, dated by the source, that the source later drops.
	sync, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/1", Name: "第1话", Number: 1, SourceOrder: 2},
		{URL: "fiction/2", Name: "第2话", Number: 2, SourceOrder: 1},
		{URL: "fiction/3", Name: "第3话", Number: 3, SourceOrder: 0, UploadedAt: day.AddDate(0, 0, 5)},
	})
	if err != nil {
		t.Fatal(err)
	}
	c3 := sync.IDs[2]
	read := func(ch model.ChapterID, at time.Time) {
		t.Helper()
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{ch}, StatePatch{Read: ptr(true), ReadAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	read(c2, day.AddDate(0, 0, 1))
	read(c1, day.AddDate(0, 0, 2))
	read(c3, day.AddDate(0, 0, 3))
	f.db.EnqueueDownloads(ctx, []model.ChapterID{c1, c2})
	f.db.StartDownload(ctx, c1)
	f.db.FinishDownload(ctx, c1, "c1.cbz", 1, 1)
	if _, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/1", Name: "第1话", Number: 1, SourceOrder: 1},
		{URL: "fiction/2", Name: "第2话", Number: 2, SourceOrder: 0},
	}); err != nil {
		t.Fatal(err)
	}
	src, _ := f.db.UpsertSource(ctx, model.Source{Key: "fake", Kind: model.SourcePlugin, Name: "Fake", Lang: "zh"})
	other, err := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/comic/other", Title: "Other"}})
	if err != nil {
		t.Fatal(err)
	}

	sums, err := f.db.MangaSummaries(ctx, f.alice, []model.MangaID{other[0].ID, 999, f.manga, other[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 2 || sums[0].Manga.ID != other[0].ID || sums[1].Manga.ID != f.manga {
		t.Fatalf("summaries out of the asked order or with unknown ids: %+v", sums)
	}
	if o := sums[0]; o.InLibrary || o.ChapterCount != 0 || o.LastReadChapter != nil || !o.LatestFetchedAt.IsZero() {
		t.Fatalf("manga outside the library = %+v", o)
	}
	s := sums[1]
	// The dropped chapter still sets the activity time. The summary links to
	// the most recently read chapter that can still be opened from the source.
	if !s.InLibrary || s.ChapterCount != 2 || s.UnreadCount != 0 || s.DownloadedCount != 1 {
		t.Fatalf("counts = %+v", s)
	}
	if !s.LastReadAt.Equal(day.AddDate(0, 0, 3)) || s.LastReadChapter == nil || s.LastReadChapter.ID != c1 || s.LastReadChapter.Name != "第1话" || s.LastReadChapter.Number != 1 {
		t.Fatalf("last read = %v %+v", s.LastReadAt, s.LastReadChapter)
	}
	if !s.LatestUploadedAt.IsZero() || s.LatestFetchedAt.IsZero() {
		t.Fatalf("latest chapter times = %v, %v", s.LatestFetchedAt, s.LatestUploadedAt)
	}
	if s.FirstUnreadChapter != nil {
		t.Fatalf("every available chapter is read, yet first unread = %+v", s.FirstUnreadChapter)
	}

	// The library view shows the same summary, and nothing of another user's reading.
	lib, err := f.db.LibraryItems(ctx, f.bob)
	if err != nil || len(lib) != 1 {
		t.Fatalf("bob's library = %+v, %v", lib, err)
	}
	if b := lib[0]; b.MangaID != f.manga || b.UnreadCount != 2 || b.DownloadedCount != 1 || b.EverRead || b.LastReadChapter != nil || !b.LastReadAt.IsZero() {
		t.Fatalf("bob's entry = %+v", b)
	}
	if u := lib[0].FirstUnreadChapter; u == nil || u.ID != c1 || u.Name != "第1话" || u.Number != 1 || !u.LastReadAt.IsZero() {
		t.Fatalf("bob's first unread = %+v", u)
	}
	if none, err := f.db.MangaSummaries(ctx, f.alice, nil); err != nil || len(none) != 0 {
		t.Fatalf("no ids = %+v, %v", none, err)
	}
}

func TestSummaryEverRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		patch  StatePatch
		want   bool
		unread int
	}{
		{"page only", StatePatch{LastPage: ptr(5)}, true, 2},
		{"read flag only", StatePatch{Read: ptr(true)}, true, 1},
		{"history only", StatePatch{ReadAt: time.Unix(1700000000, 0)}, true, 2},
		{"bookmark only", StatePatch{Bookmarked: ptr(true)}, false, 2},
		{"page zero", StatePatch{LastPage: ptr(0)}, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[1:], tc.patch); err != nil {
				t.Fatal(err)
			}
			check := func(total, unread int) {
				t.Helper()
				sums, err := f.db.MangaSummaries(ctx, f.alice, []model.MangaID{f.manga})
				if err != nil || len(sums) != 1 {
					t.Fatalf("summaries = %+v, %v", sums, err)
				}
				items, err := f.db.LibraryItems(ctx, f.alice)
				if err != nil || len(items) != 1 {
					t.Fatalf("library = %+v, %v", items, err)
				}
				facts := readShelfFacts(t, f.db, f.alice)
				if len(facts) != 1 || facts[0].Started != tc.want {
					t.Fatalf("shelf facts = %+v, want started=%t", facts, tc.want)
				}
				for name, s := range map[string]MangaSummary{"batch": sums[0], "library": items[0].MangaSummary} {
					if s.EverRead != tc.want || s.ChapterCount != total || s.UnreadCount != unread || !s.LastReadAt.Equal(tc.patch.ReadAt) ||
						s.FirstUnreadChapter == nil || s.FirstUnreadChapter.ID != f.chapters[0] || s.FirstUnreadChapter.LastPage != 0 {
						t.Errorf("%s summary = %+v, want everRead=%t, %d of %d unread", name, s, tc.want, unread, total)
					}
				}
			}
			check(2, tc.unread)
			if _, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/1", Name: "第1话", Number: 1}}); err != nil {
				t.Fatal(err)
			}
			check(1, 1)
		})
	}
}

// Reading goes on from the earliest unread chapter the source still lists,
// with what the user did in it so far.
func TestFirstUnreadChapter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	sync, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/1", Name: "第1话", Number: 1, SourceOrder: 3},
		{URL: "fiction/2", Name: "第2话", Number: 2, SourceOrder: 2},
		{URL: "fiction/3", Name: "第3话", Number: 3, SourceOrder: 1},
		{URL: "fiction/4", Name: "第4话", Number: 4, SourceOrder: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	c1, c2, c3 := sync.IDs[0], sync.IDs[1], sync.IDs[2]
	first := func() *UnreadChapter {
		t.Helper()
		sums, err := f.db.MangaSummaries(ctx, f.alice, []model.MangaID{f.manga})
		if err != nil || len(sums) != 1 {
			t.Fatalf("summaries = %+v, %v", sums, err)
		}
		return sums[0].FirstUnreadChapter
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c1}, StatePatch{Read: ptr(true), ReadAt: day}); err != nil {
		t.Fatal(err)
	}
	opened := day.Add(time.Hour)
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{c2}, StatePatch{LastPage: ptr(4), Bookmarked: ptr(true), ReadAt: opened}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetChapterPageCount(ctx, c2, 20); err != nil {
		t.Fatal(err)
	}
	u := first()
	if u == nil || u.ID != c2 || u.Name != "第2话" || u.Number != 2 || u.PageCount != 20 || u.LastPage != 4 || !u.Bookmarked || !u.LastReadAt.Equal(opened) {
		t.Fatalf("first unread after reading 1 and opening 2 = %+v", u)
	}

	// A chapter the source dropped is not where reading goes on.
	if _, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{
		{URL: "fiction/1", Name: "第1话", Number: 1, SourceOrder: 2},
		{URL: "fiction/3", Name: "第3话", Number: 3, SourceOrder: 1},
		{URL: "fiction/4", Name: "第4话", Number: 4, SourceOrder: 0},
	}); err != nil {
		t.Fatal(err)
	}
	if u := first(); u == nil || u.ID != c3 || u.PageCount != 0 || u.LastPage != 0 || u.Bookmarked || !u.LastReadAt.IsZero() {
		t.Fatalf("first unread after the source dropped 2 = %+v", u)
	}
}

// TestSummaryQueryEdgeCases verifies tie-breaking by c.id DESC for equal
// last_read_at and equal source_order, negative and zero source_order handling,
// dropped chapters setting LastReadAt without LastReadChapter, and zero-chapter
// manga across MangaSummaries, LibraryItems, and LibraryWorks.
func TestSummaryQueryEdgeCases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	ms, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{
		{URL: "/comic/edge-ties", Title: "Ties"},
		{URL: "/comic/edge-neg", Title: "NegativeOrder"},
		{URL: "/comic/edge-dropped-only", Title: "DroppedOnly"},
		{URL: "/comic/edge-empty", Title: "ZeroChapters"},
	})
	if err != nil {
		t.Fatal(err)
	}
	mTies, mNeg, mDroppedOnly, mEmpty := ms[0].ID, ms[1].ID, ms[2].ID, ms[3].ID
	for _, mid := range []model.MangaID{mTies, mNeg, mDroppedOnly, mEmpty} {
		if err := f.db.AddToLibrary(ctx, f.alice, mid); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Tie-breaking on equal last_read_at and equal source_order (c.id DESC).
	tieSync, err := f.db.SyncChapters(ctx, mTies, []model.ChapterInfo{
		{URL: "ties/1", Name: "T1", Number: 1, SourceOrder: 5},
		{URL: "ties/2", Name: "T2", Number: 2, SourceOrder: 5},
		{URL: "ties/3", Name: "T3", Number: 3, SourceOrder: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	t1, t2, t3 := tieSync.IDs[0], tieSync.IDs[1], tieSync.IDs[2]
	if !(t1 < t2 && t2 < t3) {
		t.Fatalf("expected ascending chapter IDs, got %v", tieSync.IDs)
	}
	// Read t1 and t2 at the exact same timestamp; t2 (higher ID) must win LastReadChapter.
	// Leave t2 unread? No, mark t1 and t2 read at same time, t3 unread -> Wait: also test
	// tie-breaking for FirstUnreadChapter among t2 and t3 by marking only t1 read, and
	// setting last_read_at on both t1 and t2 to the same timestamp.
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{t1}, StatePatch{Read: ptr(true), ReadAt: day}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{t2}, StatePatch{Read: ptr(false), LastPage: ptr(2), ReadAt: day}); err != nil {
		t.Fatal(err)
	}
	// Now t1 (read, ReadAt=day) and t2 (unread, ReadAt=day) tie on last_read_at -> t2 wins LastReadChapter (t2 > t1).
	// Unread chapters are t2 and t3, both with SourceOrder=5 -> t3 wins FirstUnreadChapter (t3 > t2).

	// 2. Negative and zero source_order ordering and tie-breaking.
	negSync, err := f.db.SyncChapters(ctx, mNeg, []model.ChapterInfo{
		{URL: "neg/a", Name: "Neg-10", Number: 1, SourceOrder: -10},
		{URL: "neg/b", Name: "Neg-2a", Number: 2, SourceOrder: -2},
		{URL: "neg/c", Name: "Neg-2b", Number: 3, SourceOrder: -2},
		{URL: "neg/d", Name: "Zero", Number: 4, SourceOrder: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	nNeg10, nNeg2a, nNeg2b, nZero := negSync.IDs[0], negSync.IDs[1], negSync.IDs[2], negSync.IDs[3]

	// 3. Dropped-only read chapter: LastReadAt is set, LastReadChapter is nil.
	dropSync, err := f.db.SyncChapters(ctx, mDroppedOnly, []model.ChapterInfo{
		{URL: "drop/1", Name: "Keep", Number: 1, SourceOrder: 1},
		{URL: "drop/2", Name: "Gone", Number: 2, SourceOrder: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	dKeep, dGone := dropSync.IDs[0], dropSync.IDs[1]
	dropReadAt := day.Add(2 * time.Hour)
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{dGone}, StatePatch{Read: ptr(true), ReadAt: dropReadAt}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncChapters(ctx, mDroppedOnly, []model.ChapterInfo{
		{URL: "drop/1", Name: "Keep", Number: 1, SourceOrder: 0},
	}); err != nil {
		t.Fatal(err)
	}

	checkAll := func(tag string, byID map[model.MangaID]MangaSummary) {
		t.Helper()
		// Ties manga
		st := byID[mTies]
		if st.ChapterCount != 3 || st.UnreadCount != 2 || st.DownloadedCount != 0 {
			t.Errorf("%s ties counts = %+v", tag, st)
		}
		if !st.LastReadAt.Equal(day) || st.LastReadChapter == nil || st.LastReadChapter.ID != t2 {
			t.Errorf("%s ties last read = %v %+v, want ID %d", tag, st.LastReadAt, st.LastReadChapter, t2)
		}
		if st.FirstUnreadChapter == nil || st.FirstUnreadChapter.ID != t3 {
			t.Errorf("%s ties first unread = %+v, want ID %d", tag, st.FirstUnreadChapter, t3)
		}

		// Negative/zero source_order: 0 beats -2 and -10.
		sn := byID[mNeg]
		if sn.ChapterCount != 4 || sn.UnreadCount != 4 {
			t.Errorf("%s neg counts = %+v", tag, sn)
		}
		if sn.FirstUnreadChapter == nil || sn.FirstUnreadChapter.ID != nZero {
			t.Errorf("%s neg first unread (with 0) = %+v, want ID %d", tag, sn.FirstUnreadChapter, nZero)
		}

		// Dropped-only read chapter.
		sd := byID[mDroppedOnly]
		if sd.ChapterCount != 1 || sd.UnreadCount != 1 {
			t.Errorf("%s dropped counts = %+v", tag, sd)
		}
		if !sd.LastReadAt.Equal(dropReadAt) || sd.LastReadChapter != nil {
			t.Errorf("%s dropped last read = %v %+v, want time %v and nil chapter", tag, sd.LastReadAt, sd.LastReadChapter, dropReadAt)
		}
		if sd.FirstUnreadChapter == nil || sd.FirstUnreadChapter.ID != dKeep {
			t.Errorf("%s dropped first unread = %+v, want ID %d", tag, sd.FirstUnreadChapter, dKeep)
		}

		// Zero-chapter manga.
		se := byID[mEmpty]
		if se.ChapterCount != 0 || se.UnreadCount != 0 || se.DownloadedCount != 0 || se.EverRead ||
			!se.LastReadAt.IsZero() || !se.LatestFetchedAt.IsZero() || !se.LatestUploadedAt.IsZero() ||
			se.LastReadChapter != nil || se.FirstUnreadChapter != nil {
			t.Errorf("%s zero-chapter summary = %+v", tag, se)
		}
	}

	// Verify MangaSummaries, LibraryItems, and LibraryWorks all produce identical results.
	sums, err := f.db.MangaSummaries(ctx, f.alice, []model.MangaID{mTies, mNeg, mDroppedOnly, mEmpty})
	if err != nil {
		t.Fatal(err)
	}
	bySum := map[model.MangaID]MangaSummary{}
	for _, s := range sums {
		bySum[s.Manga.ID] = s
	}
	checkAll("MangaSummaries", bySum)

	items, err := f.db.LibraryItems(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	byLib := map[model.MangaID]MangaSummary{}
	for _, it := range items {
		byLib[it.Manga.ID] = it.MangaSummary
	}
	checkAll("LibraryItems", byLib)

	works, err := f.db.LibraryWorks(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	byWork := map[model.MangaID]MangaSummary{}
	for _, w := range works {
		byWork[w.Manga.ID] = w.MangaSummary
	}
	checkAll("LibraryWorks", byWork)

	// Now mark Zero (source_order 0) read; -2 must beat -10, and tie-break by c.id DESC (nNeg2b > nNeg2a).
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{nZero}, StatePatch{Read: ptr(true), ReadAt: day}); err != nil {
		t.Fatal(err)
	}
	sums, err = f.db.MangaSummaries(ctx, f.alice, []model.MangaID{mNeg})
	if err != nil || len(sums) != 1 {
		t.Fatalf("summaries after reading zero = %+v, %v", sums, err)
	}
	if u := sums[0].FirstUnreadChapter; u == nil || u.ID != nNeg2b {
		t.Fatalf("first unread among negative source_order = %+v, want ID %d (over %d and %d)", u, nNeg2b, nNeg2a, nNeg10)
	}

	// Mark both -2 chapters read; -10 must now be FirstUnreadChapter.
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{nNeg2a, nNeg2b}, StatePatch{Read: ptr(true), ReadAt: day}); err != nil {
		t.Fatal(err)
	}
	sums, err = f.db.MangaSummaries(ctx, f.alice, []model.MangaID{mNeg})
	if err != nil || len(sums) != 1 {
		t.Fatalf("summaries after reading -2 = %+v, %v", sums, err)
	}
	if u := sums[0].FirstUnreadChapter; u == nil || u.ID != nNeg10 {
		t.Fatalf("first unread with only -10 left = %+v, want ID %d", u, nNeg10)
	}
}

// TestHistoryPagesOneEntryPerManga: listing history by manga gives, page by
// page and in history order, the last read chapter of each manga, also when
// chapters of several manga share a read time, a manga was read in one long
// run, or the history is scoped to a work.
func TestHistoryPagesOneEntryPerManga(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	var manga []model.MangaID
	var chapters [][]model.ChapterID
	for i := range 5 {
		ms, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{{URL: fmt.Sprintf("/comic/%d", i), Title: fmt.Sprint(i)}})
		if err != nil {
			t.Fatal(err)
		}
		var list []model.ChapterInfo
		for j := range 6 {
			list = append(list, model.ChapterInfo{URL: fmt.Sprintf("%d/%d", i, j), Name: fmt.Sprint(j), Number: float64(j), SourceOrder: 5 - j})
		}
		sync, err := f.db.SyncChapters(ctx, ms[0].ID, list)
		if err != nil {
			t.Fatal(err)
		}
		manga, chapters = append(manga, ms[0].ID), append(chapters, sync.IDs)
	}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	read := func(uid model.UserID, ch model.ChapterID, minute int) {
		t.Helper()
		if err := f.db.PatchChapterStates(ctx, uid, []model.ChapterID{ch}, StatePatch{Read: ptr(true), ReadAt: base.Add(time.Duration(minute) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	// Interleaved reading, ties across manga, then a long run of manga 2.
	for j, m := range []int{0, 1, 0, 3, 1, 4, 0} {
		read(f.alice, chapters[m][j%6], j)
	}
	read(f.alice, chapters[1][5], 10)
	read(f.alice, chapters[3][5], 10)
	read(f.alice, chapters[4][4], 10)
	for j := range 6 {
		read(f.alice, chapters[2][j], 20+j)
	}
	read(f.alice, chapters[0][5], 30)
	read(f.bob, chapters[3][0], 40)
	work, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, manga[1], []model.MangaID{manga[1], manga[2]})
	if err != nil {
		t.Fatal(err)
	}

	for _, scope := range []model.WorkID{0, work.ID} {
		all, _, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: 100, PerChapter: true, Work: scope})
		if err != nil {
			t.Fatal(err)
		}
		var want []model.ChapterID
		seen := map[model.MangaID]bool{}
		for _, e := range all {
			if !seen[e.Manga.ID] {
				seen[e.Manga.ID] = true
				want = append(want, e.Chapter.ID)
			}
		}
		for limit := 1; limit <= len(want)+1; limit++ {
			var got []model.ChapterID
			var after HistoryCursor
			for page := 0; ; page++ {
				entries, next, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: limit, After: after, Work: scope})
				if err != nil || page > len(want) {
					t.Fatalf("work %d, limit %d: page %d: %v", scope, limit, page, err)
				}
				for _, e := range entries {
					got = append(got, e.Chapter.ID)
				}
				if next.ReadAt.IsZero() {
					break
				}
				after = next
			}
			if !slices.Equal(got, want) {
				t.Errorf("work %d, limit %d: history %v, want %v", scope, limit, got, want)
			}
		}
	}
}

func TestHistoryExcludeSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)

	hiddenSrc, err := f.db.UpsertSource(ctx, model.Source{Key: "local:hidden", Kind: model.SourcePlugin, Name: "HiddenLocal", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	visManga, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{
		{URL: "/comic/vis-a", Title: "VisA"},
		{URL: "/comic/vis-b", Title: "VisB"},
	})
	if err != nil {
		t.Fatal(err)
	}
	hidManga, err := f.db.AddBrowsedManga(ctx, hiddenSrc, []model.MangaInfo{
		{URL: "/local/hid-1", Title: "Hid1"},
		{URL: "/local/hid-2", Title: "Hid2"},
		{URL: "/local/hid-3", Title: "Hid3"},
	})
	if err != nil {
		t.Fatal(err)
	}

	syncCh := func(mid model.MangaID, prefix string, n int) []model.ChapterID {
		t.Helper()
		var list []model.ChapterInfo
		for i := range n {
			list = append(list, model.ChapterInfo{URL: fmt.Sprintf("%s/%d", prefix, i+1), Name: fmt.Sprintf("Ch %d", i+1), Number: float64(i + 1), SourceOrder: i})
		}
		res, err := f.db.SyncChapters(ctx, mid, list)
		if err != nil {
			t.Fatal(err)
		}
		return res.IDs
	}

	visAChs := syncCh(visManga[0].ID, "vis-a", 2)
	visBChs := syncCh(visManga[1].ID, "vis-b", 1)
	hid1Chs := syncCh(hidManga[0].ID, "hid-1", 1)
	hid2Chs := syncCh(hidManga[1].ID, "hid-2", 1)
	hid3Chs := syncCh(hidManga[2].ID, "hid-3", 1)

	base := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	read := func(uid model.UserID, cid model.ChapterID, min int) {
		t.Helper()
		if err := f.db.PatchChapterStates(ctx, uid, []model.ChapterID{cid}, StatePatch{
			Read: ptr(true), ReadAt: base.Add(time.Duration(min) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Alice has older visible reads and 3 newer hidden reads.
	read(f.alice, visAChs[0], 1)
	read(f.alice, visBChs[0], 2)
	read(f.alice, visAChs[1], 3)
	read(f.alice, hid1Chs[0], 10)
	read(f.alice, hid2Chs[0], 11)
	read(f.alice, hid3Chs[0], 12)

	// Bob has only hidden reads.
	read(f.bob, hid1Chs[0], 20)
	read(f.bob, hid2Chs[0], 21)

	work, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, visManga[0].ID, []model.MangaID{visManga[0].ID, hidManga[0].ID, hidManga[1].ID})
	if err != nil {
		t.Fatal(err)
	}

	// PerChapter=true, Work=0, Limit=2 -> page 1: [visAChs[1], visBChs[0]], next != 0; page 2: [visAChs[0]], next == 0.
	p1, next, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: 2, PerChapter: true, ExcludeSource: hiddenSrc})
	if err != nil || len(p1) != 2 || next.ReadAt.IsZero() {
		t.Fatalf("per-chapter page 1 = %d entries, next=%+v, err=%v", len(p1), next, err)
	}
	if p1[0].Chapter.ID != visAChs[1] || p1[1].Chapter.ID != visBChs[0] {
		t.Fatalf("per-chapter page 1 chapters = [%d, %d]", p1[0].Chapter.ID, p1[1].Chapter.ID)
	}
	p2, next, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: 2, PerChapter: true, After: next, ExcludeSource: hiddenSrc})
	if err != nil || len(p2) != 1 || !next.ReadAt.IsZero() || p2[0].Chapter.ID != visAChs[0] {
		t.Fatalf("per-chapter page 2 = %+v, next=%+v, err=%v", p2, next, err)
	}

	// PerChapter=false, Work=0, Limit=1 -> page 1: [visAChs[1]], next != 0; page 2: [visBChs[0]], next == 0.
	m1, next, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: 1, ExcludeSource: hiddenSrc})
	if err != nil || len(m1) != 1 || next.ReadAt.IsZero() || m1[0].Chapter.ID != visAChs[1] {
		t.Fatalf("per-manga page 1 = %+v, next=%+v, err=%v", m1, next, err)
	}
	m2, next, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: 1, After: next, ExcludeSource: hiddenSrc})
	if err != nil || len(m2) != 1 || !next.ReadAt.IsZero() || m2[0].Chapter.ID != visBChs[0] {
		t.Fatalf("per-manga page 2 = %+v, next=%+v, err=%v", m2, next, err)
	}

	// byWork (PerChapter=false, Work!=0) with hidden members ranked newer than visible member.
	w1, next, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: 1, Work: work.ID, ExcludeSource: hiddenSrc})
	if err != nil || len(w1) != 1 || !next.ReadAt.IsZero() || w1[0].Chapter.ID != visAChs[1] {
		t.Fatalf("byWork = %+v, next=%+v, err=%v", w1, next, err)
	}

	// All-hidden user returns empty page and zero next cursor.
	for _, perChapter := range []bool{false, true} {
		empty, next, err := f.db.History(ctx, f.bob, HistoryQuery{Limit: 1, PerChapter: perChapter, ExcludeSource: hiddenSrc})
		if err != nil || len(empty) != 0 || !next.ReadAt.IsZero() {
			t.Fatalf("all-hidden perChapter=%v: got %d entries, next=%+v, err=%v", perChapter, len(empty), next, err)
		}
	}
}

// Compare each page and cursor with the full chapter history, deduplicated
// here independently of both the index scan and the work-specific SQL.
func TestHistoryTwoPhaseEquivalence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	checkPages := func(t *testing.T, db *DB, uid model.UserID, q HistoryQuery) {
		t.Helper()
		all, end, err := db.History(ctx, uid, HistoryQuery{
			Limit: math.MaxInt, PerChapter: true, Work: q.Work, ExcludeSource: q.ExcludeSource,
		})
		if err != nil || end != (HistoryCursor{}) {
			t.Fatalf("full chapter history: cursor=%+v, err=%v", end, err)
		}
		var want []HistoryEntry
		seen := make(map[model.MangaID]bool)
		for _, e := range all {
			if q.PerChapter || !seen[e.Manga.ID] {
				want = append(want, e)
				seen[e.Manga.ID] = true
			}
		}
		for page := 0; ; page++ {
			got, next, err := db.History(ctx, uid, q)
			if err != nil {
				t.Fatalf("page %d: %v", page, err)
			}
			n := min(q.Limit, len(want))
			if !reflect.DeepEqual(got, want[:n]) {
				t.Fatalf("page %d: entries differ (got %d, want %d)", page, len(got), n)
			}
			var cursor HistoryCursor
			if n < len(want) {
				last := want[n-1]
				cursor = HistoryCursor{ReadAt: last.State.LastReadAt, Chapter: last.Chapter.ID}
			}
			if next != cursor {
				t.Fatalf("page %d: next cursor = %+v, want %+v", page, next, cursor)
			}
			if n == len(want) {
				return
			}
			want, q.After = want[n:], next
		}
	}

	t.Run("empty", func(t *testing.T) {
		t.Parallel()
		db, uid := seedHistoryScaleDB(t, 0, 0, historyBinge)
		got, next, err := db.History(ctx, uid, HistoryQuery{Limit: 20})
		if err != nil || len(got) != 0 || !next.ReadAt.IsZero() {
			t.Fatalf("empty History = %d entries, next=%+v, err=%v", len(got), next, err)
		}
		checkPages(t, db, uid, HistoryQuery{Limit: 20})
	})

	t.Run("tied_last_read_at_and_meta", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		ms, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{
			{URL: "/tie/1", Title: "Tie 1", Genres: []string{"Action", "Drama"}},
			{URL: "/tie/2", Title: "Tie 2", Genres: []string{"Comedy"}},
			{URL: "/tie/3", Title: "Tie 3", Genres: []string{"Sci-Fi"}},
			{URL: "/tie/4", Title: "Tie 4"},
		})
		if err != nil {
			t.Fatal(err)
		}
		tiedAt := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
		for i, m := range ms {
			res, err := f.db.SyncChapters(ctx, m.ID, []model.ChapterInfo{
				{URL: fmt.Sprintf("tie/%d/1", i), Name: "Ch 1", Number: 1, SourceOrder: 1},
				{URL: fmt.Sprintf("tie/%d/2", i), Name: "Ch 2", Number: 2, SourceOrder: 0},
			})
			if err != nil {
				t.Fatal(err)
			}
			// Mark both chapters with the exact same last_read_at to test tie-breaking by chapter_id DESC.
			if err := f.db.PatchChapterStates(ctx, f.alice, res.IDs, StatePatch{Read: ptr(true), ReadAt: tiedAt}); err != nil {
				t.Fatal(err)
			}
			if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
				{Scope: model.MetaChapter, TargetID: int64(res.IDs[1]), Key: "note"}: fmt.Sprintf("m%d", i),
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Both history paths share the row scanner. Check the decoded genres
		// against the original manga, independently of the other path.
		page, _, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: len(ms)})
		if err != nil || len(page) != len(ms) {
			t.Fatalf("tied history length = %d, err = %v", len(page), err)
		}
		for i, entry := range page {
			want := ms[len(ms)-1-i]
			if entry.Manga.ID != want.ID || !slices.Equal(entry.Manga.Genres, want.Genres) {
				t.Errorf("row %d: manga %d genres %v, want %d %v", i, entry.Manga.ID, entry.Manga.Genres, want.ID, want.Genres)
			}
		}
		for _, limit := range []int{1, 2, 3, 5} {
			checkPages(t, f.db, f.alice, HistoryQuery{Limit: limit})
		}
	})

	t.Run("binge_multipage", func(t *testing.T) {
		t.Parallel()
		db, uid := seedHistoryScaleDB(t, 100, 20, historyBinge)
		checkPages(t, db, uid, HistoryQuery{Limit: 20})
	})

	t.Run("limit_larger_than_history", func(t *testing.T) {
		t.Parallel()
		db, uid := seedHistoryScaleDB(t, 2, 3, historyBinge)
		checkPages(t, db, uid, HistoryQuery{Limit: math.MaxInt})
	})

	t.Run("interleaved_multipage", func(t *testing.T) {
		t.Parallel()
		db, uid := seedHistoryScaleDB(t, 60, 10, historyInterleaved)
		checkPages(t, db, uid, HistoryQuery{Limit: 15})
	})

	t.Run("exclude_source_per_chapter_and_work", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		otherSrc, err := f.db.UpsertSource(ctx, model.Source{Key: "synth-other", Kind: model.SourcePlugin, Name: "Other", Lang: "en"})
		if err != nil {
			t.Fatal(err)
		}
		mA, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{
			{URL: "/eq/a1", Title: "A1", Genres: []string{"A"}},
			{URL: "/eq/a2", Title: "A2", Genres: []string{"B"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		mB, err := f.db.AddBrowsedManga(ctx, otherSrc, []model.MangaInfo{
			{URL: "/eq/b1", Title: "B1", Genres: []string{"C"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		base := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
		allManga := []model.MangaID{mA[0].ID, mA[1].ID, mB[0].ID}
		for idx, mid := range allManga {
			res, err := f.db.SyncChapters(ctx, mid, []model.ChapterInfo{
				{URL: fmt.Sprintf("eq/%d/1", idx), Name: "Ch 1", Number: 1, SourceOrder: 2},
				{URL: fmt.Sprintf("eq/%d/2", idx), Name: "Ch 2", Number: 2, SourceOrder: 1},
				{URL: fmt.Sprintf("eq/%d/3", idx), Name: "Ch 3", Number: 3, SourceOrder: 0},
			})
			if err != nil {
				t.Fatal(err)
			}
			for j, cid := range res.IDs {
				if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{cid}, StatePatch{
					Read:   ptr(true),
					ReadAt: base.Add(time.Duration(idx*10+j) * time.Minute),
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
		work, _, err := f.db.SaveWork(ctx, f.alice, 0, 0, mA[0].ID, []model.MangaID{mA[0].ID, mB[0].ID})
		if err != nil {
			t.Fatal(err)
		}
		checkPages(t, f.db, f.alice, HistoryQuery{Limit: 1, ExcludeSource: otherSrc})
		checkPages(t, f.db, f.alice, HistoryQuery{Limit: 2, PerChapter: true, ExcludeSource: otherSrc})
		checkPages(t, f.db, f.alice, HistoryQuery{Limit: 1, Work: work.ID})
		checkPages(t, f.db, f.alice, HistoryQuery{Limit: 1, Work: work.ID, ExcludeSource: otherSrc})
	})
}

func TestHistoryRejectsIncompletePage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(true), ReadAt: time.Unix(100, 0)}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.readTx(ctx, func(tx *sql.Tx) error {
		// Only the first chapter has history. A missing row must not look like the last page.
		entries, err := hydrateHistoryEntries(ctx, tx, f.alice, f.chapters[:2])
		if err == nil || len(entries) != 0 {
			t.Errorf("incomplete page returned %d entries, err = %v", len(entries), err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestHistoryConcurrentReadWriteConsistency exercises two-phase per-manga
// history pagination concurrently with chapter state updates
// under -race to verify read-snapshot consistency (no duplicate manga, strictly
// ordered entries, no errors).
func TestHistoryConcurrentReadWriteConsistency(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	var chapters []model.ChapterID
	for i := range 20 {
		ms, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{
			{URL: fmt.Sprintf("/conc/%d", i), Title: fmt.Sprintf("Conc %d", i)},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{
			{URL: fmt.Sprintf("conc/%d/1", i), Name: "Ch 1", Number: 1, SourceOrder: 1},
			{URL: fmt.Sprintf("conc/%d/2", i), Name: "Ch 2", Number: 2, SourceOrder: 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		chapters = append(chapters, res.IDs...)
	}
	base := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	for i, cid := range chapters {
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{cid}, StatePatch{
			Read:   ptr(true),
			ReadAt: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	done := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		for step := range 40 {
			cid := chapters[step%len(chapters)]
			if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{cid}, StatePatch{
				Read:   ptr(true),
				ReadAt: base.Add(time.Duration(100+step) * time.Second),
			}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				entries, next, err := f.db.History(ctx, f.alice, HistoryQuery{Limit: 10})
				if err != nil {
					errCh <- err
					return
				}
				seen := make(map[model.MangaID]bool, len(entries))
				for i, e := range entries {
					if seen[e.Manga.ID] {
						errCh <- fmt.Errorf("duplicate manga %d in single page", e.Manga.ID)
						return
					}
					seen[e.Manga.ID] = true
					if i > 0 {
						prev := entries[i-1]
						if e.State.LastReadAt.After(prev.State.LastReadAt) ||
							(e.State.LastReadAt.Equal(prev.State.LastReadAt) && e.Chapter.ID >= prev.Chapter.ID) {
							errCh <- fmt.Errorf("entries out of order at %d", i)
							return
						}
					}
				}
				if !next.ReadAt.IsZero() && len(entries) != 10 {
					errCh <- fmt.Errorf("non-zero next cursor with %d entries", len(entries))
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestLibraryItemsByIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)

	ms, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{
		{URL: "/comic/by-id-2", Title: "Second"},
		{URL: "/comic/by-id-3", Title: "Third"},
		{URL: "/comic/by-id-uncollected", Title: "Uncollected"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, m3, uncollected := ms[0].ID, ms[1].ID, ms[2].ID
	for _, mid := range []model.MangaID{m2, m3} {
		if err := f.db.AddToLibrary(ctx, f.alice, mid); err != nil {
			t.Fatal(err)
		}
	}
	catA, err := f.db.CreateCategory(ctx, f.alice, "Reading")
	if err != nil {
		t.Fatal(err)
	}
	catB, err := f.db.CreateCategory(ctx, f.alice, "Favorites")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{catA.ID, catB.ID}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, m2, []model.CategoryID{catB.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncChapters(ctx, m2, []model.ChapterInfo{
		{URL: "m2/1", Name: "第1话", Number: 1, SourceOrder: 1},
		{URL: "m2/2", Name: "第2话", Number: 2, SourceOrder: 0},
	}); err != nil {
		t.Fatal(err)
	}

	if empty, err := f.db.LibraryItemsByIDs(ctx, f.alice, nil); err != nil || len(empty) != 0 {
		t.Fatalf("LibraryItemsByIDs(nil) = %+v, %v", empty, err)
	}
	if empty, err := f.db.LibraryItemsByIDs(ctx, f.alice, []model.MangaID{uncollected, 999999}); err != nil || len(empty) != 0 {
		t.Fatalf("LibraryItemsByIDs(non-library) = %+v, %v", empty, err)
	}

	all, err := f.db.LibraryItems(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	wantSet := map[model.MangaID]bool{f.manga: true, m2: true}
	var want []LibraryItem
	for _, it := range all {
		if wantSet[it.MangaID] {
			want = append(want, it)
		}
	}
	got, err := f.db.LibraryItemsByIDs(ctx, f.alice, []model.MangaID{m2, f.manga, m2, uncollected, 999999})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LibraryItemsByIDs mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	if bobOnly, err := f.db.LibraryItemsByIDs(ctx, f.bob, []model.MangaID{m2}); err != nil || len(bobOnly) != 0 {
		t.Fatalf("bob LibraryItemsByIDs(m2) = %+v, %v", bobOnly, err)
	}
}

func TestClearHistoryWithActivityExcludeSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)

	localSrc, err := f.db.UpsertSource(ctx, model.Source{Key: "synthetic.local", Kind: model.SourcePlugin, Name: "SyntheticLocal", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	localMangaList, err := f.db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{{URL: "/local/book", Title: "Synthetic Local Book"}})
	if err != nil {
		t.Fatal(err)
	}
	localManga := localMangaList[0].ID
	localSync, err := f.db.SyncChapters(ctx, localManga, []model.ChapterInfo{
		{URL: "local/1", Name: "Ch 1", Number: 1, SourceOrder: 1},
		{URL: "local/2", Name: "Ch 2", Number: 2, SourceOrder: 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteCh1, remoteCh2 := f.chapters[0], f.chapters[1]
	localCh1, localCh2 := localSync.IDs[0], localSync.IDs[1]

	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	seedAll := func() {
		t.Helper()
		// remoteCh1 & localCh1: have last_read_at, history_residue, and read_event.
		for i, cid := range []model.ChapterID{remoteCh1, localCh1} {
			at := base.Add(time.Duration(i) * time.Minute)
			if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{cid}, StatePatch{Read: ptr(true), ReadAt: at}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.RecordReading(ctx, f.alice, []ReadSession{{
				Chapter:   cid,
				StartedAt: at,
				Duration:  90 * time.Second,
			}}); err != nil {
				t.Fatal(err)
			}
		}
		// remoteCh2 & localCh2: last_read_at IS NULL, but history_residue IS NOT NULL.
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{remoteCh2, localCh2}, StatePatch{Read: ptr(true)}); err != nil {
			t.Fatal(err)
		}
		if err := f.db.tx(ctx, func(tx *sql.Tx) error {
			for _, cid := range []model.ChapterID{remoteCh1, remoteCh2, localCh1, localCh2} {
				if _, err := tx.ExecContext(ctx, `UPDATE chapter_state SET history_residue = X'CAFE' WHERE user_id = ? AND chapter_id = ?`, f.alice, cid); err != nil {
					return err
				}
			}
			for _, row := range []struct {
				mid model.MangaID
				url string
			}{
				{f.manga, "fiction/1"},
				{f.manga, "fiction/orphan"},
				{localManga, "local/1"},
				{localManga, "local/orphan"},
			} {
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO mihon_orphan_history (user_id, manga_id, url, data) VALUES (?, ?, ?, X'BEEF')`,
					f.alice, row.mid, row.url); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	countResidue := func(cid model.ChapterID) int {
		t.Helper()
		var n int
		if err := f.db.r.QueryRowContext(ctx, `SELECT count(*) FROM chapter_state WHERE user_id = ? AND chapter_id = ? AND history_residue IS NOT NULL`, f.alice, cid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	countReadEvents := func(cid model.ChapterID) int {
		t.Helper()
		var n int
		if err := f.db.r.QueryRowContext(ctx, `SELECT count(*) FROM read_event WHERE user_id = ? AND chapter_id = ?`, f.alice, cid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	countOrphans := func(mid model.MangaID) int {
		t.Helper()
		var n int
		if err := f.db.r.QueryRowContext(ctx, `SELECT count(*) FROM mihon_orphan_history WHERE user_id = ? AND manga_id = ?`, f.alice, mid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 1. All=true with ExcludeSource=localSrc clears only remote rows and leaves all local rows intact.
	seedAll()
	n, changed, err := f.db.ClearHistoryWithActivity(ctx, f.alice, HistoryClear{All: true, ExcludeSource: localSrc})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || !changed {
		t.Fatalf("All with ExcludeSource: n=%d changed=%t, want n=1 changed=true", n, changed)
	}
	if st, err := f.db.ChapterStates(ctx, f.alice, f.manga); err != nil || !st[remoteCh1].LastReadAt.IsZero() {
		t.Fatalf("remoteCh1 last_read_at not cleared: %+v %v", st, err)
	}
	if countResidue(remoteCh1) != 0 || countResidue(remoteCh2) != 0 || countReadEvents(remoteCh1) != 0 || countOrphans(f.manga) != 0 {
		t.Fatalf("remote history artifacts not cleared: res1=%d res2=%d ev=%d orphan=%d",
			countResidue(remoteCh1), countResidue(remoteCh2), countReadEvents(remoteCh1), countOrphans(f.manga))
	}
	if st, err := f.db.ChapterStates(ctx, f.alice, localManga); err != nil || st[localCh1].LastReadAt.IsZero() {
		t.Fatalf("localCh1 last_read_at was cleared: %+v %v", st, err)
	}
	if countResidue(localCh1) != 1 || countResidue(localCh2) != 1 || countReadEvents(localCh1) != 1 || countOrphans(localManga) != 2 {
		t.Fatalf("local history artifacts were cleared: res1=%d res2=%d ev=%d orphan=%d",
			countResidue(localCh1), countResidue(localCh2), countReadEvents(localCh1), countOrphans(localManga))
	}

	// Repeat All=true with ExcludeSource=localSrc: no remote rows left -> n=0, changed=false.
	n, changed, err = f.db.ClearHistoryWithActivity(ctx, f.alice, HistoryClear{All: true, ExcludeSource: localSrc})
	if err != nil || n != 0 || changed {
		t.Fatalf("repeat All with ExcludeSource: n=%d changed=%t err=%v, want 0/false/nil", n, changed, err)
	}

	// 2. Manga & Chapters branches with ExcludeSource=localSrc also refuse to clear local rows.
	n, changed, err = f.db.ClearHistoryWithActivity(ctx, f.alice, HistoryClear{Manga: []model.MangaID{localManga}, ExcludeSource: localSrc})
	if err != nil || n != 0 || changed {
		t.Fatalf("Manga branch with ExcludeSource: n=%d changed=%t err=%v, want 0/false/nil", n, changed, err)
	}
	n, changed, err = f.db.ClearHistoryWithActivity(ctx, f.alice, HistoryClear{Chapters: []model.ChapterID{localCh1}, ExcludeSource: localSrc})
	if err != nil || n != 0 || changed {
		t.Fatalf("Chapters branch with ExcludeSource: n=%d changed=%t err=%v, want 0/false/nil", n, changed, err)
	}
	if countResidue(localCh1) != 1 || countReadEvents(localCh1) != 1 || countOrphans(localManga) != 2 {
		t.Fatalf("local rows modified by excluded Manga/Chapters clear")
	}

	// 3. ExcludeSource=0 clears everything including local rows.
	n, changed, err = f.db.ClearHistoryWithActivity(ctx, f.alice, HistoryClear{All: true})
	if err != nil || n != 1 || !changed {
		t.Fatalf("All with ExcludeSource=0: n=%d changed=%t err=%v, want 1/true/nil", n, changed, err)
	}
	if st, err := f.db.ChapterStates(ctx, f.alice, localManga); err != nil || !st[localCh1].LastReadAt.IsZero() {
		t.Fatalf("localCh1 not cleared when ExcludeSource=0: %+v %v", st, err)
	}
	if countResidue(localCh1) != 0 || countResidue(localCh2) != 0 || countReadEvents(localCh1) != 0 || countOrphans(localManga) != 0 {
		t.Fatalf("local artifacts not cleared when ExcludeSource=0: res1=%d res2=%d ev=%d orphan=%d",
			countResidue(localCh1), countResidue(localCh2), countReadEvents(localCh1), countOrphans(localManga))
	}
}
