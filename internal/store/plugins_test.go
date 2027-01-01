package store

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/chapteralias"
	"github.com/MERURUXD/shiki/internal/model"
)

// importForeign seeds what a backup import of a foreign source leaves: a
// manga with read chapters in alice's library.
func importForeign(t *testing.T, f fixture, mihon int64, url string) (model.SourceID, model.MangaID, []model.ChapterID) {
	t.Helper()
	ctx := context.Background()
	src, err := f.db.ResolveMihonSource(ctx, mihon, "外来源")
	if err != nil {
		t.Fatal(err)
	}
	ms, err := f.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: url, Title: "外来", Description: "旧简介"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: url + "/1", Name: "第1话", Number: 1}, {URL: url + "/2", Name: "第2话", Number: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, ms[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, res.IDs[:1], StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	return src, ms[0].ID, res.IDs
}

func TestInstallPluginManifestSize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	const manifest = `{"abi":1,"id":"fiction","version":"1.0.0","sources":[{"key":"fiction","name":"虚构漫画","lang":"zh"}]}`
	const limit = 1 << 20
	rec := PluginRecord{ID: "fiction", Version: "1.0.0", Manifest: []byte(manifest + strings.Repeat(" ", limit-len(manifest)))}
	if _, err := f.db.InstallPlugin(ctx, rec, nil); err != nil {
		t.Fatalf("manifest at byte limit: %v", err)
	}
	update := PluginRecord{ID: rec.ID, Version: "1.1.0", Manifest: append(slices.Clone(rec.Manifest), ' ')}
	if _, err := f.db.InstallPlugin(ctx, update, nil); !errors.Is(err, model.ErrInvalid) {
		t.Errorf("manifest over byte limit: got %v, want ErrInvalid", err)
	}
	got, err := f.db.Plugin(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != rec.Version || !slices.Equal(got.Manifest, rec.Manifest) {
		t.Errorf("original registration changed: version %s, manifest %d bytes", got.Version, len(got.Manifest))
	}
}

func TestInstallTakesOverForeignSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	foreign, manga, chapters := importForeign(t, f, 42, "/comic/a")
	cat, err := f.db.CreateCategory(ctx, f.alice, "收藏")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, manga, []model.CategoryID{cat.ID}); err != nil {
		t.Fatal(err)
	}

	res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0", SHA256: "x", Manifest: []byte(`{}`)},
		[]PluginSource{{Key: "site", Name: "站点", Lang: "zh", MihonIDs: []int64{42, 43}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.MovedManga != 1 || res.MergedManga != 0 {
		t.Fatalf("install = %+v", res)
	}
	m := mustManga(t, f.db, manga)
	src, err := f.db.Source(ctx, m.SourceID)
	if err != nil || src.Key != "site" || src.PluginID != "p" || src.Kind != model.SourcePlugin {
		t.Fatalf("source = %+v, %v", src, err)
	}
	if _, err := f.db.Source(ctx, foreign); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("emptied foreign source kept: %v", err)
	}
	if served, _ := f.db.MihonSourceServed(ctx, 43); !served {
		t.Fatal("unclaimed Mihon id not registered")
	}
	states, _ := f.db.ChapterStates(ctx, f.alice, manga)
	if !states[chapters[0]].Read {
		t.Fatal("reading state lost")
	}
	lib, _ := f.db.LibraryItems(ctx, f.alice)
	found := false
	for _, it := range lib {
		if it.Manga.ID == manga && len(it.Categories) == 1 && it.Categories[0] == cat.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("library entry or category lost: %+v", lib)
	}

	// A later import of the same Mihon id lands on the plugin source.
	again, err := f.db.ResolveMihonSource(ctx, 42, "")
	if err != nil || again != m.SourceID {
		t.Fatalf("resolve after takeover = %d, %v", again, err)
	}
}

