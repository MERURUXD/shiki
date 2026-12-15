package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestMangaSummaries(t *testing.T) {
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
	if b := lib[0]; b.MangaID != f.manga || b.UnreadCount != 2 || b.DownloadedCount != 1 || b.LastReadChapter != nil || !b.LastReadAt.IsZero() {
		t.Fatalf("bob's entry = %+v", b)
	}
	if u := lib[0].FirstUnreadChapter; u == nil || u.ID != c1 || u.Name != "第1话" || u.Number != 1 || !u.LastReadAt.IsZero() {
		t.Fatalf("bob's first unread = %+v", u)
	}
	if none, err := f.db.MangaSummaries(ctx, f.alice, nil); err != nil || len(none) != 0 {
		t.Fatalf("no ids = %+v, %v", none, err)
	}
}

// Reading goes on from the earliest unread chapter the source still lists,
// with what the user did in it so far.
func TestFirstUnreadChapter(t *testing.T) {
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

// TestHistoryPagesOneEntryPerManga: listing history by manga gives, page by
// page and in history order, the last read chapter of each manga, also when
// chapters of several manga share a read time, a manga was read in one long
// run, or the history is scoped to a work.
func TestHistoryPagesOneEntryPerManga(t *testing.T) {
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
