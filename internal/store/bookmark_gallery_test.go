package store

import (
	"errors"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestBookmarkGalleryIsolation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	cid := f.chapters[0]
	k := model.MetaKey{Scope: model.MetaChapter, TargetID: int64(cid), Key: pageBookmarkMetaKey}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{k: "0,4"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, "UPDATE chapter SET missing_since=1 WHERE id=?", cid); err != nil {
		t.Fatal(err)
	}
	q := BookmarkQuery{Limit: 10}
	entries, _, err := f.db.PageBookmarks(ctx, f.bob, q)
	if err != nil || len(entries) != 0 {
		t.Fatalf("other account: %+v, %v", entries, err)
	}
	entries, _, err = f.db.PageBookmarks(ctx, f.alice, q)
	if err != nil || len(entries) != 2 || !entries[0].Missing || entries[0].Work != 0 {
		t.Fatalf("missing standalone: %+v, %v", entries, err)
	}
	q.Work = 1234
	if _, _, err := f.db.PageBookmarks(ctx, f.bob, q); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown work: %v", err)
	}
}

func TestPageBookmarksExcludeSource(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	hiddenSrc, err := f.db.UpsertSource(ctx, model.Source{Key: "local:bm-hidden", Kind: model.SourcePlugin, Name: "HiddenLocal", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	hidManga, err := f.db.AddBrowsedManga(ctx, hiddenSrc, []model.MangaInfo{{URL: "/local/bm", Title: "HiddenBM"}})
	if err != nil {
		t.Fatal(err)
	}
	hidSync, err := f.db.SyncChapters(ctx, hidManga[0].ID, []model.ChapterInfo{
		{URL: "/local/bm/1", Name: "Ch 1", Number: 1, SourceOrder: 0},
		{URL: "/local/bm/2", Name: "Ch 2", Number: 2, SourceOrder: 1},
		{URL: "/local/bm/3", Name: "Ch 3", Number: 3, SourceOrder: 2},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Older visible bookmarks (2 pages on f.chapters[0], 1 page on f.chapters[1]).
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaChapter, TargetID: int64(f.chapters[0]), Key: pageBookmarkMetaKey}: "1,2",
		{Scope: model.MetaChapter, TargetID: int64(f.chapters[1]), Key: pageBookmarkMetaKey}: "3",
	}); err != nil {
		t.Fatal(err)
	}
	// Newer hidden bookmarks exceeding limit.
	for _, cid := range hidSync.IDs {
		tick()
		if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
			{Scope: model.MetaChapter, TargetID: int64(cid), Key: pageBookmarkMetaKey}: "5",
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.db.SetMeta(ctx, f.bob, map[model.MetaKey]string{
			{Scope: model.MetaChapter, TargetID: int64(cid), Key: pageBookmarkMetaKey}: "5",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Paginate Alice with hiddenSrc excluded and limit=2 -> page 1 has 2 visible, page 2 has 1 visible and zero next.
	p1, next, err := f.db.PageBookmarks(ctx, f.alice, BookmarkQuery{Limit: 2, ExcludeSource: hiddenSrc})
	if err != nil || len(p1) != 2 || next.ID == 0 {
		t.Fatalf("page 1 = %+v, next=%+v, err=%v", p1, next, err)
	}
	for _, e := range p1 {
		if e.Source == hiddenSrc {
			t.Fatalf("page 1 leaked hidden source: %+v", e)
		}
	}
	p2, next, err := f.db.PageBookmarks(ctx, f.alice, BookmarkQuery{Limit: 2, Before: next, ExcludeSource: hiddenSrc})
	if err != nil || len(p2) != 1 || next.ID != 0 || p2[0].Source == hiddenSrc {
		t.Fatalf("page 2 = %+v, next=%+v, err=%v", p2, next, err)
	}

	// Bob has only hidden bookmarks -> empty page and zero next.
	empty, next, err := f.db.PageBookmarks(ctx, f.bob, BookmarkQuery{Limit: 2, ExcludeSource: hiddenSrc})
	if err != nil || len(empty) != 0 || next.ID != 0 {
		t.Fatalf("all-hidden = %+v, next=%+v, err=%v", empty, next, err)
	}
}