func TestInstallMergesCollidingManga(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"}, []PluginSource{{Key: "site", Name: "站点"}}); err != nil {
		t.Fatal(err)
	}
	native, _ := f.db.Sources(ctx)
	var site model.SourceID
	for _, s := range native {
		if s.Key == "site" {
			site = s.ID
		}
	}
	// The user browsed the native source and read chapter 2 there...
	ms, _ := f.db.AddBrowsedManga(ctx, site, []model.MangaInfo{{URL: "/comic/a", Title: "原生"}})
	nat, _ := f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "/comic/a/2", Name: "第2话", Number: 2}})
	if err := f.db.PatchChapterStates(ctx, f.bob, nat.IDs, StatePatch{Bookmarked: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	// ...and also has it from an imported backup under a foreign source.
	_, foreignManga, foreignChapters := importForeign(t, f, 42, "/comic/a")
	if err := f.db.PatchChapterStates(ctx, f.alice, foreignChapters[1:], StatePatch{LastPage: ptr(4)}); err != nil {
		t.Fatal(err)
	}

	// Alice tracks both; on the same tracker the destination's record wins.
	for _, tr := range []model.Track{
		{UserID: f.alice, MangaID: foreignManga, Tracker: model.TrackerAniList, RemoteID: 5},
		{UserID: f.alice, MangaID: foreignManga, Tracker: model.TrackerBangumi, RemoteID: 8},
		{UserID: f.alice, MangaID: ms[0].ID, Tracker: model.TrackerAniList, RemoteID: 7},
	} {
		if _, err := f.db.SaveTrack(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}

	res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{{Key: "site", Name: "站点", MihonIDs: []int64{42}}})
	if err != nil || res.MergedManga != 1 {
		t.Fatalf("update = %+v, %v", res, err)
	}
	if _, err := f.db.Manga(ctx, foreignManga); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("merged manga kept")
	}
	m := mustManga(t, f.db, ms[0].ID)
	if m.Title != "原生" || m.Description != "旧简介" {
		t.Fatalf("merged metadata = %+v", m)
	}
	chs := chaptersByURL(t, f.db, m.ID)
	if len(chs) != 2 || chs["/comic/a/2"].ID != nat.IDs[0] || chs["/comic/a/1"].ID != foreignChapters[0] {
		t.Fatalf("chapters = %+v", chs)
	}
	a, _ := f.db.ChapterStates(ctx, f.alice, m.ID)
	b, _ := f.db.ChapterStates(ctx, f.bob, m.ID)
	if !a[foreignChapters[0]].Read || a[nat.IDs[0]].LastPage != 4 || !b[nat.IDs[0]].Bookmarked {
		t.Fatalf("states: alice %+v, bob %+v", a, b)
	}
	if lib, _ := f.db.LibraryItems(ctx, f.alice); !containsManga(lib, m.ID) {
		t.Fatal("alice's library entry not moved")
	}
	tracks, _ := f.db.Tracks(ctx, f.alice)
	if len(tracks) != 2 || tracks[0].MangaID != m.ID || tracks[0].RemoteID != 7 || tracks[1].MangaID != m.ID || tracks[1].RemoteID != 8 {
		t.Fatalf("tracks = %+v", tracks)
	}
}

