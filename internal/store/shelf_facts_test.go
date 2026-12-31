package store

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func readShelfFacts(t *testing.T, db *DB, uid model.UserID) []shelfFacts {
	t.Helper()
	var facts []shelfFacts
	if err := db.readTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		facts, err = loadShelfFacts(t.Context(), tx, uid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return facts
}

func TestShelfFactsVersions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	src, err := f.db.UpsertSource(ctx, model.Source{Key: "second", Kind: model.SourcePlugin, Name: "Second", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	b := addWorkManga(t, f.db, src, "/second")
	if err := f.db.UpdateMangaDetails(ctx, b, model.MangaInfo{Title: "Second", Author: "Alice", Genres: []string{"Drama", "History"}}); err != nil {
		t.Fatal(err)
	}
	sync, err := f.db.SyncChapters(ctx, b, []model.ChapterInfo{{URL: "/one", Name: "第1话", Number: 1, SourceOrder: 1}, {URL: "/two", Name: "第2话", Number: 2}})
	if err != nil {
		t.Fatal(err)
	}
	w := createTestWork(t, f.db, f.alice, b, f.manga, b)
	cat, err := f.db.CreateCategory(ctx, f.alice, "Shelf")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetWorkMarks(ctx, f.alice, []WorkMarkEdit{
		{MangaID: b, WorkID: w.ID, Feature: "favorite", Value: "0"},
		{MangaID: b, WorkID: w.ID, Feature: "later", Value: "10"},
		{MangaID: b, WorkID: w.ID, Feature: "tags", Value: `{"add":["Custom"],"hide":["Drama"]}`},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.EnqueueDownloads(ctx, sync.IDs); err != nil {
		t.Fatal(err)
	}
	id := sync.IDs[0]
	if ok, err := f.db.StartDownload(ctx, id); !ok || err != nil {
		t.Fatalf("start: %v %v", ok, err)
	}
	if ok, err := f.db.FinishDownload(ctx, id, "one.cbz", 3, 10); !ok || err != nil {
		t.Fatalf("finish: %v %v", ok, err)
	}
	card := func(uid model.UserID) shelfFacts {
		t.Helper()
		got := readShelfFacts(t, f.db, uid)
		if len(got) != 1 {
			t.Fatalf("cards: %+v", got)
		}
		return got[0]
	}
	a := card(f.alice)
	if a.Work != w.ID || a.Primary != b ||
		!slices.Equal(a.Members, []model.MangaID{f.manga, b}) ||
		!slices.Equal(a.Sources, []model.SourceID{f.source, src}) ||
		!slices.Equal(a.Categories, append(markPresetIDs(t, f.db, f.alice), cat.ID)) || !a.Favorite || !a.Later ||
		!slices.Contains(a.Authors, "Alice") ||
		!slices.Contains(a.Genres, "Drama") ||
		!slices.Contains(a.Tags, "Custom") ||
		!slices.Contains(a.Tags, "History") ||
		slices.Contains(a.Tags, "Drama") {
		t.Fatalf("work: %+v", a)
	}
	if !a.Complete || a.Total != 2 || a.Unread != 2 ||
		a.DownloadedUnread != 1 ||
		a.Downloaded != 1 || a.Started || a.Updated.IsZero() {
		t.Fatalf("downloaded: %+v", a)
	}
	at := time.Unix(1700000000, 0)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters, StatePatch{Read: ptr(true), ReadAt: at}); err != nil {
		t.Fatal(err)
	}
	a = card(f.alice)
	if !a.Complete || a.Unread != 0 ||
		a.DownloadedUnread != 0 ||
		a.Downloaded != 1 || !a.Started || !a.LastRead.Equal(at) {
		t.Fatalf("read other version: %+v", a)
	}
	bob := card(f.bob)
	if bob.Work != 0 || bob.Primary != f.manga || bob.Unread != 2 || bob.Downloaded != 0 ||
		bob.Started || bob.Favorite || bob.Later || len(bob.Categories) != 0 || len(bob.Tags) != 0 {
		t.Fatalf("other account: %+v", bob)
	}
}

func TestShelfFactsUnknown(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	b := addWorkManga(t, f.db, f.source, "/missing")
	createTestWork(t, f.db, f.alice, f.manga, f.manga, b)
	check := func() {
		t.Helper()
		cards := readShelfFacts(t, f.db, f.alice)
		if len(cards) != 1 || cards[0].Complete {
			t.Fatalf("expected unknown: %+v", cards)
		}
	}
	check()
	if _, err := f.db.SyncChapters(ctx, b, []model.ChapterInfo{{URL: "/10", Name: "第10话", Number: 10}}); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := f.db.SyncChapters(ctx, b, []model.ChapterInfo{{URL: "/1", Name: "第1话", Number: 1}, {URL: "/1b", Name: "第1话", Number: 1}}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestShelfFactsLegacyAndEmpty(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	empty := addWorkManga(t, f.db, f.source, "/empty")
	addWorkManga(t, f.db, f.source, "/outside")
	if err := f.db.AddToLibrary(ctx, f.alice, empty); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{
		{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("later", empty)}: "10",
	}); err != nil {
		t.Fatal(err)
	}
	cards := readShelfFacts(t, f.db, f.alice)
	if len(cards) != 2 {
		t.Fatalf("unexpected library: %+v", cards)
	}
	for _, c := range cards {
		if c.Primary == empty {
			if c.Complete || !c.Later || !c.Updated.IsZero() {
				t.Fatalf("empty: %+v", c)
			}
		} else if c.Primary != f.manga || !c.Complete || c.Later || c.Total != 2 {
			t.Fatalf("loaded: %+v", c)
		}
	}
}

// markPresetIDs lists the user's favorite and later presets, in that order.
func markPresetIDs(t *testing.T, db *DB, uid model.UserID) []model.CategoryID {
	t.Helper()
	var ids []model.CategoryID
	for _, feature := range presetMarkFeatures {
		id, ok, err := markPreset(t.Context(), db.r, uid, feature)
		if err != nil || !ok {
			t.Fatalf("%s preset = %v, %v", feature, ok, err)
		}
		ids = append(ids, id)
	}
	return ids
}

func TestShelfUnreadMergedVersions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	src, err := f.db.UpsertSource(ctx, model.Source{Key: "second", Kind: model.SourcePlugin, Name: "Second", Lang: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	b := addWorkManga(t, f.db, src, "/second")
	createTestWork(t, f.db, f.alice, b, f.manga, b)
	load := func(mid model.MangaID, names ...string) []model.ChapterID {
		t.Helper()
		var chapters []model.ChapterInfo
		for i, name := range names {
			chapters = append(chapters, model.ChapterInfo{URL: "/" + name, Name: name, SourceOrder: len(names) - 1 - i})
		}
		got, err := f.db.SyncChapters(ctx, mid, chapters)
		if err != nil {
			t.Fatal(err)
		}
		return got.IDs
	}
	ids := load(f.manga, "第1话", "第1.5话", "第2话")
	load(b, "Ch.1", "Ch.1.5", "Ch.2")
	if err := f.db.PatchChapterStates(ctx, f.alice, ids, StatePatch{Read: ptr(true), ReadAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rules := []ShelfRule{{Field: "unread", Op: "gte", Number: 1}}
	saved, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Unread", Match: "all", Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		got, err := f.db.PreviewShelf(ctx, f.alice, 0, "all", rules)
		if err != nil {
			t.Fatal(err)
		}
		results, err := f.db.Shelves(ctx, f.alice)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(results, func(r ShelfResult) bool { return r.Shelf.ID == saved.ID })
		if i < 0 || !slices.Equal(results[i].Matched, got.Matched) || len(results[i].Unknown) != 0 {
			t.Fatalf("saved shelves %+v disagree with preview %+v", results, got)
		}
		card := readShelfFacts(t, f.db, f.alice)[0]
		if len(got.Unknown) != 0 || len(got.Matched) != want || card.Unread != want || card.Total != 3+want {
			t.Fatalf("want %d unread, got %+v, preview %+v", want, card, got)
		}
	}
	check(0)
	load(b, "Ch.1", "Ch.1.5", "Ch.2", "Ch.3")
	check(1)
}

func TestShelfDownloadEvidence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	rules := []ShelfRule{{Field: "downloaded", Op: "gte", Number: 1}}
	saved, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Available", Match: "all", Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	check := func(stage string, matched, unknown []model.MangaID) {
		t.Helper()
		got, err := f.db.PreviewShelf(ctx, f.alice, saved.ID, "all", rules)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Matched, matched) || !slices.Equal(got.Unknown, unknown) ||
			!slices.Equal(got.Rules, []ShelfRulePreview{{Matched: len(matched), Unknown: len(unknown)}}) {
			t.Errorf("%s preview: matched=%v unknown=%v rules=%+v, want matched=%v unknown=%v", stage, got.Matched, got.Unknown, got.Rules, matched, unknown)
		}
		listed := shelfResult(t, f.db, f.alice, saved.ID)
		if !slices.Equal(listed.Matched, matched) || !slices.Equal(listed.Unknown, unknown) {
			t.Errorf("%s saved: matched=%v unknown=%v, want matched=%v unknown=%v", stage, listed.Matched, listed.Unknown, matched, unknown)
		}
	}
	if _, err := f.db.EnqueueDownloads(ctx, f.chapters); err != nil {
		t.Fatal(err)
	}
	check("queued", nil, nil)
	id := f.chapters[0]
	if ok, err := f.db.StartDownload(ctx, id); !ok || err != nil {
		t.Fatalf("start: %v %v", ok, err)
	}
	check("downloading", nil, nil)
	if ok, err := f.db.FinishDownload(ctx, id, "one.cbz", 3, 10); !ok || err != nil {
		t.Fatalf("finish: %v %v", ok, err)
	}
	check("done", []model.MangaID{f.manga}, nil)

	empty := addWorkManga(t, f.db, f.source, "/empty")
	createTestWork(t, f.db, f.alice, empty, f.manga, empty)
	check("empty primary", []model.MangaID{empty}, nil)
	res, err := f.db.SyncChapters(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/2", Name: "第2话", Number: 2}})
	if err != nil || res.Missing != 1 {
		t.Fatalf("withdraw chapter: %+v %v", res, err)
	}
	check("withdrawn", []model.MangaID{empty}, nil)
	for _, uid := range []model.UserID{f.alice, f.bob} {
		got, err := f.db.PreviewShelf(ctx, uid, 0, "all", []ShelfRule{
			rules[0], {Field: "downloaded", Op: "eq", Number: 0},
			{Field: "downloaded", Op: "gte", Number: 2}, {Field: "downloaded", Op: "eq", Number: 1},
			{Field: "downloadedUnread", Op: "eq", Number: 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Matched) != 0 || len(got.Unknown) != 0 || got.Rules[0].Matched != 1 ||
			got.Rules[1].Matched != 0 || got.Rules[1].Unknown != 0 || got.Rules[2].Unknown != 1 ||
			got.Rules[3].Unknown != 1 || got.Rules[4].Unknown != 1 {
			t.Errorf("user %d: retained copy should prove presence only, got %+v", uid, got)
		}
	}
	if _, err := f.db.RemoveDownloads(ctx, []model.ChapterID{id}, true); err != nil {
		t.Fatal(err)
	}
	scope := ShelfScope{DeviceChapterIDs: []model.ChapterID{id}}
	got, err := f.db.PreviewShelfForDevice(ctx, f.alice, saved.ID, "all", rules, scope)
	if err != nil || !slices.Equal(got.Matched, []model.MangaID{empty}) || len(got.Unknown) != 0 {
		t.Fatalf("withdrawn device-only copy: %+v, %v", got, err)
	}
	check("no device copy supplied", nil, []model.MangaID{empty})
}

func TestShelfDeviceVersions(t *testing.T) {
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
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[1:], StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	one := f.chapters[0]
	if _, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{one}); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.db.StartDownload(ctx, one); !ok || err != nil {
		t.Fatalf("start: %v %v", ok, err)
	}
	if ok, err := f.db.FinishDownload(ctx, one, "one.cbz", 3, 10); !ok || err != nil {
		t.Fatalf("finish: %v %v", ok, err)
	}
	rules := []ShelfRule{{Field: "downloaded", Op: "eq", Number: 2}, {Field: "downloadedUnread", Op: "eq", Number: 1}}
	s, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "On device", Match: "all", Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ids  []model.ChapterID
		want []model.MangaID
	}{
		{[]model.ChapterID{one, one, chs.IDs[0]}, nil},
		{[]model.ChapterID{chs.IDs[1]}, []model.MangaID{f.manga}},
		{[]model.ChapterID{one, chs.IDs[0], chs.IDs[1], chs.IDs[1]}, []model.MangaID{f.manga}},
		{nil, nil},
	} {
		scope := ShelfScope{DeviceChapterIDs: tc.ids}
		got, err := f.db.PreviewShelfForDevice(ctx, f.alice, s.ID, "all", rules, scope)
		if err != nil || !slices.Equal(got.Matched, tc.want) || len(got.Unknown) != 0 || got.Rules[1].Matched != 1 {
			t.Fatalf("device %v preview: %+v, %v", tc.ids, got, err)
		}
		results, err := f.db.ShelvesForDevice(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(results, func(r ShelfResult) bool { return r.ID == s.ID })
		if i < 0 || !slices.Equal(results[i].Matched, tc.want) || len(results[i].Unknown) != 0 {
			t.Fatalf("device %v saved: %+v", tc.ids, results)
		}
	}
	if got, err := f.db.DownloadWork(ctx, f.alice, f.manga, s.ID); err != nil || got.ShelfMatch || s.BackgroundBlock() != "downloadDependent" {
		t.Fatalf("automatic download: %+v, %v", got, err)
	}
}

func finishShelfDownload(t *testing.T, f fixture, id model.ChapterID, file string) {
	t.Helper()
	ctx := t.Context()
	if _, err := f.db.EnqueueDownloads(ctx, []model.ChapterID{id}); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.db.StartDownload(ctx, id); !ok || err != nil {
		t.Fatalf("start: %v %v", ok, err)
	}
	if ok, err := f.db.FinishDownload(ctx, id, file, 3, 10); !ok || err != nil {
		t.Fatalf("finish: %v %v", ok, err)
	}
}

func checkShelfDownloadBound(t *testing.T, f fixture, scope ShelfScope, s Shelf, excluded bool) {
	t.Helper()
	ctx := t.Context()
	p, err := f.db.PreviewShelfForDevice(ctx, f.alice, s.ID, s.Match, s.Rules, scope)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Rules, []ShelfRulePreview{{Matched: 1}}) {
		t.Errorf("%+v preview rules = %+v, want one match", s.Rules, p.Rules)
	}
	results, err := f.db.ShelvesForDevice(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(results, func(r ShelfResult) bool { return r.ID == s.ID })
	if i < 0 {
		t.Fatalf("saved shelf %d missing", s.ID)
	}
	var matched, omitted []model.MangaID
	if excluded {
		omitted = []model.MangaID{f.manga}
	} else {
		matched = []model.MangaID{f.manga}
	}
	for stage, got := range map[string]ShelfResult{"preview": p.ShelfResult, "saved": results[i]} {
		if !slices.Equal(got.Matched, matched) || !slices.Equal(got.Excluded, omitted) || len(got.Unknown) != 0 {
			t.Errorf("%s %+v matched=%v excluded=%v unknown=%v, want matched=%v excluded=%v", stage, s.Rules, got.Matched, got.Excluded, got.Unknown, matched, omitted)
		}
	}
	if plan, err := f.db.DownloadWork(ctx, f.alice, f.manga, s.ID); err != nil || plan.ShelfMatch || s.BackgroundBlock() != "downloadDependent" {
		t.Fatalf("automatic selection: %+v, %v", plan, err)
	}
}

type shelfRuleCheck struct {
	field, op string
	number    int64
	want      shelfMatch
}

func checkShelfRuleCounts(t *testing.T, f fixture, scope ShelfScope, checks ...shelfRuleCheck) {
	t.Helper()
	rules := make([]ShelfRule, len(checks))
	for i, c := range checks {
		rules[i] = ShelfRule{Field: c.field, Op: c.op, Number: c.number}
	}
	p, err := f.db.PreviewShelfForDevice(t.Context(), f.alice, 0, "all", rules, scope)
	if err != nil || len(p.Rules) != len(checks) {
		t.Fatalf("preview: %+v, %v", p, err)
	}
	for i, got := range p.Rules {
		var matched, unknown int
		switch checks[i].want {
		case shelfYes:
			matched = 1
		case shelfUnknown:
			unknown = 1
		}
		if got.Matched != matched || got.Unknown != unknown {
			t.Errorf("%+v matched=%d unknown=%d, want matched=%d unknown=%d", rules[i], got.Matched, got.Unknown, matched, unknown)
		}
	}
}

func checkShelfComparisons(t *testing.T, f fixture, scope ShelfScope, field string, n int64, exact bool) {
	t.Helper()
	equal, greater := shelfUnknown, shelfUnknown
	if exact {
		equal, greater = shelfYes, shelfNo
	}
	checkShelfRuleCounts(t, f, scope,
		shelfRuleCheck{field, "gte", n - 1, shelfYes},
		shelfRuleCheck{field, "eq", n - 1, shelfNo},
		shelfRuleCheck{field, "lte", n - 1, shelfNo},
		shelfRuleCheck{field, "gte", n, shelfYes},
		shelfRuleCheck{field, "eq", n, equal},
		shelfRuleCheck{field, "lte", n, equal},
		shelfRuleCheck{field, "gte", n + 1, greater},
		shelfRuleCheck{field, "eq", n + 1, greater},
		shelfRuleCheck{field, "lte", n + 1, equal},
	)
}

func TestShelfDownloadedLowerBound(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ids := syncReconcileChapters(t, f,
		model.ChapterInfo{URL: "fiction/1", Name: "第1话", Number: 1, SourceOrder: 1},
		model.ChapterInfo{URL: "fiction/1.5", Name: "第1.5话", Number: 1.5},
	).IDs
	scope := ShelfScope{DeviceChapterIDs: []model.ChapterID{ids[0], ids[1], ids[1]}}
	rules := []ShelfRule{{Field: "downloaded", Op: "gte", Number: 2}}
	s, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "Two downloads", Match: "all", Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	checkShelfComparisons(t, f, scope, "downloaded", 2, true)
	empty := addWorkManga(t, f.db, f.source, "/empty")
	createTestWork(t, f.db, f.alice, f.manga, f.manga, empty)
	checkShelfDownloadBound(t, f, scope, s, false)
	checkShelfComparisons(t, f, scope, "downloaded", 2, false)
	checkShelfRuleCounts(t, f, scope, shelfRuleCheck{"unread", "eq", 2, shelfUnknown}, shelfRuleCheck{"started", "isNot", 0, shelfUnknown})
	checkShelfRuleCounts(t, f, ShelfScope{}, shelfRuleCheck{"downloaded", "gte", 2, shelfUnknown})
	finishShelfDownload(t, f, ids[0], "one.cbz")
	checkShelfComparisons(t, f, scope, "downloaded", 2, false)
	finishShelfDownload(t, f, ids[1], "half.cbz")
	checkShelfDownloadBound(t, f, ShelfScope{}, s, false)
	if err := f.db.SetShelfOverrides(ctx, f.alice, s.ID, []model.MangaID{empty}, ShelfExclude); err != nil {
		t.Fatal(err)
	}
	checkShelfDownloadBound(t, f, scope, s, true)
}

func TestShelfDownloadedConflicts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	alt := addWorkManga(t, f.db, f.source, "/alternate")
	empty := addWorkManga(t, f.db, f.source, "/empty")
	createTestWork(t, f.db, f.alice, f.manga, f.manga, alt, empty)
	check := func(chapters ...model.ChapterInfo) {
		t.Helper()
		res, err := f.db.SyncChapters(ctx, alt, chapters)
		if err != nil {
			t.Fatal(err)
		}
		scope := ShelfScope{DeviceChapterIDs: append(res.IDs, f.chapters[0])}
		checkShelfComparisons(t, f, scope, "downloaded", 1, false)
		checkShelfRuleCounts(t, f, scope, shelfRuleCheck{"downloadedUnread", "gte", 1, shelfUnknown})
	}
	check(model.ChapterInfo{URL: "/one", Name: "Ch.1", Number: 1})
	check(model.ChapterInfo{URL: "/ten", Name: "Ch.10", Number: 10})
	if _, err := f.db.SyncChapters(ctx, empty, []model.ChapterInfo{{URL: "/one", Name: "Ch.1", Number: 1}}); err != nil {
		t.Fatal(err)
	}
	check(model.ChapterInfo{URL: "/a", Name: "第1话", Number: 1}, model.ChapterInfo{URL: "/b", Name: "第1话", Number: 1})
	check(model.ChapterInfo{URL: "/up", Name: "第1话上", Number: 1}, model.ChapterInfo{URL: "/down", Name: "第1话下", Number: 1})
}

func TestShelfDownloadedUnreadLowerBound(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	finishShelfDownload(t, f, f.chapters[1], "two.cbz")
	rules := []ShelfRule{{Field: "downloadedUnread", Op: "gte", Number: 1}}
	s, err := f.db.SaveShelf(ctx, f.alice, Shelf{Name: "To read offline", Match: "all", Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	syncReconcileChapters(t, f, model.ChapterInfo{URL: "fiction/2", Name: "第2话", Number: 2})
	checkShelfComparisons(t, f, ShelfScope{}, "downloadedUnread", 1, true)
	scope := ShelfScope{DeviceChapterIDs: f.chapters}
	checkShelfDownloadBound(t, f, scope, s, false)
	checkShelfComparisons(t, f, scope, "downloadedUnread", 1, false)
	checkShelfRuleCounts(t, f, scope, shelfRuleCheck{"unread", "eq", 1, shelfYes})
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	checkShelfComparisons(t, f, scope, "downloadedUnread", 1, false)
	alt := addWorkManga(t, f.db, f.source, "/alternate")
	res, err := f.db.SyncChapters(ctx, alt, []model.ChapterInfo{{URL: "/two", Name: "Ch.2", Number: 2}})
	if err != nil {
		t.Fatal(err)
	}
	createTestWork(t, f.db, f.alice, f.manga, f.manga, alt)
	if err := f.db.PatchChapterStates(ctx, f.alice, res.IDs, StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	checkShelfRuleCounts(t, f, scope, shelfRuleCheck{"downloadedUnread", "gte", 1, shelfUnknown},
		shelfRuleCheck{"downloadedUnread", "eq", 0, shelfUnknown}, shelfRuleCheck{"downloadedUnread", "lte", 0, shelfUnknown})
}

func TestShelfDownloadedUnreadReplacement(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	finishShelfDownload(t, f, f.chapters[0], "old.cbz")
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	res, err := f.db.SyncChaptersByURL(ctx, f.manga, []model.ChapterInfo{{URL: "/replacement", Name: "第1话", Number: 1}})
	if err != nil || res.Missing != 2 {
		t.Fatalf("replace: %+v, %v", res, err)
	}
	scope := ShelfScope{DeviceChapterIDs: res.IDs}
	checkShelfRuleCounts(t, f, scope, shelfRuleCheck{"downloadedUnread", "gte", 1, shelfUnknown},
		shelfRuleCheck{"downloadedUnread", "eq", 0, shelfUnknown}, shelfRuleCheck{"unread", "eq", 1, shelfYes})
}
