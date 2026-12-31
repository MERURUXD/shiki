package store

import (
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func checkShelfVolumeRule(t *testing.T, f fixture, uid model.UserID, scope ShelfScope, c shelfRuleCheck, unverified bool) {
	t.Helper()
	ctx := t.Context()
	rules := []ShelfRule{{Field: c.field, Op: c.op, Number: c.number}}
	s, err := f.db.SaveShelf(ctx, uid, Shelf{Name: "Offline", Match: "all", Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.db.PreviewShelfForDevice(ctx, uid, s.ID, s.Match, rules, scope)
	if err != nil {
		t.Fatal(err)
	}
	list, err := f.db.ShelvesForDevice(ctx, uid, scope)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(list, func(r ShelfResult) bool { return r.ID == s.ID })
	if i < 0 {
		t.Fatalf("missing saved shelf %d", s.ID)
	}
	var matched, unknown, pending []model.MangaID
	if c.want == shelfYes {
		matched = []model.MangaID{f.manga}
	}
	if c.want == shelfUnknown {
		unknown = []model.MangaID{f.manga}
	}
	if unverified {
		pending = []model.MangaID{f.manga}
	}
	if !slices.Equal(p.Rules, []ShelfRulePreview{{Matched: len(matched), Unknown: len(unknown)}}) {
		t.Errorf("%s %s %d preview counts: %+v, want matched=%d unknown=%d", c.field, c.op, c.number, p.Rules, len(matched), len(unknown))
	}
	for stage, r := range map[string]ShelfResult{"preview": p.ShelfResult, "saved": list[i]} {
		if !slices.Equal(r.Matched, matched) || !slices.Equal(r.Unknown, unknown) || !slices.Equal(r.UnverifiedDownloads, pending) {
			t.Errorf("%s %s %d %s: matched=%v unknown=%v unverified=%v, want %v %v %v",
				c.field, c.op, c.number, stage, r.Matched, r.Unknown, r.UnverifiedDownloads, matched, unknown, pending)
		}
	}
}

func TestShelfUnverifiedDownloadsAcrossSources(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	src, err := f.db.UpsertSource(ctx, model.Source{Key: "alternate", Kind: model.SourcePlugin, Name: "Alternate", Lang: "en"})
	if err != nil {
		t.Fatal(err)
	}
	alt := addWorkManga(t, f.db, src, "/alternate")
	chs, err := f.db.SyncChapters(ctx, alt, []model.ChapterInfo{
		{URL: "/alt/1", Name: "Ch. 1", Number: 1, SourceOrder: 1},
		{URL: "/alt/2", Name: "Ch. 2", Number: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	createTestWork(t, f.db, f.alice, f.manga, f.manga, alt)
	finishShelfDownload(t, f, f.chapters[0], "one.cbz")
	scope := ShelfScope{DeviceChapterIDs: chs.IDs[:1], DownloadsMissing: true, CheckFile: func(string, int64) bool { return false }}
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfYes}, false)
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "gte", 2, shelfNo}, false)
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloadedUnread", "eq", 1, shelfYes}, false)
	checkShelfComparisons(t, f, scope, "downloaded", 1, true)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloadedUnread", "eq", 0, shelfYes}, false)

	// The alternate belongs to Alice's work only, and can also be hidden.
	checkShelfVolumeRule(t, f, f.bob, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfUnknown}, true)
	scope.ExcludeSource = src
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfUnknown}, true)
	scope.ExcludeSource = 0

	// Chapter two proves a lower bound while chapter one remains uncertain.
	scope.DeviceChapterIDs = chs.IDs[1:]
	checkShelfComparisons(t, f, scope, "downloaded", 1, false)
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "gte", 1, shelfYes}, false)
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfUnknown}, true)
	finishShelfDownload(t, f, f.chapters[1], "two.cbz")
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "gte", 2, shelfUnknown}, true)
	scope.DeviceChapterIDs = chs.IDs
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 2, shelfYes}, false)
}

func TestShelfUnverifiedDownloadsSingleSource(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	a := model.ChapterInfo{URL: "fiction/1", Name: "第1话", Number: 1, Scanlator: "A", SourceOrder: 1}
	b := model.ChapterInfo{URL: "fiction/b", Name: "第1话", Number: 1, Scanlator: "B"}
	sync := func(t *testing.T, chs ...model.ChapterInfo) []model.ChapterID {
		t.Helper()
		res, err := f.db.SyncChaptersByURL(ctx, f.manga, chs)
		if err != nil {
			t.Fatal(err)
		}
		return res.IDs
	}
	ids := sync(t, a, b)
	finishShelfDownload(t, f, ids[0], "one.cbz")
	scope := ShelfScope{DownloadsMissing: true, CheckFile: func(string, int64) bool { return false }}
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 0, shelfUnknown}, true)
	scope.DeviceChapterIDs = ids[1:]
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfYes}, false)
	checkShelfComparisons(t, f, scope, "downloadedUnread", 1, true)

	// A failed file check on a mounted volume definitively excludes the server copy.
	scope.DownloadsMissing = false
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfYes}, false)
	scope.DeviceChapterIDs = nil
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 0, shelfYes}, false)
	scope.DownloadsMissing = true
	scope.DeviceChapterIDs = []model.ChapterID{ids[0], ids[0]}
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfYes}, false)

	// Equal names without distinct labels are ambiguous. A withdrawn version
	// also cannot be verified via another ID, even with a matching name.
	b.Scanlator = ""
	for _, tc := range []struct {
		name string
		live []model.ChapterInfo
	}{{"ambiguous", []model.ChapterInfo{a, b}}, {"withdrawn", []model.ChapterInfo{b}}} {
		t.Run(tc.name, func(t *testing.T) {
			sync(t, tc.live...)
			scope.DeviceChapterIDs = ids[1:]
			checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfUnknown}, true)
			checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "gte", 1, shelfYes}, false)
			scope.DeviceChapterIDs = ids[:1]
			checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfUnknown}, false)
		})
	}
}

func TestShelfUnverifiedDownloadsMultipleVersions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ids := syncReconcileChapters(t, f,
		model.ChapterInfo{URL: "fiction/1", Name: "第1话", Number: 1, Scanlator: "A", SourceOrder: 3},
		model.ChapterInfo{URL: "fiction/b", Name: "第1话", Number: 1, Scanlator: "B", SourceOrder: 2},
		model.ChapterInfo{URL: "fiction/c", Name: "第1话", Number: 1, Scanlator: "C", SourceOrder: 1},
		model.ChapterInfo{URL: "fiction/2", Name: "第2话", Number: 2},
	).IDs
	finishShelfDownload(t, f, ids[0], "a.cbz")
	finishShelfDownload(t, f, ids[2], "c.cbz")
	scope := ShelfScope{DeviceChapterIDs: ids[1:2], DownloadsMissing: true, CheckFile: func(string, int64) bool { return false }}
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfYes}, false)
	finishShelfDownload(t, f, ids[3], "two.cbz")
	checkShelfVolumeRule(t, f, f.alice, scope, shelfRuleCheck{"downloaded", "eq", 1, shelfUnknown}, true)
	checkShelfComparisons(t, f, scope, "downloadedUnread", 1, false)
}