// TestInstallRenamedSourceKeepsData: an update that renames a source but
// keeps its Mihon id moves the manga and the admin's settings to the new
// key, and gives up the Mihon ids it no longer declares.
func TestInstallRenamedSourceKeepsData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"},
		[]PluginSource{{Key: "old", Name: "旧", MihonIDs: []int64{42, 43}}}); err != nil {
		t.Fatal(err)
	}
	old, err := f.db.ResolveMihonSource(ctx, 42, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, 'mirror', 'keep-me')`, old); err != nil {
		t.Fatal(err)
	}
	ms, _ := f.db.AddBrowsedManga(ctx, old, []model.MangaInfo{{URL: "/comic/a", Title: "A"}})
	chs, _ := f.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "/comic/a/1", Name: "第1话", Number: 1}})
	if err := f.db.AddToLibrary(ctx, f.alice, ms[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, chs.IDs, StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}

	res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"},
		[]PluginSource{{Key: "new", Name: "新", MihonIDs: []int64{42}}})
	if err != nil || res.MovedManga != 1 || !slices.Equal(res.Released, []string{"old"}) {
		t.Fatalf("update = %+v, %v", res, err)
	}
	m := mustManga(t, f.db, ms[0].ID)
	if src, _ := f.db.Source(ctx, m.SourceID); src.Key != "new" || src.PluginID != "p" {
		t.Fatalf("source = %+v", src)
	}
	if _, err := f.db.Source(ctx, old); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("old source kept: %v", err)
	}
	if v, _ := f.db.SourceSettings(ctx, m.SourceID); v["mirror"] != "keep-me" {
		t.Fatalf("settings after rename = %v", v)
	}
	if st, _ := f.db.ChapterStates(ctx, f.alice, m.ID); !st[chs.IDs[0]].Read {
		t.Fatal("reading state lost")
	}
	if lib, _ := f.db.LibraryItems(ctx, f.alice); !containsManga(lib, m.ID) {
		t.Fatal("library entry lost")
	}

	// 43 is no longer claimed: backups naming it report a missing source,
	// and another plugin may take it.
	if served, _ := f.db.MihonSourceServed(ctx, 43); served {
		t.Fatal("dropped Mihon id still served")
	}
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "q", Version: "1.0.0"},
		[]PluginSource{{Key: "other", Name: "别的", MihonIDs: []int64{43}}}); err != nil {
		t.Fatalf("another plugin claiming the dropped id: %v", err)
	}

	// Two of the plugin's sources cannot answer the same Mihon id.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.2.0"}, []PluginSource{
		{Key: "new", Name: "新", MihonIDs: []int64{42}}, {Key: "newer", Name: "更新", MihonIDs: []int64{42}},
	}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("two sources, one Mihon id: %v", err)
	}
}

// TestInstallSplitsSource: an update may hand one of a source's Mihon ids
// to a new source of the plugin. Its manga stay, since nothing tells which
// Mihon id brought them.
func TestInstallSplitsSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"},
		[]PluginSource{{Key: "site", Name: "站点", MihonIDs: []int64{42, 43}}}); err != nil {
		t.Fatal(err)
	}
	site, _ := f.db.ResolveMihonSource(ctx, 42, "")
	ms, _ := f.db.AddBrowsedManga(ctx, site, []model.MangaInfo{{URL: "/comic/a", Title: "A"}})

	res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{
		{Key: "site", Name: "站点", MihonIDs: []int64{42}}, {Key: "novel", Name: "小说", MihonIDs: []int64{43}},
	})
	if err != nil || res.MovedManga != 0 || len(res.Released) != 0 {
		t.Fatalf("split = %+v, %v", res, err)
	}
	novel, _ := f.db.ResolveMihonSource(ctx, 43, "")
	if src, _ := f.db.Source(ctx, novel); src.Key != "novel" {
		t.Fatalf("43 answers to %+v", src)
	}
	if m := mustManga(t, f.db, ms[0].ID); m.SourceID != site {
		t.Fatalf("manga moved to source %d", m.SourceID)
	}
}

// TestInstallSplitsDroppedSourceInAnyOrder: a dropped source whose Mihon
// ids go to several new sources has its manga taken by the one claiming
// its smallest id, whatever order the manifest lists them in.
func TestInstallSplitsDroppedSourceInAnyOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	low := PluginSource{Key: "low", Name: "低", MihonIDs: []int64{42}}
	high := PluginSource{Key: "high", Name: "高", MihonIDs: []int64{43}}
	for _, order := range [][]PluginSource{{low, high}, {high, low}} {
		f := newFixture(t)
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"},
			[]PluginSource{{Key: "site", Name: "站点", MihonIDs: []int64{42, 43}}}); err != nil {
			t.Fatal(err)
		}
		site, _ := f.db.ResolveMihonSource(ctx, 42, "")
		ms, _ := f.db.AddBrowsedManga(ctx, site, []model.MangaInfo{{URL: "/comic/a", Title: "A"}})
		res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, order)
		if err != nil || res.MovedManga != 1 || !slices.Equal(res.Released, []string{"site"}) {
			t.Fatalf("%s first: update = %+v, %v", order[0].Key, res, err)
		}
		if src, _ := f.db.Source(ctx, mustManga(t, f.db, ms[0].ID).SourceID); src.Key != "low" {
			t.Fatalf("%s first: manga went to %q", order[0].Key, src.Key)
		}
		for _, s := range order {
			id, _ := f.db.ResolveMihonSource(ctx, s.MihonIDs[0], "")
			if src, _ := f.db.Source(ctx, id); src.Key != s.Key {
				t.Fatalf("%s first: %d answers to %q", order[0].Key, s.MihonIDs[0], src.Key)
			}
		}
	}
}

// TestInstallReusedSourceIDStaysServed: a source merged away frees its id,
// which a source added in the same update may take; that one must still be
// served.
func TestInstallReusedSourceIDStaysServed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"}, []PluginSource{
		{Key: "site", Name: "站点", MihonIDs: []int64{42}}, {Key: "old", Name: "旧", MihonIDs: []int64{43}},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{
		{Key: "site", Name: "站点", MihonIDs: []int64{42, 43}}, {Key: "fresh", Name: "新增", MihonIDs: []int64{44}},
	})
	if err != nil || !slices.Equal(res.Released, []string{"old"}) {
		t.Fatalf("update = %+v, %v", res, err)
	}
	if served, _ := f.db.MihonSourceServed(ctx, 44); !served {
		t.Fatal("source added by the update is not served")
	}
}

// TestUninstalledSourceIsNotServed: after an uninstall, a backup naming the
// plugin's Mihon ids reports them missing.
func TestUninstalledSourceIsNotServed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"},
		[]PluginSource{{Key: "site", Name: "站点", MihonIDs: []int64{42}}}); err != nil {
		t.Fatal(err)
	}
	if served, _ := f.db.MihonSourceServed(ctx, 42); !served {
		t.Fatal("installed source not served")
	}
	if err := f.db.UninstallPlugin(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if served, _ := f.db.MihonSourceServed(ctx, 42); served {
		t.Fatal("uninstalled source still served")
	}
}

func containsManga(items []LibraryItem, id model.MangaID) bool {
	for _, it := range items {
		if it.Manga.ID == id {
			return true
		}
	}
	return false
}

func TestInstallConflictsAndUninstall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	repo, err := f.db.AddRepo(ctx, "https://repo.test/index.json", "官方", []byte("key"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.AddRepo(ctx, repo.URL, "", []byte("k2"), nil, 0); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("duplicate repo: %v", err)
	}
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", RepoID: repo.ID, Version: "1.0.0"},
		[]PluginSource{{Key: "site", Name: "站点", MihonIDs: []int64{42}}, {Key: "site2", Name: "站点二"}}); err != nil {
		t.Fatal(err)
	}
	// Installed without an icon: known to have none, never asked again.
	if unknown, err := f.db.IconUnknown(ctx); err != nil || len(unknown) != 0 {
		t.Fatalf("icon unknown = %+v, %v", unknown, err)
	}
	if rec, _ := f.db.Plugin(ctx, "p"); rec.HasIcon {
		t.Fatal("plugin without icon has one")
	}
	if _, err := f.db.PluginIcon(ctx, "p"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("icon of plugin without one: %v", err)
	}
	for name, tc := range map[string]struct {
		rec PluginRecord
		src []PluginSource
	}{
		"other repo, same id":      {PluginRecord{ID: "p", Version: "2.0.0"}, []PluginSource{{Key: "site", Name: "x"}}},
		"other plugin, same key":   {PluginRecord{ID: "q", RepoID: repo.ID}, []PluginSource{{Key: "site", Name: "x"}}},
		"other plugin, same mihon": {PluginRecord{ID: "q", RepoID: repo.ID}, []PluginSource{{Key: "q", Name: "x", MihonIDs: []int64{42}}}},
	} {
		if _, err := f.db.InstallPlugin(ctx, tc.rec, tc.src); !errors.Is(err, model.ErrConflict) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.db.Plugin(ctx, "q"); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("refused install left a plugin row")
	}

	sources, _ := f.db.Sources(ctx)
	var site, site2 model.SourceID
	for _, s := range sources {
		switch s.Key {
		case "site":
			site = s.ID
		case "site2":
			site2 = s.ID
		}
	}
	if _, err := f.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, 'mirror', 'b'), (?, 'k', 'v')`, site, site2); err != nil {
		t.Fatal(err)
	}
	// An update that drops site2 releases it.
	res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", RepoID: repo.ID, Version: "1.1.0"}, []PluginSource{{Key: "site", Name: "站点", MihonIDs: []int64{42}}})
	if err != nil || len(res.Released) != 1 || res.Released[0] != "site2" {
		t.Fatalf("update = %+v, %v", res, err)
	}
	if s, _ := f.db.Source(ctx, site2); s.PluginID != "" {
		t.Fatalf("released source = %+v", s)
	}
	if v, _ := f.db.SourceSettings(ctx, site2); len(v) != 0 {
		t.Fatalf("released source kept settings %v", v)
	}
	if v, _ := f.db.SourceSettings(ctx, site); v["mirror"] != "b" {
		t.Fatalf("kept source lost settings %v", v)
	}

	if err := f.db.DeleteRepo(ctx, repo.ID); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("delete repo in use: %v", err)
	}
	ms, _ := f.db.AddBrowsedManga(ctx, site, []model.MangaInfo{{URL: "/x", Title: "X"}})
	if err := f.db.UninstallPlugin(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UninstallPlugin(ctx, "p"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("second uninstall: %v", err)
	}
	if s, err := f.db.Source(ctx, site); err != nil || s.PluginID != "" {
		t.Fatalf("source after uninstall = %+v, %v", s, err)
	}
	if _, err := f.db.Manga(ctx, ms[0].ID); err != nil {
		t.Fatalf("manga gone after uninstall: %v", err)
	}
	if v, _ := f.db.SourceSettings(ctx, site); len(v) != 0 {
		t.Fatalf("settings survived uninstall: %v", v)
	}
	// Another plugin may now take the key and the Mihon id; the source and
	// its manga keep their ids.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "q", Version: "1.0.0"}, []PluginSource{{Key: "site", Name: "新", MihonIDs: []int64{42}}}); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.db.Source(ctx, site); s.PluginID != "q" || s.Name != "新" {
		t.Fatalf("source after takeover = %+v", s)
	}
	if err := f.db.DeleteRepo(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}
}

// TestRepoIndexSequence: a repository's index is replaced by one of an equal
// or higher sequence only; a lower one, or none after one with a sequence,
// is refused and the stored index kept. A repository that never served a
// sequence takes indexes without one.
func TestRepoIndexSequence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	key := []byte("key")
	repo, err := f.db.AddRepo(ctx, "https://repo.test/index.json", "r", key, []byte("legacy"), 0)
	if err != nil {
		t.Fatal(err)
	}
	set := func(index string, seq int64) error {
		return f.db.SetRepoIndex(ctx, repo.ID, key, "r", []byte(index), seq)
	}
	for _, step := range []struct {
		index string
		seq   int64
		ok    bool
	}{
		{"legacy again", 0, true},
		{"three", 3, true},
		{"three again", 3, true},
		{"four", 4, true},
		{"two", 2, false},
		{"none", 0, false},
	} {
		err := set(step.index, step.seq)
		if step.ok != (err == nil) || (!step.ok && !errors.Is(err, model.ErrInvalid)) {
			t.Fatalf("%s (sequence %d): %v", step.index, step.seq, err)
		}
	}
	got, err := f.db.Repo(ctx, repo.ID)
	if err != nil || string(got.Index) != "four" || got.IndexSequence != 4 {
		t.Fatalf("after refusals = %+v, %v", got, err)
	}
	// A key mismatch is still a conflict, whatever the sequence.
	if err := f.db.SetRepoIndex(ctx, repo.ID, []byte("other"), "r", []byte("x"), 9); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("other key = %v", err)
	}
	if err := f.db.SetRepoIndex(ctx, repo.ID+1, key, "r", []byte("x"), 9); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown repository = %v", err)
	}
	if _, err := f.db.AddRepo(ctx, "https://new.test/index.json", "n", key, []byte("x"), 8); err != nil {
		t.Fatal(err)
	}
	if rs, err := f.db.Repos(ctx); err != nil || len(rs) != 2 || rs[1].IndexSequence != 8 {
		t.Fatalf("repos = %+v, %v", rs, err)
	}
}

// TestRepoKeySequence: a new key starts the sequence afresh, so an index
// signed with a leaked key at a sequence beyond reach does not lock out
// the publisher's indexes once an admin trusts their new key. Keeping the
// key keeps the sequence.
func TestRepoKeySequence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	repo, err := f.db.AddRepo(ctx, "https://repo.test/index.json", "r", []byte("old"), []byte("forged"), math.MaxInt64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SetRepoKey(ctx, repo.ID, []byte("old"), []byte("old"), "r", []byte("x"), 5); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("same key, lower sequence = %v", err)
	}
	got, err := f.db.SetRepoKey(ctx, repo.ID, []byte("old"), []byte("new"), "r", []byte("five"), 5)
	if err != nil || string(got.PublicKey) != "new" || string(got.Index) != "five" || got.IndexSequence != 5 {
		t.Fatalf("new key = %+v, %v", got, err)
	}
	if err := f.db.SetRepoIndex(ctx, repo.ID, []byte("new"), "r", []byte("four"), 4); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("new key, lower sequence = %v", err)
	}
	if err := f.db.SetRepoIndex(ctx, repo.ID, []byte("new"), "r", []byte("six"), 6); err != nil {
		t.Fatal(err)
	}
}

// TestRepoIndexSequenceMigration: repositories added before sequences start
// at 0, so their indexes, which have none, keep being accepted.
func TestRepoIndexSequenceMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	before := slices.IndexFunc(ms, func(m migration) bool { return m.name == "0032_plugin_repo_index_sequence.sql" })
	if before < 0 {
		t.Fatal("no index sequence migration")
	}
	db := upgradeFrom(t, before,
		`INSERT INTO plugin_repo (id, url, name, public_key, index_json, fetched_at, added_at)
			VALUES (1, 'https://repo.test/index.json', 'r', x'6b6579', x'7b7d', 0, 0)`)
	r, err := db.Repo(ctx, 1)
	if err != nil || r.IndexSequence != 0 || string(r.Index) != "{}" {
		t.Fatalf("repository after the migration = %+v, %v", r, err)
	}
	if err := db.SetRepoIndex(ctx, 1, []byte("key"), "r", []byte("{}"), 0); err != nil {
		t.Fatalf("legacy index after the migration: %v", err)
	}
	if err := db.SetRepoIndex(ctx, 1, []byte("key"), "r", []byte("{}"), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.w.ExecContext(ctx, `UPDATE plugin_repo SET index_sequence = -1`); err == nil {
		t.Fatal("stored a negative sequence")
	}
}

func TestInstallPluginPrunesOrphanedSourceSettings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("upgrade prunes removed regular and secret keys and prevents resurrection", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"}, []PluginSource{
			{Key: "site", Name: "站点", PreferenceKeys: []string{"mirror", "token", "langs"}},
		}); err != nil {
			t.Fatal(err)
		}
		all, err := f.db.Sources(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var site model.SourceID
		for _, s := range all {
			if s.Key == "site" {
				site = s.ID
			}
		}
		for k, v := range map[string]string{
			"mirror": "b",
			"token":  "synthetic-secret-v1",
			"langs":  `["en"]`,
		} {
			if _, err := f.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, ?, ?)`, site, k, v); err != nil {
				t.Fatal(err)
			}
		}

		// v2 removes mirror and token, keeping only langs.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{
			{Key: "site", Name: "站点", PreferenceKeys: []string{"langs"}},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := f.db.SourceSettings(ctx, site)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got["langs"] != `["en"]` {
			t.Fatalf("settings after v1->v2 = %v, want only langs", got)
		}

		// v3 re-declares mirror and token; old v1 values must not resurrect.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.2.0"}, []PluginSource{
			{Key: "site", Name: "站点", PreferenceKeys: []string{"mirror", "token", "langs"}},
		}); err != nil {
			t.Fatal(err)
		}
		got, err = f.db.SourceSettings(ctx, site)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got["langs"] != `["en"]` {
			t.Fatalf("settings after v2->v3 = %v, want only langs (no resurrection)", got)
		}
	})

	t.Run("removing all preferences clears source_setting", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"}, []PluginSource{
			{Key: "site", Name: "站点", PreferenceKeys: []string{"mirror", "token"}},
		}); err != nil {
			t.Fatal(err)
		}
		all, err := f.db.Sources(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var site model.SourceID
		for _, s := range all {
			if s.Key == "site" {
				site = s.ID
			}
		}
		for k, v := range map[string]string{"mirror": "b", "token": "synthetic-secret"} {
			if _, err := f.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, ?, ?)`, site, k, v); err != nil {
				t.Fatal(err)
			}
		}

		// Explicit empty non-nil slice clears all stored settings.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{
			{Key: "site", Name: "站点", PreferenceKeys: []string{}},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := f.db.SourceSettings(ctx, site)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("settings after clearing preferences = %v, want empty", got)
		}
	})

	t.Run("source rename migrates kept settings and prunes removed keys", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"}, []PluginSource{
			{Key: "old", Name: "旧", MihonIDs: []int64{42}, PreferenceKeys: []string{"mirror", "token"}},
		}); err != nil {
			t.Fatal(err)
		}
		oldID, err := f.db.ResolveMihonSource(ctx, 42, "")
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{"mirror": "keep-me", "token": "drop-me"} {
			if _, err := f.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, ?, ?)`, oldID, k, v); err != nil {
				t.Fatal(err)
			}
		}

		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{
			{Key: "new", Name: "新", MihonIDs: []int64{42}, PreferenceKeys: []string{"mirror"}},
		}); err != nil {
			t.Fatal(err)
		}
		newID, err := f.db.ResolveMihonSource(ctx, 42, "")
		if err != nil {
			t.Fatal(err)
		}
		got, err := f.db.SourceSettings(ctx, newID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got["mirror"] != "keep-me" {
			t.Fatalf("settings after rename = %v, want only mirror=keep-me", got)
		}
	})

	t.Run("excluding downgraded keys prunes them while keeping other declared keys", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"}, []PluginSource{
			{Key: "site", Name: "站点", MihonIDs: []int64{43}, PreferenceKeys: []string{"mirror", "token", "api_key"}},
		}); err != nil {
			t.Fatal(err)
		}
		site, err := f.db.ResolveMihonSource(ctx, 43, "")
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{
			"mirror":  "b",
			"token":   "synthetic-downgraded-token",
			"api_key": "synthetic-kept-secret",
		} {
			if _, err := f.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, ?, ?)`, site, k, v); err != nil {
				t.Fatal(err)
			}
		}

		// Same-key upgrade excludes downgraded "token" from PreferenceKeys.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{
			{Key: "site", Name: "站点", MihonIDs: []int64{43}, PreferenceKeys: []string{"mirror", "api_key"}},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := f.db.SourceSettings(ctx, site)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got["mirror"] != "b" || got["api_key"] != "synthetic-kept-secret" {
			t.Fatalf("settings after downgrade prune = %v, want mirror and api_key only", got)
		}

		// Rename via MihonIDs with all remaining keys excluded (non-nil empty slice)
		// atomically clears all migrated rows.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.2.0"}, []PluginSource{
			{Key: "site-renamed", Name: "站点新", MihonIDs: []int64{43}, PreferenceKeys: []string{}},
		}); err != nil {
			t.Fatal(err)
		}
		renamed, err := f.db.ResolveMihonSource(ctx, 43, "")
		if err != nil {
			t.Fatal(err)
		}
		got, err = f.db.SourceSettings(ctx, renamed)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("settings after rename with empty non-nil PreferenceKeys = %v, want empty", got)
		}
	})

	t.Run("prior secret preferences delete downgraded keys before remap without clobbering target non-secret", func(t *testing.T) {
		// Case 1: same-key downgrade deletes only keys missing from SecretPreferenceKeys.
		f := newFixture(t)
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"}, []PluginSource{
			{
				Key:                  "site",
				Name:                 "站点",
				MihonIDs:             []int64{44},
				PreferenceKeys:       []string{"mirror", "token", "api_key"},
				SecretPreferenceKeys: []string{"token", "api_key"},
			},
		}); err != nil {
			t.Fatal(err)
		}
		site, err := f.db.ResolveMihonSource(ctx, 44, "")
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{
			"mirror":  "b",
			"token":   "synthetic-secret-token",
			"api_key": "synthetic-secret-api-key",
		} {
			if _, err := f.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, ?, ?)`, site, k, v); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{
			{
				Key:                  "site",
				Name:                 "站点",
				MihonIDs:             []int64{44},
				PreferenceKeys:       []string{"mirror", "token", "api_key"},
				SecretPreferenceKeys: []string{"api_key"},
			},
		}, InstallPluginOption{
			PriorSecretPreferences: map[string][]string{"site": {"token", "api_key"}},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := f.db.SourceSettings(ctx, site)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got["mirror"] != "b" || got["api_key"] != "synthetic-secret-api-key" {
			t.Fatalf("same-key downgrade settings = %v, want mirror and api_key only", got)
		}

		// Case 2: dropped src-a (secret "token", non-secret "extra") remaps into
		// retained src-b (non-secret "token" already set). src-b's own "token"
		// must survive while src-a's "extra" migrates.
		f2 := newFixture(t)
		if _, err := f2.db.InstallPlugin(ctx, PluginRecord{ID: "p2", Version: "1.0.0"}, []PluginSource{
			{Key: "src-a", Name: "A", MihonIDs: []int64{501}, PreferenceKeys: []string{"token", "extra"}, SecretPreferenceKeys: []string{"token"}},
			{Key: "src-b", Name: "B", MihonIDs: []int64{502}, PreferenceKeys: []string{"token", "extra"}},
		}); err != nil {
			t.Fatal(err)
		}
		aID, err := f2.db.ResolveMihonSource(ctx, 501, "")
		if err != nil {
			t.Fatal(err)
		}
		bID, err := f2.db.ResolveMihonSource(ctx, 502, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range []struct {
			id   model.SourceID
			k, v string
		}{
			{aID, "token", "synthetic-a-secret"},
			{aID, "extra", "from-a"},
			{bID, "token", "b-own-non-secret"},
		} {
			if _, err := f2.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, ?, ?)`, row.id, row.k, row.v); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f2.db.InstallPlugin(ctx, PluginRecord{ID: "p2", Version: "1.1.0"}, []PluginSource{
			{Key: "src-b", Name: "B", MihonIDs: []int64{501, 502}, PreferenceKeys: []string{"token", "extra"}},
		}, InstallPluginOption{
			PriorSecretPreferences: map[string][]string{"src-a": {"token"}},
		}); err != nil {
			t.Fatal(err)
		}
		got2, err := f2.db.SourceSettings(ctx, bID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got2) != 2 || got2["token"] != "b-own-non-secret" || got2["extra"] != "from-a" {
			t.Fatalf("remap with colliding target non-secret = %v, want token=b-own-non-secret and extra=from-a", got2)
		}

		// Case 3: same remap when src-b has NO stored "token": src-a's downgraded
		// secret "token" must NOT migrate into src-b, while "extra" still migrates.
		f3 := newFixture(t)
		if _, err := f3.db.InstallPlugin(ctx, PluginRecord{ID: "p3", Version: "1.0.0"}, []PluginSource{
			{Key: "src-a", Name: "A", MihonIDs: []int64{601}, PreferenceKeys: []string{"token", "extra"}, SecretPreferenceKeys: []string{"token"}},
			{Key: "src-b", Name: "B", MihonIDs: []int64{602}, PreferenceKeys: []string{"token", "extra"}},
		}); err != nil {
			t.Fatal(err)
		}
		aID3, err := f3.db.ResolveMihonSource(ctx, 601, "")
		if err != nil {
			t.Fatal(err)
		}
		bID3, err := f3.db.ResolveMihonSource(ctx, 602, "")
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{"token": "synthetic-a-secret", "extra": "from-a"} {
			if _, err := f3.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, ?, ?)`, aID3, k, v); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f3.db.InstallPlugin(ctx, PluginRecord{ID: "p3", Version: "1.1.0"}, []PluginSource{
			{Key: "src-b", Name: "B", MihonIDs: []int64{601, 602}, PreferenceKeys: []string{"token", "extra"}},
		}, InstallPluginOption{
			PriorSecretPreferences: map[string][]string{"src-a": {"token"}},
		}); err != nil {
			t.Fatal(err)
		}
		got3, err := f3.db.SourceSettings(ctx, bID3)
		if err != nil {
			t.Fatal(err)
		}
		if len(got3) != 1 || got3["extra"] != "from-a" {
			t.Fatalf("remap without target value = %v, want only extra=from-a (secret not migrated)", got3)
		}

		// Case 4: dropped src-a (secret "token") remaps into new src-c where
		// "token" remains secret: secret value IS migrated and preserved.
		f4 := newFixture(t)
		if _, err := f4.db.InstallPlugin(ctx, PluginRecord{ID: "p4", Version: "1.0.0"}, []PluginSource{
			{Key: "src-a", Name: "A", MihonIDs: []int64{701}, PreferenceKeys: []string{"token"}, SecretPreferenceKeys: []string{"token"}},
		}); err != nil {
			t.Fatal(err)
		}
		aID4, err := f4.db.ResolveMihonSource(ctx, 701, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f4.db.w.ExecContext(ctx, `INSERT INTO source_setting (source_id, key, value) VALUES (?, ?, ?)`, aID4, "token", "synthetic-kept-secret"); err != nil {
			t.Fatal(err)
		}
		if _, err := f4.db.InstallPlugin(ctx, PluginRecord{ID: "p4", Version: "1.1.0"}, []PluginSource{
			{Key: "src-c", Name: "C", MihonIDs: []int64{701}, PreferenceKeys: []string{"token"}, SecretPreferenceKeys: []string{"token"}},
		}, InstallPluginOption{
			PriorSecretPreferences: map[string][]string{"src-a": {"token"}},
		}); err != nil {
			t.Fatal(err)
		}
		cID4, err := f4.db.ResolveMihonSource(ctx, 701, "")
		if err != nil {
			t.Fatal(err)
		}
		got4, err := f4.db.SourceSettings(ctx, cID4)
		if err != nil {
			t.Fatal(err)
		}
		if len(got4) != 1 || got4["token"] != "synthetic-kept-secret" {
			t.Fatalf("remap preserving secret = %v, want token=synthetic-kept-secret", got4)
		}
	})
}

func TestMihonIDsExcludesImportAliases(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-alias", Version: "1.0.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "虚构站点",
		Lang:     "zh",
		MihonIDs: []int64{200002, 200001},
		MihonImportAliases: []MihonImportAlias{{
			ID:             100001,
			ChapterURLRule: chapteralias.ComicUUIDPath,
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	foreignID, err := f.db.ResolveMihonSource(ctx, 300001, "虚构外来源")
	if err != nil {
		t.Fatal(err)
	}

	sources, err := f.db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var pluginSourceID model.SourceID
	for _, s := range sources {
		if s.Key == "fiction-site" {
			pluginSourceID = s.ID
		}
	}
	if pluginSourceID == 0 {
		t.Fatal("installed source fiction-site not found")
	}

	got, err := f.db.MihonIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantPlugin := []int64{200001, 200002}
	if !slices.Equal(got[pluginSourceID], wantPlugin) {
		t.Fatalf("DB.MihonIDs[fiction-site] = %v, want %v", got[pluginSourceID], wantPlugin)
	}
	wantForeign := []int64{300001}
	if !slices.Equal(got[foreignID], wantForeign) {
		t.Fatalf("DB.MihonIDs[foreign] = %v, want %v", got[foreignID], wantForeign)
	}

	// Import-only alias must still resolve with its chapter URL rewrite rule.
	resolvedID, rule, err := f.db.ResolveMihonBackupSource(ctx, 100001, "")
	if err != nil {
		t.Fatal(err)
	}
	if resolvedID != pluginSourceID || rule != chapteralias.ComicUUIDPath {
		t.Fatalf("ResolveMihonBackupSource(100001) = (%d, %q), want (%d, %q)", resolvedID, rule, pluginSourceID, chapteralias.ComicUUIDPath)
	}
}

func TestInstallPluginAffectedSources(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)

	// 1. Taking over a foreign source reports both the foreign and claiming source IDs.
	foreignID, err := f.db.ResolveMihonSource(ctx, 9001, "外来源")
	if err != nil {
		t.Fatal(err)
	}
	res1, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.0.0"}, []PluginSource{
		{Key: "site-a", Name: "站点A", MihonIDs: []int64{9001}},
		{Key: "site-b", Name: "站点B"},
	})
	if err != nil {
		t.Fatal(err)
	}
	siteA, err := f.db.ResolveMihonSource(ctx, 9001, "")
	if err != nil {
		t.Fatal(err)
	}
	var siteB model.SourceID
	all, err := f.db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if s.Key == "site-b" {
			siteB = s.ID
		}
	}
	want1 := []model.SourceID{foreignID, siteA, siteB}
	slices.Sort(want1)
	if !slices.Equal(res1.AffectedSources, want1) {
		t.Fatalf("install AffectedSources = %v, want %v", res1.AffectedSources, want1)
	}

	// 2. Renaming site-a (via Mihon ID) and releasing site-b reports old site-a,
	// released site-b, and newly created site-a2.
	res2, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p", Version: "1.1.0"}, []PluginSource{
		{Key: "site-a2", Name: "站点A2", MihonIDs: []int64{9001}},
	})
	if err != nil {
		t.Fatal(err)
	}
	siteA2, err := f.db.ResolveMihonSource(ctx, 9001, "")
	if err != nil {
		t.Fatal(err)
	}
	want2 := []model.SourceID{siteA, siteB, siteA2}
	slices.Sort(want2)
	if !slices.Equal(res2.AffectedSources, want2) {
		t.Fatalf("rename+release AffectedSources = %v, want %v", res2.AffectedSources, want2)
	}
}
