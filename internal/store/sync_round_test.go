package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/chapteralias"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/syncyomi"
)

func syncFixture(t *testing.T) (fixture, func() *SyncRound) {
	t.Helper()
	f := newFixture(t)
	ctx := t.Context()
	if _, err := f.db.w.Exec("INSERT INTO source_alias(mihon_id,source_id,chapter_url_rule) VALUES(3,?1,'comic-uuid-path'),(9,?1,'')", f.source); err != nil {
		t.Fatal(err)
	}
	scope := []byte("fiction")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}
	return f, func() *SyncRound {
		t.Helper()
		r, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
}

func TestSyncAliasRaceAndTombstones(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	r := prepare()
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{LastPage: ptr(12), Bookmarked: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	reply := &mihon.SyncBackup{}
	reply.Manga = []mihon.Manga{{Source: 3, URL: "/comic/fiction", Favorite: true, Chapters: []mihon.Chapter{{URL: "fiction/1", LastPageRead: 2, Unknown: mihon.SetSyncVersion(nil, "chapter", 8, 1, "")}}}}
	commit := func(round *SyncRound, b *mihon.SyncBackup) {
		t.Helper()
		if err := f.db.CommitSync(ctx, round, syncyomi.Response{Cursor: 10, Backup: b}); err != nil {
			t.Fatal(err)
		}
	}
	commit(r, reply)
	r = prepare()
	if len(r.Request.Backup.Manga) != 1 || len(r.Request.Backup.Manga[0].Chapters) != 1 {
		t.Fatal("lost racing chapter")
	}
	c := r.Request.Backup.Manga[0].Chapters[0]
	if v, _, _ := mihon.SyncVersion(c.Unknown, "chapter"); c.LastPageRead != 12 || !c.Bookmark || v != 9 {
		t.Fatal("alias overwrote local edit", v)
	}
	commit(r, &mihon.SyncBackup{Deletions: []mihon.Deletion{{Kind: "manga", Key: "9|/comic/fiction"}}})
	if b, err := f.db.Library(ctx, f.bob); err != nil || len(b) != 1 {
		t.Fatal("affected another account", err)
	}
	if a, err := f.db.Library(ctx, f.alice); err != nil || len(a) != 0 {
		t.Fatal("favorite not removed", err)
	}
	if states, err := f.db.ChapterStates(ctx, f.alice, f.manga); err != nil || states[f.chapters[0]].LastPage != 12 {
		t.Fatal("lost chapter", err)
	}
	r = prepare()
	if len(r.Request.Backup.Manga) != 0 {
		t.Fatal("revived tombstone")
	}
	commit(r, &mihon.SyncBackup{})
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{LastPage: ptr(4)}); err != nil {
		t.Fatal(err)
	}
	r = prepare()
	if len(r.Request.Backup.Manga) != 1 || r.Request.Backup.Manga[0].Favorite {
		t.Fatal("new reading unavailable")
	}
}

func TestSyncQueueAndAtomicCursor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{ReadAt: time.Unix(1700000000, 0)}); err != nil {
		t.Fatal(err)
	}
	r := prepare()
	reply := &mihon.SyncBackup{}
	reply.Categories = []mihon.Category{{Name: "Legacy", Order: 2}}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 7, Backup: reply}); err != nil {
		t.Fatal(err)
	}
	cats, err := f.db.Categories(ctx, f.alice)
	if err != nil || len(cats) != 1 {
		t.Fatal(err)
	}
	if err = f.db.DeleteCategory(ctx, f.alice, cats[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.ClearHistory(ctx, f.alice, HistoryClear{All: true}); err != nil {
		t.Fatal(err)
	}
	r = prepare()
	if len(r.Request.Deletions) != 2 || r.Request.Cursor != 7 {
		t.Fatal("missing removals")
	}
	bad := &mihon.SyncBackup{}
	bad.Manga = []mihon.Manga{{Source: 9, URL: "/comic/fiction", Favorite: false, Chapters: []mihon.Chapter{{URL: ""}}}}
	if err = f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 10, Backup: bad}); err == nil {
		t.Fatal("committed invalid payload")
	}
	var cursor int64
	if err = f.db.r.QueryRow("SELECT cursor FROM syncyomi WHERE user_id=?", f.alice).Scan(&cursor); err != nil || cursor != 7 {
		t.Fatal("cursor advanced", cursor, err)
	}
	if lib, e := f.db.Library(ctx, f.alice); e != nil || len(lib) != 1 {
		t.Fatal("partial commit", e)
	}
	r = prepare()
	if !r.Request.Full || len(r.Request.Deletions) != 2 {
		t.Fatal("lost pending batch")
	}
	for _, d := range r.Request.Deletions {
		if d.At <= 0 || (d.Key != "name:Legacy" && d.Key != "9|/comic/fiction\x1ffiction/1") {
			t.Fatal("wrong removal", d)
		}
	}
	if err = f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 11, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}
	if r = prepare(); len(r.Request.Deletions) != 0 || len(r.Request.Backup.Manga) != 0 {
		t.Fatal("repeated acknowledged edit")
	}
	scope := []byte("different")
	if _, err = f.db.SyncDevice(ctx, f.alice, scope, false); !errors.Is(err, ErrSyncConsent) {
		t.Fatal("switch without consent")
	}
	if _, err = f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}
	next, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil || next.Request.Cursor != 0 || !next.Request.Full || len(next.Request.Deletions) != 0 {
		t.Fatal("cross-library state", err)
	}
}

func TestSyncRenameCycle(t *testing.T) {
	t.Parallel()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)
	ctx := t.Context()
	a, err := f.db.CreateCategory(ctx, f.alice, "A")
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.db.CreateCategory(ctx, f.alice, "B")
	if err != nil {
		t.Fatal(err)
	}
	r := prepare()
	cats := slices.Clone(r.Request.Backup.Categories)
	cats[0].Name, cats[1].Name = "B", "A"
	reply := &mihon.SyncBackup{}
	reply.Categories = cats
	if err = f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 3, Backup: reply}); err != nil {
		t.Fatal(err)
	}
	local, err := f.db.Categories(ctx, f.alice)
	if err != nil || len(local) != 2 || local[0].ID != a.ID || local[0].Name != "B" || local[1].ID != b.ID || local[1].Name != "A" {
		t.Fatal("rename swapped identities", err)
	}
	r = prepare()
	_, _, uid := mihon.SyncVersion(cats[1].Unknown, "category")
	reply.Categories = cats[:1]
	reply.Categories[0].Name = "A"
	reply.Deletions = []mihon.Deletion{{Kind: "category", Key: "uid:" + uid}}
	if err = f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 4, Backup: reply}); err != nil {
		t.Fatal(err)
	}
	local, err = f.db.Categories(ctx, f.alice)
	if err != nil || len(local) != 1 || local[0].ID != a.ID || local[0].Name != "A" {
		t.Fatal("name of deleted category not reclaimed", err)
	}
}

func TestSyncRefreshWhileMerging(t *testing.T) {
	t.Parallel()
	f, prepare := syncFixture(t)
	ctx := t.Context()
	r := prepare()
	added, err := f.db.SyncChaptersByURL(ctx, f.manga, []model.ChapterInfo{{URL: "fiction/1"}, {URL: "fiction/2"}, {URL: "fiction/3"}})
	if err != nil {
		t.Fatal(err)
	}
	reply := &mihon.SyncBackup{}
	reply.Manga = []mihon.Manga{{Source: 9, URL: "/comic/fiction", Favorite: true, Chapters: []mihon.Chapter{{URL: "fiction/3", LastPageRead: 12, Bookmark: true}}}}
	if err = f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 3, Backup: reply}); err != nil {
		t.Fatal(err)
	}
	states, err := f.db.ChapterStates(ctx, f.alice, f.manga)
	if err != nil || states[added.IDs[2]].LastPage != 12 || !states[added.IDs[2]].Bookmarked {
		t.Fatal("catalog refresh discarded remote state", err)
	}
	if len(prepare().Request.Backup.Manga) != 0 {
		t.Fatal("echoed catalog defaults")
	}
}

func TestSyncAliasCollision(t *testing.T) {
	t.Parallel()
	const url = "fiction/chapter/0f8e9a6c-1b2d-4c3e-8f4a-5b6c7d8e9f00"
	for _, kind := range []string{"chapter", "history"} {
		t.Run(kind, func(t *testing.T) {
			f, prepare := syncFixture(t)
			r := prepare()
			m := mihon.Manga{Source: 3, URL: "/comic/fiction"}
			for _, u := range []string{url, "/comic/" + url} {
				if kind == "chapter" {
					m.Chapters = append(m.Chapters, mihon.Chapter{URL: u})
				} else {
					m.History = append(m.History, mihon.History{URL: u, LastRead: 1000})
				}
			}
			reply := &mihon.SyncBackup{}
			reply.Manga = []mihon.Manga{m}
			if err := f.db.CommitSync(t.Context(), r, syncyomi.Response{Cursor: 9, Backup: reply}); err == nil {
				t.Fatal("accepted duplicate identities")
			}
			if !prepare().Request.Full {
				t.Fatal("acknowledged ambiguous merge")
			}
		})
	}
}

func syncStatus(t *testing.T, db *DB, user model.UserID) (cursor int64, pending bool) {
	t.Helper()
	if err := db.r.QueryRow("SELECT cursor, pending FROM syncyomi WHERE user_id=? AND active=1", user).Scan(&cursor, &pending); err != nil {
		t.Fatal(err)
	}
	return cursor, pending
}

func TestSyncCategoryDuplicateNamesConvergence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)
	localCat, err := f.db.CreateCategory(ctx, f.alice, "Reading")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{localCat.ID}); err != nil {
		t.Fatal(err)
	}

	r := prepare()
	if len(r.Request.Backup.Categories) != 1 {
		t.Fatalf("expected 1 local category, got %d", len(r.Request.Backup.Categories))
	}
	localWire := r.Request.Backup.Categories[0]
	_, _, localUID := mihon.SyncVersion(localWire.Unknown, "category")
	if localUID == "" {
		t.Fatal("expected local category to have UID")
	}

	remoteOrder := localWire.Order + 100
	const remoteUID = "900001"
	remoteCat := mihon.Category{
		Name:    "Reading",
		Order:   remoteOrder,
		Flags:   2,
		Unknown: mihon.SetSyncVersion(nil, "category", 3, 1700000100, remoteUID),
	}
	reply := &mihon.SyncBackup{}
	reply.Sources = []mihon.Source{{SourceID: 9, Name: "Fiction"}}
	reply.Categories = []mihon.Category{localWire, remoteCat}
	reply.Manga = []mihon.Manga{
		{Source: 9, URL: "/comic/fiction", Title: "Fiction One", Favorite: true, Categories: []int64{localWire.Order}},
		{Source: 9, URL: "/comic/fiction-2", Title: "Fiction Two", Favorite: true, Categories: []int64{remoteOrder}},
	}

	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 5, Backup: reply}); err != nil {
		t.Fatalf("CommitSync failed on duplicate category names: %v", err)
	}

	cursor, pending := syncStatus(t, f.db, f.alice)
	if cursor != 5 || pending {
		t.Fatalf("unexpected sync status: cursor=%d pending=%v", cursor, pending)
	}

	cats, err := f.db.Categories(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	if len(cats) != 2 {
		t.Fatalf("expected 2 preserved categories, got %d: %+v", len(cats), cats)
	}
	if cats[0].ID != localCat.ID || cats[0].Name != "Reading" || cats[1].Name != "Reading (2)" {
		t.Fatalf("unexpected categories after disambiguation: %+v", cats)
	}

	lib, err := f.db.Library(ctx, f.alice)
	if err != nil {
		t.Fatal(err)
	}
	if len(lib) != 2 {
		t.Fatalf("expected 2 library entries, got %d", len(lib))
	}
	catByManga := map[model.MangaID][]model.CategoryID{}
	for _, entry := range lib {
		catByManga[entry.MangaID] = entry.Categories
	}
	if !slices.Equal(catByManga[f.manga], []model.CategoryID{cats[0].ID}) {
		t.Fatalf("local manga category association lost: got %v, want [%d]", catByManga[f.manga], cats[0].ID)
	}
	var secondManga model.MangaID
	for _, entry := range lib {
		if entry.MangaID != f.manga {
			secondManga = entry.MangaID
		}
	}
	if !slices.Equal(catByManga[secondManga], []model.CategoryID{cats[1].ID}) {
		t.Fatalf("remote manga category association lost: got %v, want [%d]", catByManga[secondManga], cats[1].ID)
	}

	next := prepare()
	if next.Request.Full || next.Request.Cursor != 5 {
		t.Fatalf("expected incremental converged sync, got Full=%v Cursor=%d", next.Request.Full, next.Request.Cursor)
	}
	if len(next.Request.Backup.Categories) != 2 {
		t.Fatalf("expected 2 categories in next sync, got %d", len(next.Request.Backup.Categories))
	}
	v0, _, u0 := mihon.SyncVersion(next.Request.Backup.Categories[0].Unknown, "category")
	v1, _, u1 := mihon.SyncVersion(next.Request.Backup.Categories[1].Unknown, "category")
	wantV0, _, _ := mihon.SyncVersion(localWire.Unknown, "category")
	if u0 != localUID || v0 != wantV0 || u1 != remoteUID || v1 != 3 {
		t.Fatalf("spurious category dirty/version bump: (%s,v=%d) (%s,v=%d)", u0, v0, u1, v1)
	}
}

func TestSyncCategoryReplayIdempotency(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)
	if _, err := f.db.CreateCategory(ctx, f.alice, "Reading"); err != nil {
		t.Fatal(err)
	}

	r := prepare()
	localWire := r.Request.Backup.Categories[0]
	const remoteUID = "900002"
	remoteWire := mihon.Category{
		Name:    "Reading",
		Order:   localWire.Order + 200,
		Unknown: mihon.SetSyncVersion(nil, "category", 4, 1700000200, remoteUID),
	}
	fullPayload := func() *mihon.SyncBackup {
		b := &mihon.SyncBackup{}
		b.Categories = []mihon.Category{localWire, remoteWire}
		return b
	}

	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 10, Backup: fullPayload()}); err != nil {
		t.Fatal(err)
	}
	firstCats, err := f.db.Categories(ctx, f.alice)
	if err != nil || len(firstCats) != 2 {
		t.Fatalf("unexpected initial categories: %+v, err=%v", firstCats, err)
	}

	// Replay identical full payload.
	r = prepare()
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 11, Backup: fullPayload()}); err != nil {
		t.Fatal(err)
	}
	afterFull, err := f.db.Categories(ctx, f.alice)
	if err != nil || !slices.Equal(afterFull, firstCats) {
		t.Fatalf("full replay drifted: got %+v, want %+v, err=%v", afterFull, firstCats, err)
	}
	next := prepare()
	v1, _, u1 := mihon.SyncVersion(next.Request.Backup.Categories[1].Unknown, "category")
	if u1 != remoteUID || v1 != 4 {
		t.Fatalf("full replay caused version bump: uid=%s v=%d", u1, v1)
	}

	// Replay delta containing only the disambiguated remote category.
	delta := &mihon.SyncBackup{}
	delta.Categories = []mihon.Category{remoteWire}
	if err := f.db.CommitSync(ctx, next, syncyomi.Response{Cursor: 12, Backup: delta}); err != nil {
		t.Fatal(err)
	}
	afterDelta, err := f.db.Categories(ctx, f.alice)
	if err != nil || len(afterDelta) != 2 {
		t.Fatalf("delta replay changed category count: %+v, err=%v", afterDelta, err)
	}
	if afterDelta[0].ID != firstCats[0].ID || afterDelta[0].Name != "Reading" ||
		afterDelta[1].ID != firstCats[1].ID || afterDelta[1].Name != "Reading (2)" {
		t.Fatalf("delta replay drifted names/ids: got %+v, want %+v", afterDelta, firstCats)
	}
}

func TestSyncCategoryRenameCollisionAndSwap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)
	action, err := f.db.CreateCategory(ctx, f.alice, "Action")
	if err != nil {
		t.Fatal(err)
	}
	scifi, err := f.db.CreateCategory(ctx, f.alice, "Sci-Fi")
	if err != nil {
		t.Fatal(err)
	}

	r := prepare()
	actionWire := r.Request.Backup.Categories[0]
	scifiWire := r.Request.Backup.Categories[1]
	_, _, actionUID := mihon.SyncVersion(actionWire.Unknown, "category")
	_, _, scifiUID := mihon.SyncVersion(scifiWire.Unknown, "category")

	// Remote delta renames Sci-Fi -> Action while Action is omitted without tombstone.
	renamedSciFi := scifiWire
	renamedSciFi.Name = "Action"
	renamedSciFi.Unknown = mihon.SetSyncVersion(nil, "category", 2, 1700000300, scifiUID)
	reply := &mihon.SyncBackup{}
	reply.Categories = []mihon.Category{renamedSciFi}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 3, Backup: reply}); err != nil {
		t.Fatalf("remote rename colliding with unclaimed local category failed: %v", err)
	}

	cats, err := f.db.Categories(ctx, f.alice)
	if err != nil || len(cats) != 2 {
		t.Fatalf("expected both Action and renamed Sci-Fi to survive, got %+v, err=%v", cats, err)
	}
	byID := map[model.CategoryID]string{}
	for _, c := range cats {
		byID[c.ID] = c.Name
	}
	if byID[action.ID] != "Action" || byID[scifi.ID] != "Action (2)" {
		t.Fatalf("unexpected names after rename collision: %+v", byID)
	}

	// Remote introduces a third distinct UID also named "Action" while omitting existing locals.
	r = prepare()
	third := &mihon.SyncBackup{}
	third.Categories = []mihon.Category{{
		Name:    "Action",
		Order:   999,
		Unknown: mihon.SetSyncVersion(nil, "category", 1, 1700000400, "900003"),
	}}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 4, Backup: third}); err != nil {
		t.Fatalf("distinct UID colliding with non-tombstoned locals failed: %v", err)
	}
	cats, err = f.db.Categories(ctx, f.alice)
	if err != nil || len(cats) != 3 {
		t.Fatalf("expected 3 categories (no merge by name), got %+v, err=%v", cats, err)
	}

	// Swap names between actionUID and scifiUID while third category stays untouched.
	r = prepare()
	swap := &mihon.SyncBackup{}
	swap.Categories = []mihon.Category{
		{Name: "Sci-Fi", Order: actionWire.Order, Unknown: mihon.SetSyncVersion(nil, "category", 5, 1700000500, actionUID)},
		{Name: "Action", Order: scifiWire.Order, Unknown: mihon.SetSyncVersion(nil, "category", 5, 1700000500, scifiUID)},
	}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 5, Backup: swap}); err != nil {
		t.Fatalf("swap with unclaimed third category failed: %v", err)
	}
	cats, err = f.db.Categories(ctx, f.alice)
	if err != nil || len(cats) != 3 {
		t.Fatalf("expected 3 categories after swap, got %+v, err=%v", cats, err)
	}
	byID = map[model.CategoryID]string{}
	for _, c := range cats {
		byID[c.ID] = c.Name
	}
	if byID[action.ID] != "Sci-Fi" || byID[scifi.ID] != "Action" {
		t.Fatalf("unexpected swapped names: %+v", byID)
	}
}

func TestSyncCategoryTombstonesAndLegacy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)
	keep, err := f.db.CreateCategory(ctx, f.alice, "Reading")
	if err != nil {
		t.Fatal(err)
	}
	drop, err := f.db.CreateCategory(ctx, f.alice, "Archive")
	if err != nil {
		t.Fatal(err)
	}

	r := prepare()
	keepWire := r.Request.Backup.Categories[0]
	dropWire := r.Request.Backup.Categories[1]
	_, _, dropUID := mihon.SyncVersion(dropWire.Unknown, "category")

	// Omission without tombstone must not delete local categories.
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 2, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}
	if cats, err := f.db.Categories(ctx, f.alice); err != nil || len(cats) != 2 {
		t.Fatalf("omission deleted local category: %+v, err=%v", cats, err)
	}

	// Explicit tombstone deletes dropUID, and a legacy UID-less "Reading" coexists with keepUID.
	r = prepare()
	legacyWire := mihon.Category{Name: "Reading", Order: keepWire.Order + 50}
	reply := &mihon.SyncBackup{
		Deletions: []mihon.Deletion{{Kind: "category", Key: "uid:" + dropUID}},
	}
	reply.Categories = []mihon.Category{keepWire, legacyWire}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 3, Backup: reply}); err != nil {
		t.Fatal(err)
	}
	cats, err := f.db.Categories(ctx, f.alice)
	if err != nil || len(cats) != 2 {
		t.Fatalf("expected keep + legacy Reading, got %+v, err=%v", cats, err)
	}
	if cats[0].ID != keep.ID || cats[0].Name != "Reading" || cats[1].ID == drop.ID || cats[1].Name != "Reading (2)" {
		t.Fatalf("unexpected categories after tombstone + legacy insert: %+v", cats)
	}

	// Legacy name tombstone deletes only the legacy UID-less category, keeping keepUID intact.
	r = prepare()
	delLegacy := &mihon.SyncBackup{
		Deletions: []mihon.Deletion{{Kind: "category", Key: "name:Reading"}},
	}
	delLegacy.Categories = []mihon.Category{keepWire}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 4, Backup: delLegacy}); err != nil {
		t.Fatal(err)
	}
	cats, err = f.db.Categories(ctx, f.alice)
	if err != nil || len(cats) != 1 || cats[0].ID != keep.ID || cats[0].Name != "Reading" {
		t.Fatalf("legacy tombstone did not cleanly delete only legacy category: %+v, err=%v", cats, err)
	}
}

func TestSyncCategoryPendingRecoveryAndAccountIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)
	aliceCat, err := f.db.CreateCategory(ctx, f.alice, "Reading")
	if err != nil {
		t.Fatal(err)
	}
	bobCat, err := f.db.CreateCategory(ctx, f.bob, "Reading")
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a failed transaction leaving Alice wedged at cursor=0, pending=1.
	r := prepare()
	aliceWire := r.Request.Backup.Categories[0]
	bad := &mihon.SyncBackup{}
	bad.Categories = []mihon.Category{aliceWire, {Name: "   ", Order: aliceWire.Order + 1}}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 9, Backup: bad}); err == nil {
		t.Fatal("expected CommitSync to fail on blank category name")
	}
	cursor, pending := syncStatus(t, f.db, f.alice)
	if cursor != 0 || !pending {
		t.Fatalf("failed commit must keep cursor=0 pending=true, got cursor=%d pending=%v", cursor, pending)
	}

	// Retry from wedged pending=1 state: PrepareSync must request Full=true, Cursor=0.
	r = prepare()
	if !r.Request.Full || r.Request.Cursor != 0 {
		t.Fatalf("expected full retry from pending=1, got Full=%v Cursor=%d", r.Request.Full, r.Request.Cursor)
	}
	// Remote sends duplicate-named category BEFORE Alice's existing UID to also exercise vacate-before-insert.
	recovery := &mihon.SyncBackup{}
	recovery.Categories = []mihon.Category{
		{Name: "Reading", Order: aliceWire.Order + 300, Unknown: mihon.SetSyncVersion(nil, "category", 2, 1700000600, "900004")},
		aliceWire,
	}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 42, Backup: recovery}); err != nil {
		t.Fatalf("recovery CommitSync failed: %v", err)
	}
	cursor, pending = syncStatus(t, f.db, f.alice)
	if cursor != 42 || pending {
		t.Fatalf("expected cursor=42 pending=false after recovery, got cursor=%d pending=%v", cursor, pending)
	}

	aliceCats, err := f.db.Categories(ctx, f.alice)
	if err != nil || len(aliceCats) != 2 {
		t.Fatalf("expected 2 categories for alice after recovery, got %+v, err=%v", aliceCats, err)
	}
	if aliceCats[0].Name != "Reading" || aliceCats[1].ID != aliceCat.ID || aliceCats[1].Name != "Reading (2)" {
		t.Fatalf("unexpected alice categories after recovery: %+v", aliceCats)
	}

	// Next PrepareSync must converge incrementally with no spurious changes.
	next := prepare()
	if next.Request.Full || next.Request.Cursor != 42 {
		t.Fatalf("expected converged incremental sync after recovery, got Full=%v Cursor=%d", next.Request.Full, next.Request.Cursor)
	}

	// Bob's identically named category must remain completely isolated.
	bobCats, err := f.db.Categories(ctx, f.bob)
	if err != nil || len(bobCats) != 1 || bobCats[0].ID != bobCat.ID || bobCats[0].Name != "Reading" {
		t.Fatalf("bob's category was affected by alice's sync: %+v, err=%v", bobCats, err)
	}
}

func clearSyncPresets(t *testing.T, f fixture) {
	t.Helper()
	for _, user := range []model.UserID{f.alice, f.bob} {
		cats, err := f.db.Categories(t.Context(), user)
		if err != nil {
			t.Fatal(err)
		}
		for _, cat := range cats {
			if cat.Preset != "" {
				if err := f.db.DeleteCategory(t.Context(), user, cat.ID); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestSyncFavoritePresetDeletion(t *testing.T) {
	t.Parallel()
	for _, direction := range []string{"remote", "local"} {
		t.Run(direction, func(t *testing.T) {
			ctx := t.Context()
			f, prepare := syncFixture(t)
			key := model.MetaKey{Scope: model.MetaGlobal, Key: legacyWorkMarkKey("favorite", f.manga)}
			if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "42"}); err != nil {
				t.Fatal(err)
			}
			r := prepare()
			b := r.Request.Backup
			if len(b.Categories) != 3 || len(b.Manga) != 1 || len(b.Manga[0].Categories) != 1 {
				t.Fatalf("initial snapshot: %+v", b)
			}
			var uid string
			for _, c := range b.Categories {
				if c.Order == b.Manga[0].Categories[0] {
					_, _, uid = mihon.SyncVersion(c.Unknown, "category")
				}
			}
			if uid == "" {
				t.Fatal("missing favorite category UID")
			}
			deletion := mihon.Deletion{Kind: "category", Key: "uid:" + uid}
			reply := &mihon.SyncBackup{}
			if direction == "remote" {
				reply.Deletions = []mihon.Deletion{deletion}
			}
			if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 2, Backup: reply}); err != nil {
				t.Fatal(err)
			}
			if direction == "local" {
				cats, err := f.db.Categories(ctx, f.alice)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range cats {
					if c.Preset == "favorite" {
						if err := f.db.DeleteCategory(ctx, f.alice, c.ID); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if err := f.db.SetMeta(ctx, f.alice, map[model.MetaKey]string{key: "43"}); err != nil {
				t.Fatal(err)
			}
			next := prepare().Request
			if len(next.Backup.Categories) != len(b.Categories)-1 {
				t.Fatalf("categories after deletion: %+v", next.Backup.Categories)
			}
			if direction == "local" {
				if len(next.Deletions) != 1 || next.Deletions[0].Kind != deletion.Kind || next.Deletions[0].Key != deletion.Key {
					t.Fatalf("outgoing deletions: %+v", next.Deletions)
				}
			} else if len(next.Deletions) != 0 {
				t.Fatalf("echoed remote deletion: %+v", next.Deletions)
			}
			// Mihon Favorite represents library membership independently of the preset.
			if len(next.Backup.Manga) != 1 || !next.Backup.Manga[0].Favorite || len(next.Backup.Manga[0].Categories) != 0 {
				t.Fatalf("library after deletion: %+v", next.Backup.Manga)
			}
		})
	}
}

func TestSyncCategoryRetainedLocalSortUnique(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)

	// Keep default presets (sort=0..2) intact and commit unclaimed remote categories.
	r := prepare()
	reply := &mihon.SyncBackup{}
	reply.Categories = []mihon.Category{
		{Name: "Action", Order: 0, Unknown: mihon.SetSyncVersion(nil, "category", 1, 1700000100, "910001")},
		{Name: "Romance", Order: 1, Unknown: mihon.SetSyncVersion(nil, "category", 1, 1700000100, "910002")},
	}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 10, Backup: reply}); err != nil {
		t.Fatal(err)
	}

	assertUniqueContiguous := func(wantNames []string) {
		t.Helper()
		cats, err := f.db.Categories(ctx, f.alice)
		if err != nil {
			t.Fatal(err)
		}
		if len(cats) != len(wantNames) {
			t.Fatalf("categories count = %d, want %d: %+v", len(cats), len(wantNames), cats)
		}
		seenSort := make(map[int]string, len(cats))
		for i, c := range cats {
			if prev, dup := seenSort[c.Sort]; dup {
				t.Fatalf("duplicate category sort %d shared by %q and %q: %+v", c.Sort, prev, c.Name, cats)
			}
			seenSort[c.Sort] = c.Name
			if c.Sort != i {
				t.Fatalf("category[%d] %q has sort=%d, want %d: %+v", i, c.Name, c.Sort, i, cats)
			}
			if c.Name != wantNames[i] {
				t.Fatalf("category[%d] name=%q, want %q: %+v", i, c.Name, wantNames[i], cats)
			}
		}
	}

	wantOrder := []string{"特别关心", "稍后再看", "弃置", "Action", "Romance"}
	assertUniqueContiguous(wantOrder)

	// Replaying the same remote response must keep sort values unique, contiguous, and stable.
	r = prepare()
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 11, Backup: reply}); err != nil {
		t.Fatal(err)
	}
	assertUniqueContiguous(wantOrder)

	// Empty remote category list must retain all local categories contiguously from 0.
	r = prepare()
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 12, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}
	assertUniqueContiguous(wantOrder)

	// Explicit deletion of one remote category keeps remaining categories contiguous without gaps.
	r = prepare()
	delReply := &mihon.SyncBackup{
		Deletions: []mihon.Deletion{{Kind: "category", Key: "uid:910001"}},
	}
	delReply.Categories = []mihon.Category{reply.Categories[1]}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 13, Backup: delReply}); err != nil {
		t.Fatal(err)
	}
	assertUniqueContiguous([]string{"特别关心", "稍后再看", "弃置", "Romance"})
}

func TestSyncCategoryPartialReplyPreservesOrderAndVersion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)

	// Round 1: default presets 特别关心(0)/稍后再看(1)/弃置(2) are all at version 1.
	r1 := prepare()
	if len(r1.Request.Backup.Categories) != 3 {
		t.Fatalf("expected 3 default presets, got %d: %+v", len(r1.Request.Backup.Categories), r1.Request.Backup.Categories)
	}
	wantNames := []string{"特别关心", "稍后再看", "弃置"}
	type wireSnap struct {
		version int64
		order   int64
		uid     string
	}
	initial := make(map[string]wireSnap, 3)
	for i, c := range r1.Request.Backup.Categories {
		if c.Name != wantNames[i] {
			t.Fatalf("preset[%d] name=%q, want %q", i, c.Name, wantNames[i])
		}
		v, _, uid := mihon.SyncVersion(c.Unknown, "category")
		if v != 1 || uid == "" {
			t.Fatalf("preset[%d] %q unexpected initial version=%d uid=%q", i, c.Name, v, uid)
		}
		initial[c.Name] = wireSnap{version: v, order: c.Order, uid: uid}
	}

	assertCats := func(want []string) {
		t.Helper()
		cats, err := f.db.Categories(ctx, f.alice)
		if err != nil {
			t.Fatal(err)
		}
		if len(cats) != len(want) {
			t.Fatalf("categories count=%d, want %d: %+v", len(cats), len(want), cats)
		}
		for i, c := range cats {
			if c.Name != want[i] || c.Sort != i {
				t.Fatalf("category[%d] = (%q, sort=%d), want (%q, sort=%d): %+v", i, c.Name, c.Sort, want[i], i, cats)
			}
		}
	}

	// Remote reply contains only the first preset (特别关心).
	reply := &mihon.SyncBackup{}
	reply.Categories = []mihon.Category{r1.Request.Backup.Categories[0]}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 10, Backup: reply}); err != nil {
		t.Fatal(err)
	}
	assertCats(wantNames)

	// Round 2: order, versions, and wire Orders must all remain unchanged.
	r2 := prepare()
	if len(r2.Request.Backup.Categories) != 3 {
		t.Fatalf("round 2 categories count=%d, want 3: %+v", len(r2.Request.Backup.Categories), r2.Request.Backup.Categories)
	}
	for i, c := range r2.Request.Backup.Categories {
		if c.Name != wantNames[i] {
			t.Fatalf("round 2 category[%d] name=%q, want %q", i, c.Name, wantNames[i])
		}
		v, _, uid := mihon.SyncVersion(c.Unknown, "category")
		want := initial[c.Name]
		if v != want.version || c.Order != want.order || uid != want.uid {
			t.Fatalf("round 2 category %q drifted: got (v=%d, order=%d, uid=%q), want (v=%d, order=%d, uid=%q)",
				c.Name, v, c.Order, uid, want.version, want.order, want.uid)
		}
	}

	// Remote reply contains only the middle preset (稍后再看): relative order and versions still hold.
	midReply := &mihon.SyncBackup{}
	midReply.Categories = []mihon.Category{r2.Request.Backup.Categories[1]}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 11, Backup: midReply}); err != nil {
		t.Fatal(err)
	}
	assertCats(wantNames)

	r3 := prepare()
	for i, c := range r3.Request.Backup.Categories {
		v, _, uid := mihon.SyncVersion(c.Unknown, "category")
		want := initial[c.Name]
		if c.Name != wantNames[i] || v != want.version || c.Order != want.order || uid != want.uid {
			t.Fatalf("round 3 category[%d] %q drifted: got (v=%d, order=%d, uid=%q), want (v=%d, order=%d, uid=%q)",
				i, c.Name, v, c.Order, uid, want.version, want.order, want.uid)
		}
	}

	// Deleting the first preset shifts retained locals (稍后再看, 弃置) from sort 1,2 -> 0,1.
	// Their r.sent projection must be refreshed so the next round does not bump their versions.
	delReply := &mihon.SyncBackup{
		Deletions: []mihon.Deletion{{Kind: "category", Key: "uid:" + initial["特别关心"].uid}},
	}
	if err := f.db.CommitSync(ctx, r3, syncyomi.Response{Cursor: 12, Backup: delReply}); err != nil {
		t.Fatal(err)
	}
	wantAfterDel := []string{"稍后再看", "弃置"}
	assertCats(wantAfterDel)

	r4 := prepare()
	if len(r4.Request.Backup.Categories) != 2 {
		t.Fatalf("round 4 categories count=%d, want 2: %+v", len(r4.Request.Backup.Categories), r4.Request.Backup.Categories)
	}
	for i, c := range r4.Request.Backup.Categories {
		v, _, uid := mihon.SyncVersion(c.Unknown, "category")
		want := initial[c.Name]
		if c.Name != wantAfterDel[i] || v != want.version || c.Order != want.order || uid != want.uid {
			t.Fatalf("round 4 shifted retained category[%d] %q bumped version/order: got (v=%d, order=%d, uid=%q), want (v=%d, order=%d, uid=%q)",
				i, c.Name, v, c.Order, uid, want.version, want.order, want.uid)
		}
	}
}

func TestSyncSanitizesNonFiniteChapterNumbers(t *testing.T) {
	ctx := t.Context()
	f, prepare := syncFixture(t)

	// 1. NaN chapter number must not poison CommitSync or leave syncyomi.pending=1.
	r := prepare()
	nanReply := &mihon.SyncBackup{}
	nanReply.Manga = []mihon.Manga{{
		Source:   9,
		URL:      "/comic/fiction",
		Favorite: true,
		Chapters: []mihon.Chapter{
			{URL: "fiction/nan", Name: "NaN Ch", ChapterNumber: float32(math.NaN()), Read: true},
			{URL: "fiction/63.2", Name: "Ch 63.2", ChapterNumber: 63.2},
			{URL: "fiction/unknown", Name: "Extra", ChapterNumber: -1},
			{URL: "fiction/negzero", Name: "Prologue", ChapterNumber: float32(math.Copysign(0, -1))},
		},
	}}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 5, Backup: nanReply}); err != nil {
		t.Fatalf("CommitSync with NaN chapter failed: %v", err)
	}
	cursor, pending := syncStatus(t, f.db, f.alice)
	if cursor != 5 || pending {
		t.Fatalf("sync status after NaN commit = (cursor=%d, pending=%v), want (5, false)", cursor, pending)
	}

	// 2. +Inf and -Inf chapter numbers must be normalized to -1 and not pollute
	// the shared chapter catalog for other users (bob).
	r = prepare()
	if r.Request.Full || r.Request.Cursor != 5 {
		t.Fatalf("next PrepareSync after NaN = (Full=%v, Cursor=%d), want (false, 5)", r.Request.Full, r.Request.Cursor)
	}
	infReply := &mihon.SyncBackup{}
	infReply.Manga = []mihon.Manga{{
		Source:   9,
		URL:      "/comic/fiction",
		Favorite: true,
		Chapters: []mihon.Chapter{
			{URL: "fiction/posinf", Name: "+Inf Ch", ChapterNumber: float32(math.Inf(1))},
			{URL: "fiction/neginf", Name: "-Inf Ch", ChapterNumber: float32(math.Inf(-1))},
		},
	}}
	if err := f.db.CommitSync(ctx, r, syncyomi.Response{Cursor: 6, Backup: infReply}); err != nil {
		t.Fatalf("CommitSync with ±Inf chapters failed: %v", err)
	}
	cursor, pending = syncStatus(t, f.db, f.alice)
	if cursor != 6 || pending {
		t.Fatalf("sync status after ±Inf commit = (cursor=%d, pending=%v), want (6, false)", cursor, pending)
	}

	// Verify stored chapter numbers.
	wantNumbers := map[string]float64{
		"fiction/nan":     -1,
		"fiction/posinf":  -1,
		"fiction/neginf":  -1,
		"fiction/63.2":    63.2,
		"fiction/unknown": -1,
		"fiction/negzero": 0,
	}
	for url, want := range wantNumbers {
		var got float64
		if err := f.db.r.QueryRowContext(ctx, `SELECT number FROM chapter WHERE manga_id = ? AND url = ?`, f.manga, url).Scan(&got); err != nil {
			t.Fatalf("query chapter %q: %v", url, err)
		}
		if math.IsNaN(got) || math.IsInf(got, 0) || got != want {
			t.Errorf("chapter %q number = %v, want %v", url, got, want)
		}
	}

	// Another user (bob) reading the shared manga's chapters must marshal to JSON cleanly.
	chs, _, err := f.db.ChaptersOf(ctx, f.bob, []model.MangaID{f.manga})
	if err != nil {
		t.Fatalf("bob ChaptersOf failed: %v", err)
	}
	if _, err := json.Marshal(chs); err != nil {
		t.Fatalf("bob json.Marshal(chapters) failed: %v", err)
	}
}

func syncPersistedState(t *testing.T, db *DB, user model.UserID) syncIndex {
	t.Helper()
	var data []byte
	if err := db.r.QueryRow("SELECT state FROM syncyomi WHERE user_id=? AND active=1", user).Scan(&data); err != nil {
		t.Fatal(err)
	}
	idx := syncIndex{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &idx); err != nil {
			t.Fatal(err)
		}
	}
	return idx
}

func syncRemovalCount(t *testing.T, db *DB, user model.UserID) int {
	t.Helper()
	var n int
	if err := db.r.QueryRow("SELECT COUNT(*) FROM syncyomi_removal WHERE user_id=?", user).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSyncLocalDeletionEvictsStateAndAllowsSameTimestampRestore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)

	cat, err := f.db.CreateCategory(ctx, f.alice, "TempShelf")
	if err != nil {
		t.Fatal(err)
	}
	readAt := time.Unix(1700001234, 0)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{ReadAt: readAt}); err != nil {
		t.Fatal(err)
	}

	// Round 1: initial sync records both the category ('k') and history ('h') keys in syncyomi.state.
	r1 := prepare()
	if len(r1.Request.Backup.Categories) != 1 || len(r1.Request.Backup.Manga) != 1 || len(r1.Request.Backup.Manga[0].History) != 1 {
		t.Fatalf("unexpected round 1 payload: cats=%d manga=%+v", len(r1.Request.Backup.Categories), r1.Request.Backup.Manga)
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 5, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Delete the category and clear reading history locally.
	if err := f.db.DeleteCategory(ctx, f.alice, cat.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ClearHistory(ctx, f.alice, HistoryClear{All: true}); err != nil {
		t.Fatal(err)
	}

	// Round 2: sends deletion tombstones for both category and history, then commits an empty server reply.
	r2 := prepare()
	if len(r2.Request.Deletions) != 2 {
		t.Fatalf("expected 2 outgoing deletions, got %+v", r2.Request.Deletions)
	}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 6, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Persisted syncyomi.state must no longer retain the deleted 'k' or 'h' keys.
	state := syncPersistedState(t, f.db, f.alice)
	for k := range state {
		if strings.HasPrefix(k, "k") || strings.HasPrefix(k, "h") {
			t.Fatalf("stale deleted key %q leaked in syncyomi.state: %+v", k, state)
		}
	}
	if n := syncRemovalCount(t, f.db, f.alice); n != 0 {
		t.Fatalf("expected syncyomi_removal to be cleared, got %d rows", n)
	}

	// Restore reading history with the exact same original readAt timestamp.
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{ReadAt: readAt}); err != nil {
		t.Fatal(err)
	}

	// Round 3: incremental sync must include and upload the restored history record.
	r3 := prepare()
	if r3.Request.Full || r3.Request.Cursor != 6 {
		t.Fatalf("expected incremental round 3 from cursor 6, got Full=%v Cursor=%d", r3.Request.Full, r3.Request.Cursor)
	}
	if len(r3.Request.Backup.Manga) != 1 || len(r3.Request.Backup.Manga[0].History) != 1 {
		t.Fatalf("restored same-timestamp history was dropped: manga=%+v", r3.Request.Backup.Manga)
	}
	if got := r3.Request.Backup.Manga[0].History[0].LastRead; got != readAt.UnixMilli() {
		t.Fatalf("restored history LastRead=%d, want %d", got, readAt.UnixMilli())
	}
}

func TestSyncLocalDeletionRollbackPreservesRemovalsAndRetries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)

	cat, err := f.db.CreateCategory(ctx, f.alice, "RollbackShelf")
	if err != nil {
		t.Fatal(err)
	}
	readAt := time.Unix(1700002345, 0)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{ReadAt: readAt}); err != nil {
		t.Fatal(err)
	}

	r1 := prepare()
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 10, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.DeleteCategory(ctx, f.alice, cat.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ClearHistory(ctx, f.alice, HistoryClear{All: true}); err != nil {
		t.Fatal(err)
	}

	// Round 2: CommitSync fails due to an invalid remote payload and rolls back.
	r2 := prepare()
	if len(r2.Request.Deletions) != 2 {
		t.Fatalf("expected 2 deletions in round 2, got %+v", r2.Request.Deletions)
	}
	bad := &mihon.SyncBackup{}
	bad.Manga = []mihon.Manga{{Source: 9, URL: "/comic/fiction", Chapters: []mihon.Chapter{{URL: ""}}}}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 11, Backup: bad}); err == nil {
		t.Fatal("expected CommitSync to fail on invalid remote payload")
	}

	// Rollback must preserve syncyomi_removal rows and the unacknowledged k/h keys in syncyomi.state.
	if n := syncRemovalCount(t, f.db, f.alice); n != 2 {
		t.Fatalf("expected 2 pending syncyomi_removal rows after rollback, got %d", n)
	}
	stateAfterRollback := syncPersistedState(t, f.db, f.alice)
	hasK, hasH := false, false
	for k := range stateAfterRollback {
		if strings.HasPrefix(k, "k") {
			hasK = true
		}
		if strings.HasPrefix(k, "h") {
			hasH = true
		}
	}
	if !hasK || !hasH {
		t.Fatalf("rollback lost pre-commit state keys (hasK=%v, hasH=%v): %+v", hasK, hasH, stateAfterRollback)
	}

	// Retry PrepareSync must still resend both deletion tombstones.
	retry := prepare()
	if !retry.Request.Full || len(retry.Request.Deletions) != 2 {
		t.Fatalf("retry lost deletion tombstones: Full=%v Deletions=%+v", retry.Request.Full, retry.Request.Deletions)
	}
	if err := f.db.CommitSync(ctx, retry, syncyomi.Response{Cursor: 12, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}
	stateAfterCommit := syncPersistedState(t, f.db, f.alice)
	for k := range stateAfterCommit {
		if strings.HasPrefix(k, "k") || strings.HasPrefix(k, "h") {
			t.Fatalf("stale deleted key %q remained after retry commit: %+v", k, stateAfterCommit)
		}
	}
	if n := syncRemovalCount(t, f.db, f.alice); n != 0 {
		t.Fatalf("expected 0 syncyomi_removal rows after retry commit, got %d", n)
	}
}

func TestSyncLocalDeletionWithRemoteUpdateSameRound(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)

	cat, err := f.db.CreateCategory(ctx, f.alice, "SharedShelf")
	if err != nil {
		t.Fatal(err)
	}
	oldReadAt := time.Unix(1700003000, 0)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{ReadAt: oldReadAt}); err != nil {
		t.Fatal(err)
	}

	r1 := prepare()
	_, _, catUID := mihon.SyncVersion(r1.Request.Backup.Categories[0].Unknown, "category")
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 20, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}
	oldState := syncPersistedState(t, f.db, f.alice)
	var oldCatKey string
	for k := range oldState {
		if strings.HasPrefix(k, "k") {
			oldCatKey = k
		}
	}
	if oldCatKey == "" {
		t.Fatal("missing initial category key in syncyomi.state")
	}

	// Locally delete both category and history.
	if err := f.db.DeleteCategory(ctx, f.alice, cat.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ClearHistory(ctx, f.alice, HistoryClear{All: true}); err != nil {
		t.Fatal(err)
	}

	// Round 2: remote responds in the SAME round with a newer version of the category and a newer history timestamp.
	r2 := prepare()
	if len(r2.Request.Deletions) != 2 {
		t.Fatalf("expected 2 outgoing deletions, got %+v", r2.Request.Deletions)
	}
	newReadAt := time.Unix(1700004000, 0)
	reply := &mihon.SyncBackup{}
	reply.Categories = []mihon.Category{{
		Name:    "SharedShelf Updated",
		Order:   77,
		Unknown: mihon.SetSyncVersion(nil, "category", 5, 1700004000, catUID),
	}}
	reply.Manga = []mihon.Manga{{
		Source:   9,
		URL:      "/comic/fiction",
		Favorite: true,
		History:  []mihon.History{{URL: "fiction/1", LastRead: newReadAt.UnixMilli()}},
	}}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 21, Backup: reply}); err != nil {
		t.Fatal(err)
	}

	// Verify old category key was evicted, while remote's new category and history are persisted in DB and syncyomi.state.
	state := syncPersistedState(t, f.db, f.alice)
	if _, leaked := state[oldCatKey]; leaked {
		t.Fatalf("old deleted category key %q leaked alongside new remote category: %+v", oldCatKey, state)
	}
	kCount := 0
	for k := range state {
		if strings.HasPrefix(k, "k") {
			kCount++
		}
	}
	if kCount != 1 {
		t.Fatalf("expected exactly 1 category key in syncyomi.state, got %d: %+v", kCount, state)
	}
	const histKey = "h9|/comic/fiction\x1ffiction/1"
	if got := state[histKey].Value; got != "1700004000000" {
		t.Fatalf("remote history state=%q, want 1700004000000", got)
	}
	cats, err := f.db.Categories(ctx, f.alice)
	if err != nil || len(cats) != 1 || cats[0].Name != "SharedShelf Updated" {
		t.Fatalf("unexpected local categories after same-round remote update: %+v, err=%v", cats, err)
	}
	states, err := f.db.ChapterStates(ctx, f.alice, f.manga)
	if err != nil || !states[f.chapters[0]].LastReadAt.Equal(newReadAt) {
		t.Fatalf("unexpected local history after same-round remote update: %+v, err=%v", states[f.chapters[0]], err)
	}

	// Next incremental round must be clean (no spurious re-uploads or deletions).
	r3 := prepare()
	if len(r3.Request.Deletions) != 0 || len(r3.Request.Backup.Manga) != 0 {
		t.Fatalf("expected clean round 3 after same-round remote update, got deletions=%+v manga=%+v", r3.Request.Deletions, r3.Request.Backup.Manga)
	}
}

func TestSyncLocalDeletionConcurrentSameTimestampRecreate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)

	readAt := time.Unix(1700005000, 0)
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{ReadAt: readAt}); err != nil {
		t.Fatal(err)
	}
	r1 := prepare()
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 30, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Clear history locally, prepare round 2 (which emits a deletion tombstone).
	if _, err := f.db.ClearHistory(ctx, f.alice, HistoryClear{All: true}); err != nil {
		t.Fatal(err)
	}
	r2 := prepare()
	if len(r2.Request.Deletions) != 1 || r2.Request.Deletions[0].Kind != "history" {
		t.Fatalf("expected 1 history deletion, got %+v", r2.Request.Deletions)
	}

	// While round 2 is in flight, concurrently restore history locally with the exact same timestamp.
	if err := f.db.PatchChapterStates(ctx, f.alice, f.chapters[:1], StatePatch{ReadAt: readAt}); err != nil {
		t.Fatal(err)
	}

	// Even if remote echoes a history deletion tombstone, the concurrently restored local history must survive.
	reply := &mihon.SyncBackup{
		Deletions: []mihon.Deletion{{Kind: "history", Key: "9|/comic/fiction\x1ffiction/1"}},
	}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 31, Backup: reply}); err != nil {
		t.Fatal(err)
	}
	states, err := f.db.ChapterStates(ctx, f.alice, f.manga)
	if err != nil || !states[f.chapters[0]].LastReadAt.Equal(readAt) {
		t.Fatalf("concurrently restored local history was wiped: %+v, err=%v", states[f.chapters[0]], err)
	}

	// Round 3 must upload the concurrently restored history.
	r3 := prepare()
	if len(r3.Request.Backup.Manga) != 1 || len(r3.Request.Backup.Manga[0].History) != 1 {
		t.Fatalf("concurrently restored history was not uploaded on next round: %+v", r3.Request.Backup.Manga)
	}
}

func roundTripSyncBackup(t *testing.T, b *mihon.SyncBackup) *mihon.SyncBackup {
	t.Helper()
	var buf bytes.Buffer
	if err := mihon.EncodeSync(&buf, b); err != nil {
		t.Fatalf("EncodeSync: %v", err)
	}
	decoded, err := mihon.DecodeSync(&buf, 1<<20)
	if err != nil {
		t.Fatalf("DecodeSync: %v", err)
	}
	return decoded
}

func mangaCategoryRows(t *testing.T, db *DB, uid model.UserID, mid model.MangaID) map[model.CategoryID]int64 {
	t.Helper()
	rows, err := db.r.QueryContext(t.Context(), `SELECT category_id, added_at FROM category_manga WHERE user_id = ? AND manga_id = ?`, uid, mid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := make(map[model.CategoryID]int64)
	for rows.Next() {
		var cid model.CategoryID
		var addedAt int64
		if err := rows.Scan(&cid, &addedAt); err != nil {
			t.Fatal(err)
		}
		out[cid] = addedAt
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSyncRemoteClearCategoriesRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, prepare := syncFixture(t)
	clearSyncPresets(t, f)

	catA, err := f.db.CreateCategory(ctx, f.alice, "Alpha")
	if err != nil {
		t.Fatal(err)
	}
	catB, err := f.db.CreateCategory(ctx, f.alice, "Beta")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{catA.ID}); err != nil {
		t.Fatal(err)
	}

	// Round 1: establish a favorited manga with categories and sync.
	r1 := prepare()
	if len(r1.Request.Backup.Manga) != 1 || len(r1.Request.Backup.Manga[0].Categories) != 1 {
		t.Fatalf("round 1 expected 1 manga with 1 category, got %+v", r1.Request.Backup.Manga)
	}
	catOrderByName := make(map[string]int64, len(r1.Request.Backup.Categories))
	for _, c := range r1.Request.Backup.Categories {
		catOrderByName[c.Name] = c.Order
	}
	v1, _, _ := mihon.SyncVersion(r1.Request.Backup.Manga[0].Unknown, "manga")
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 10, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Round 2: remote clears all categories while keeping Favorite=true (version v2).
	// Round-trip through protobuf EncodeSync/DecodeSync so m.Categories decodes as nil.
	r2 := prepare()
	v2 := v1 + 1
	remoteClear := roundTripSyncBackup(t, &mihon.SyncBackup{
		Backup: mihon.Backup{
			Manga: []mihon.Manga{{
				Source:     9,
				URL:        "/comic/fiction",
				Title:      "Fiction",
				Favorite:   true,
				DateAdded:  1700000100000,
				Categories: []int64{},
				Unknown:    mihon.SetSyncVersion(nil, "manga", v2, 1700000100, ""),
			}},
		},
	})
	if len(remoteClear.Manga) != 1 || remoteClear.Manga[0].Categories != nil {
		t.Fatalf("expected protobuf DecodeSync to yield nil Categories, got %#v", remoteClear.Manga)
	}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 11, Backup: remoteClear}); err != nil {
		t.Fatal(err)
	}
	if got := mangaCategoryRows(t, f.db, f.alice, f.manga); len(got) != 0 {
		t.Fatalf("round 2 local category_manga not cleared after remote empty categories: %+v", got)
	}
	state := syncPersistedState(t, f.db, f.alice)
	if got := state["m9|/comic/fiction"].Version; got != v2 {
		t.Fatalf("round 2 persisted manga version = %d, want %d", got, v2)
	}

	// Round 3: PrepareSync must emit 0 manga deltas, must not bump version, and must not resurrect categories.
	r3 := prepare()
	if len(r3.Request.Backup.Manga) != 0 {
		t.Fatalf("round 3 resurrected cleared categories or bumped version: %+v", r3.Request.Backup.Manga)
	}

	// Edge case: idempotent repeated empty-category sync.
	v3 := v2 + 1
	remoteClearAgain := roundTripSyncBackup(t, &mihon.SyncBackup{
		Backup: mihon.Backup{
			Manga: []mihon.Manga{{
				Source:     9,
				URL:        "/comic/fiction",
				Title:      "Fiction",
				Favorite:   true,
				DateAdded:  1700000100000,
				Categories: []int64{},
				Unknown:    mihon.SetSyncVersion(nil, "manga", v3, 1700000200, ""),
			}},
		},
	})
	if err := f.db.CommitSync(ctx, r3, syncyomi.Response{Cursor: 12, Backup: remoteClearAgain}); err != nil {
		t.Fatal(err)
	}
	if got := mangaCategoryRows(t, f.db, f.alice, f.manga); len(got) != 0 {
		t.Fatalf("repeated empty categories left local rows: %+v", got)
	}
	r4 := prepare()
	if len(r4.Request.Backup.Manga) != 0 {
		t.Fatalf("repeated empty categories caused spurious upload: %+v", r4.Request.Backup.Manga)
	}

	// Edge case: re-adding a category from empty, then adding a second category while preserving added_at.
	v4 := v3 + 1
	const firstJoinAt int64 = 1700000300000
	remoteReAdd := roundTripSyncBackup(t, &mihon.SyncBackup{
		Backup: mihon.Backup{
			Categories: r1.Request.Backup.Categories,
			Manga: []mihon.Manga{{
				Source:     9,
				URL:        "/comic/fiction",
				Title:      "Fiction",
				Favorite:   true,
				DateAdded:  firstJoinAt,
				Categories: []int64{catOrderByName["Alpha"]},
				Unknown:    mihon.SetSyncVersion(nil, "manga", v4, 1700000300, ""),
			}},
		},
	})
	if err := f.db.CommitSync(ctx, r4, syncyomi.Response{Cursor: 13, Backup: remoteReAdd}); err != nil {
		t.Fatal(err)
	}
	gotRows := mangaCategoryRows(t, f.db, f.alice, f.manga)
	if len(gotRows) != 1 || gotRows[catA.ID] != firstJoinAt {
		t.Fatalf("re-add from empty categories = %+v, want {%d: %d}", gotRows, catA.ID, firstJoinAt)
	}

	r5 := prepare()
	v5 := v4 + 1
	const secondJoinAt int64 = 1700000400000
	remoteAddSecond := roundTripSyncBackup(t, &mihon.SyncBackup{
		Backup: mihon.Backup{
			Categories: r1.Request.Backup.Categories,
			Manga: []mihon.Manga{{
				Source:     9,
				URL:        "/comic/fiction",
				Title:      "Fiction",
				Favorite:   true,
				DateAdded:  secondJoinAt,
				Categories: []int64{catOrderByName["Alpha"], catOrderByName["Beta"]},
				Unknown:    mihon.SetSyncVersion(nil, "manga", v5, 1700000400, ""),
			}},
		},
	})
	if err := f.db.CommitSync(ctx, r5, syncyomi.Response{Cursor: 14, Backup: remoteAddSecond}); err != nil {
		t.Fatal(err)
	}
	gotRows = mangaCategoryRows(t, f.db, f.alice, f.manga)
	if len(gotRows) != 2 || gotRows[catA.ID] != firstJoinAt || gotRows[catB.ID] != secondJoinAt {
		t.Fatalf("non-empty category update altered existing added_at: %+v, want Alpha=%d Beta=%d", gotRows, firstJoinAt, secondJoinAt)
	}

	// Edge case: local dirty edit during in-flight round (skipLibrary protection) must not be wiped by remote empty categories.
	r6 := prepare()
	if err := f.db.SetMangaCategories(ctx, f.alice, f.manga, []model.CategoryID{catB.ID}); err != nil {
		t.Fatal(err)
	}
	v6 := v5 + 1
	remoteClearWhileDirty := roundTripSyncBackup(t, &mihon.SyncBackup{
		Backup: mihon.Backup{
			Manga: []mihon.Manga{{
				Source:     9,
				URL:        "/comic/fiction",
				Title:      "Fiction",
				Favorite:   true,
				DateAdded:  secondJoinAt,
				Categories: []int64{},
				Unknown:    mihon.SetSyncVersion(nil, "manga", v6, 1700000500, ""),
			}},
		},
	})
	if err := f.db.CommitSync(ctx, r6, syncyomi.Response{Cursor: 15, Backup: remoteClearWhileDirty}); err != nil {
		t.Fatal(err)
	}
	gotRows = mangaCategoryRows(t, f.db, f.alice, f.manga)
	if len(gotRows) != 1 || gotRows[catB.ID] == 0 {
		t.Fatalf("skipLibrary protection failed to preserve concurrent local edit: %+v", gotRows)
	}
	r7 := prepare()
	if len(r7.Request.Backup.Manga) != 1 || !slices.Equal(r7.Request.Backup.Manga[0].Categories, []int64{catOrderByName["Beta"]}) {
		t.Fatalf("dirty local category edit was not uploaded on next round: %+v", r7.Request.Backup.Manga)
	}
	if err := f.db.CommitSync(ctx, r7, syncyomi.Response{Cursor: 16, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Edge case: Favorite=false unfavorite removal path remains intact.
	r8 := prepare()
	v8 := v6 + 2
	remoteUnfavorite := roundTripSyncBackup(t, &mihon.SyncBackup{
		Backup: mihon.Backup{
			Manga: []mihon.Manga{{
				Source:     9,
				URL:        "/comic/fiction",
				Title:      "Fiction",
				Favorite:   false,
				Categories: []int64{},
				Unknown:    mihon.SetSyncVersion(nil, "manga", v8, 1700000600, ""),
			}},
		},
	})
	if err := f.db.CommitSync(ctx, r8, syncyomi.Response{Cursor: 17, Backup: remoteUnfavorite}); err != nil {
		t.Fatal(err)
	}
	if lib, err := f.db.Library(ctx, f.alice); err != nil || len(lib) != 0 {
		t.Fatalf("Favorite=false did not remove library entry: lib=%+v err=%v", lib, err)
	}
	if got := mangaCategoryRows(t, f.db, f.alice, f.manga); len(got) != 0 {
		t.Fatalf("Favorite=false left category_manga rows: %+v", got)
	}
}

func TestSyncMergeMangaSuppressesSpuriousUnfavorite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	scope := []byte("fiction-merge")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	// Install a plugin with MihonID=100 and add /manga/foo under it (not favorited).
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-merge", Version: "1.0.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100},
	}}); err != nil {
		t.Fatal(err)
	}
	pluginSource, err := f.db.ResolveMihonSource(ctx, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	pluginManga, err := f.db.AddBrowsedManga(ctx, pluginSource, []model.MangaInfo{{URL: "/manga/foo", Title: "Foo Plugin"}})
	if err != nil {
		t.Fatal(err)
	}

	// Create a foreign source with higher MihonID=200 having the same URL /manga/foo, and favorite it.
	foreignSource, err := f.db.ResolveMihonSource(ctx, 200, "Foreign Site")
	if err != nil {
		t.Fatal(err)
	}
	foreignManga, err := f.db.AddBrowsedManga(ctx, foreignSource, []model.MangaInfo{{URL: "/manga/foo", Title: "Foo Foreign"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, foreignManga[0].ID); err != nil {
		t.Fatal(err)
	}

	// Round 1 sync acknowledges 200|/manga/foo as Favorite=true.
	r1, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Upgrade the plugin to claim MihonID=200 alongside 100, triggering remapSource -> mergeManga.
	res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-merge", Version: "1.1.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100, 200},
	}})
	if err != nil || res.MergedManga != 1 {
		t.Fatalf("InstallPlugin = %+v, %v; want MergedManga=1", res, err)
	}

	// Library entry must remain on the merged target manga.
	lib, err := f.db.LibraryItems(ctx, f.alice)
	if err != nil || !containsManga(lib, pluginManga[0].ID) {
		t.Fatalf("merged library entry missing: lib=%v err=%v", lib, err)
	}

	// No spurious syncyomi_removal row for the old alias 200|/manga/foo.
	var spurious int
	if err := f.db.r.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM syncyomi_removal WHERE user_id=? AND kind='manga' AND key='200|/manga/foo'",
		f.alice).Scan(&spurious); err != nil {
		t.Fatal(err)
	}
	if spurious != 0 {
		t.Fatalf("syncyomi_removal recorded %d spurious unfavorite rows for 200|/manga/foo", spurious)
	}

	// Round 2 PrepareSync must emit only the canonical alias (100, Favorite=true)
	// and never emit a spurious Favorite=false for the old alias (200).
	r2, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	var sawCanonicalFav, sawSpuriousUnfav bool
	for _, m := range r2.Request.Backup.Manga {
		if m.URL != "/manga/foo" {
			continue
		}
		if m.Source == 100 && m.Favorite {
			sawCanonicalFav = true
		}
		if m.Source == 200 && !m.Favorite {
			sawSpuriousUnfav = true
		}
	}
	if sawSpuriousUnfav {
		t.Fatalf("Round 2 PrepareSync emitted spurious Favorite=false for old alias 200: %+v", r2.Request.Backup.Manga)
	}
	if !sawCanonicalFav {
		t.Fatalf("Round 2 PrepareSync missing canonical Favorite=true for source 100: %+v", r2.Request.Backup.Manga)
	}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 2, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Verify normal unfavorite path still records syncyomi_removal after mergeManga restores active=1.
	if err := f.db.RemoveFromLibrary(ctx, f.alice, pluginManga[0].ID); err != nil {
		t.Fatal(err)
	}
	var legit int
	if err := f.db.r.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM syncyomi_removal WHERE user_id=? AND kind='manga' AND key='100|/manga/foo'",
		f.alice).Scan(&legit); err != nil {
		t.Fatal(err)
	}
	if legit != 1 {
		t.Fatalf("explicit RemoveFromLibrary after merge recorded %d rows for 100|/manga/foo, want 1", legit)
	}
}

func TestSyncMergeMangaInFlightCommitAndMultiUser(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)

	aliceScopeOld := []byte("alice-old")
	aliceScopeActive := []byte("alice-active")
	bobScopeInactive := []byte("bob-inactive")

	// Alice has an inactive legacy scope and an active scope.
	if _, err := f.db.SyncDevice(ctx, f.alice, aliceScopeOld, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncDevice(ctx, f.alice, aliceScopeActive, true); err != nil {
		t.Fatal(err)
	}
	// Bob has a SyncYomi row that is currently inactive (active = 0).
	if _, err := f.db.SyncDevice(ctx, f.bob, bobScopeInactive, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, "UPDATE syncyomi SET active = 0 WHERE user_id = ?", f.bob); err != nil {
		t.Fatal(err)
	}
	// Charlie has no SyncYomi row at all.
	charlie, err := f.db.CreateUser(ctx, "charlie", model.RoleUser, "password-hash")
	if err != nil {
		t.Fatal(err)
	}

	// Install plugin with MihonID=100 and seed /manga/shared and /manga/other.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-merge-multi", Version: "1.0.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100},
	}}); err != nil {
		t.Fatal(err)
	}
	pluginSource, err := f.db.ResolveMihonSource(ctx, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	pluginManga, err := f.db.AddBrowsedManga(ctx, pluginSource, []model.MangaInfo{
		{URL: "/manga/shared", Title: "Shared Plugin"},
		{URL: "/manga/other", Title: "Other Plugin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	foreignSource, err := f.db.ResolveMihonSource(ctx, 200, "Foreign Site")
	if err != nil {
		t.Fatal(err)
	}
	foreignManga, err := f.db.AddBrowsedManga(ctx, foreignSource, []model.MangaInfo{{URL: "/manga/shared", Title: "Shared Foreign"}})
	if err != nil {
		t.Fatal(err)
	}

	// All three users favorite the foreign manga; Alice also favorites /manga/other so we can create a real tombstone.
	for _, uid := range []model.UserID{f.alice, f.bob, charlie.ID} {
		if err := f.db.AddToLibrary(ctx, uid, foreignManga[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.AddToLibrary(ctx, f.alice, pluginManga[1].ID); err != nil {
		t.Fatal(err)
	}

	// Round 1 sync establishes baseline for Alice.
	r1, err := f.db.PrepareSync(ctx, f.alice, aliceScopeActive)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Alice explicitly unfavorites /manga/other before the merge, creating a legitimate tombstone.
	if err := f.db.RemoveFromLibrary(ctx, f.alice, pluginManga[1].ID); err != nil {
		t.Fatal(err)
	}

	// Start an in-flight sync round for Alice (captures r2.high including the legitimate tombstone).
	r2, err := f.db.PrepareSync(ctx, f.alice, aliceScopeActive)
	if err != nil {
		t.Fatal(err)
	}

	// While r2 is in flight, plugin upgrade claims MihonID=200 and merges /manga/shared for all 3 users.
	res, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-merge-multi", Version: "1.1.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100, 200},
	}})
	if err != nil || res.MergedManga != 1 {
		t.Fatalf("InstallPlugin = %+v, %v; want MergedManga=1", res, err)
	}

	// Verify legitimate pre-existing tombstone was NOT deleted by mergeManga.
	var legitBeforeCommit int
	if err := f.db.r.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM syncyomi_removal WHERE user_id=? AND scope=? AND kind='manga' AND key='100|/manga/other'",
		f.alice, aliceScopeActive).Scan(&legitBeforeCommit); err != nil {
		t.Fatal(err)
	}
	if legitBeforeCommit != 1 {
		t.Fatalf("pre-existing legitimate tombstone count = %d, want 1", legitBeforeCommit)
	}

	// Verify mergeManga did NOT create any spurious removal row after r2.high.
	var spuriousAfterHigh int
	if err := f.db.r.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM syncyomi_removal WHERE user_id=? AND scope=? AND id>?",
		f.alice, aliceScopeActive, r2.high).Scan(&spuriousAfterHigh); err != nil {
		t.Fatal(err)
	}
	if spuriousAfterHigh != 0 {
		t.Fatalf("mergeManga created %d spurious syncyomi_removal rows after r2.high", spuriousAfterHigh)
	}

	// CommitSync for the stale in-flight round must fail with ErrSyncConflict
	// because normalizeSyncIndex rewrote syncyomi.state while r2 was in flight.
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 2, Backup: &mihon.SyncBackup{}}); !errors.Is(err, ErrSyncConflict) {
		t.Fatalf("in-flight CommitSync = %v, want ErrSyncConflict", err)
	}

	// Verify exact syncyomi.active states across all users and scopes after rollback.
	var aliceOldActive, aliceCurActive, aliceCurPending, bobActive, charlieRows int
	var aliceCurCursor int64
	if err := f.db.r.QueryRowContext(ctx, "SELECT active FROM syncyomi WHERE user_id=? AND scope=?", f.alice, aliceScopeOld).Scan(&aliceOldActive); err != nil {
		t.Fatal(err)
	}
	if err := f.db.r.QueryRowContext(ctx, "SELECT active, cursor, pending FROM syncyomi WHERE user_id=? AND scope=?", f.alice, aliceScopeActive).Scan(&aliceCurActive, &aliceCurCursor, &aliceCurPending); err != nil {
		t.Fatal(err)
	}
	if err := f.db.r.QueryRowContext(ctx, "SELECT active FROM syncyomi WHERE user_id=? AND scope=?", f.bob, bobScopeInactive).Scan(&bobActive); err != nil {
		t.Fatal(err)
	}
	if err := f.db.r.QueryRowContext(ctx, "SELECT COUNT(*) FROM syncyomi WHERE user_id=?", charlie.ID).Scan(&charlieRows); err != nil {
		t.Fatal(err)
	}
	if aliceOldActive != 0 || aliceCurActive != 1 || bobActive != 0 || charlieRows != 0 {
		t.Fatalf("unexpected syncyomi active states: aliceOld=%d aliceCur=%d bob=%d charlieRows=%d; want 0,1,0,0",
			aliceOldActive, aliceCurActive, bobActive, charlieRows)
	}
	if aliceCurCursor != 1 || aliceCurPending != 1 {
		t.Fatalf("after conflict rollback: cursor=%d pending=%d; want 1,1", aliceCurCursor, aliceCurPending)
	}

	// Retry round must succeed with Full=true, Cursor=0 and advance cursor cleanly.
	r3, err := f.db.PrepareSync(ctx, f.alice, aliceScopeActive)
	if err != nil {
		t.Fatal(err)
	}
	if !r3.Request.Full || r3.Request.Cursor != 0 {
		t.Fatalf("retry PrepareSync Full=%v Cursor=%d; want true, 0", r3.Request.Full, r3.Request.Cursor)
	}
	if err := f.db.CommitSync(ctx, r3, syncyomi.Response{Cursor: 2, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatalf("retry CommitSync failed: %v", err)
	}

	// All three users must still have the merged manga in their library.
	for _, uid := range []model.UserID{f.alice, f.bob, charlie.ID} {
		lib, err := f.db.LibraryItems(ctx, uid)
		if err != nil || !containsManga(lib, pluginManga[0].ID) {
			t.Fatalf("user %d missing merged manga in library: lib=%v err=%v", uid, lib, err)
		}
	}
}

func TestSyncRemapSourceAliasMergeDeadlock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	scope := []byte("fiction-deadlock")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	// Install plugin with canonical MihonID=100 and seed /manga/foo.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-deadlock", Version: "1.0.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100},
	}}); err != nil {
		t.Fatal(err)
	}
	pluginSource, err := f.db.ResolveMihonSource(ctx, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	pluginManga, err := f.db.AddBrowsedManga(ctx, pluginSource, []model.MangaInfo{{URL: "/manga/foo", Title: "Foo"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, pluginManga[0].ID); err != nil {
		t.Fatal(err)
	}

	// Foreign source with MihonID=200 holds the same URL /manga/foo.
	foreignSource, err := f.db.ResolveMihonSource(ctx, 200, "Foreign Site")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.AddBrowsedManga(ctx, foreignSource, []model.MangaInfo{{URL: "/manga/foo", Title: "Foo Foreign"}}); err != nil {
		t.Fatal(err)
	}

	// Round 1 establishes cursor=1, pending=false.
	r1, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Plugin upgrade claims MihonID=200 alongside 100 via remapSource.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-deadlock", Version: "1.1.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100, 200},
	}}); err != nil {
		t.Fatal(err)
	}

	// Round 2: remote echoes both historical alias copies (100 and 200) for /manga/foo.
	r2, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	reply := &mihon.SyncBackup{
		Backup: mihon.Backup{
			Manga: []mihon.Manga{
				{
					Source:    100,
					URL:       "/manga/foo",
					Title:     "Foo",
					Favorite:  true,
					DateAdded: 1700000002000,
					Unknown:   mihon.SetSyncVersion(nil, "manga", 2, 200, ""),
					Chapters: []mihon.Chapter{{
						URL:          "/manga/foo/ch1",
						Read:         true,
						LastPageRead: 10,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 200, ""),
					}},
					History: []mihon.History{{URL: "/manga/foo/ch1", LastRead: 1700000005000, ReadDuration: 300}},
				},
				{
					Source:    200,
					URL:       "/manga/foo",
					Title:     "Foo Foreign",
					Favorite:  true,
					DateAdded: 1700000001000,
					Unknown:   mihon.SetSyncVersion(nil, "manga", 1, 100, ""),
					Chapters: []mihon.Chapter{{
						URL:          "/manga/foo/ch1",
						Bookmark:     true,
						LastPageRead: 18,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 3, 300, ""),
					}},
					History: []mihon.History{{URL: "/manga/foo/ch1", LastRead: 1700000009000, ReadDuration: 120}},
				},
			},
		},
	}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 2, Backup: reply}); err != nil {
		t.Fatalf("Round 2 CommitSync failed with multi-alias copies: %v", err)
	}

	cursor, pending := syncStatus(t, f.db, f.alice)
	if cursor != 2 || pending {
		t.Fatalf("after Round 2 CommitSync: cursor=%d pending=%v, want cursor=2 pending=false", cursor, pending)
	}

	// Round 3 must remain incremental (Full=false, Cursor=2), not deadlocked in Full=true, Cursor=0.
	r3, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if r3.Request.Full || r3.Request.Cursor != 2 {
		t.Fatalf("Round 3 PrepareSync: Full=%v Cursor=%d, want Full=false Cursor=2", r3.Request.Full, r3.Request.Cursor)
	}

	// Verify merged chapter progress and history were preserved.
	chs, err := f.db.Chapters(ctx, pluginManga[0].ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("Chapters = %+v, %v; want 1 chapter", chs, err)
	}
	states, err := f.db.ChapterStates(ctx, f.alice, pluginManga[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	st := states[chs[0].ID]
	if !st.Read || !st.Bookmarked || st.LastPage != 18 || st.LastReadAt.UnixMilli() != 1700000009000 {
		t.Fatalf("merged chapter state = %+v; want read=true bookmarked=true last_page=18 last_read=1700000009000", st)
	}
}

func TestSyncRemapSourceClearsStaleRemovalAndPreventsSilentUnfavorite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	aliceActive := []byte("alice-active")
	aliceInactive := []byte("alice-inactive")
	bobScope := []byte("bob-active")

	if _, err := f.db.SyncDevice(ctx, f.alice, aliceInactive, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncDevice(ctx, f.alice, aliceActive, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncDevice(ctx, f.bob, bobScope, true); err != nil {
		t.Fatal(err)
	}

	// Install plugin with MihonID=100 and favorite /manga/bar for Alice and Bob.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-unfav", Version: "1.0.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100},
	}}); err != nil {
		t.Fatal(err)
	}
	pluginSource, err := f.db.ResolveMihonSource(ctx, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	pluginManga, err := f.db.AddBrowsedManga(ctx, pluginSource, []model.MangaInfo{{URL: "/manga/bar", Title: "Bar Plugin"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, uid := range []model.UserID{f.alice, f.bob} {
		if err := f.db.AddToLibrary(ctx, uid, pluginManga[0].ID); err != nil {
			t.Fatal(err)
		}
	}

	// Foreign source with MihonID=200 also had /manga/bar; Alice and Bob previously favorited and synced it.
	foreignSource, err := f.db.ResolveMihonSource(ctx, 200, "Foreign Site")
	if err != nil {
		t.Fatal(err)
	}
	foreignManga, err := f.db.AddBrowsedManga(ctx, foreignSource, []model.MangaInfo{{URL: "/manga/bar", Title: "Bar Foreign"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, uid := range []model.UserID{f.alice, f.bob} {
		if err := f.db.AddToLibrary(ctx, uid, foreignManga[0].ID); err != nil {
			t.Fatal(err)
		}
	}

	// Round 1 sync records both 100|/manga/bar and 200|/manga/bar in syncyomi.state for Alice and Bob.
	for _, pair := range []struct {
		uid   model.UserID
		scope []byte
	}{{f.alice, aliceActive}, {f.bob, bobScope}} {
		r1, err := f.db.PrepareSync(ctx, pair.uid, pair.scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
			t.Fatal(err)
		}
	}
	// Seed inactive scope state and removal with old alias 200 keys for Alice.
	inactiveState, err := json.Marshal(syncIndex{
		"m200|/manga/bar": {Value: "true []", Version: 2, Modified: 150},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, "UPDATE syncyomi SET state=? WHERE user_id=? AND scope=?", inactiveState, f.alice, aliceInactive); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, "INSERT INTO syncyomi_removal(user_id, scope, kind, key, at) VALUES(?, ?, 'manga', '200|/manga/bar', 160)", f.alice, aliceInactive); err != nil {
		t.Fatal(err)
	}

	// Before plugin upgrade, Alice and Bob remove the duplicate foreign entry (200|/manga/bar),
	// leaving a stale syncyomi_removal tombstone for 200|/manga/bar while 100|/manga/bar remains favorited.
	for _, uid := range []model.UserID{f.alice, f.bob} {
		if err := f.db.RemoveFromLibrary(ctx, uid, foreignManga[0].ID); err != nil {
			t.Fatal(err)
		}
	}

	// Plugin upgrade claims MihonID=200 via remapSource.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-unfav", Version: "1.1.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100, 200},
	}}); err != nil {
		t.Fatal(err)
	}

	// All stale 200|/manga/bar tombstones across all users and scopes (including inactive) must be cleared.
	var staleRemovals int
	if err := f.db.r.QueryRowContext(ctx, "SELECT COUNT(*) FROM syncyomi_removal WHERE key LIKE '200|%'").Scan(&staleRemovals); err != nil {
		t.Fatal(err)
	}
	if staleRemovals != 0 {
		t.Fatalf("syncyomi_removal still has %d rows with non-canonical prefix 200|", staleRemovals)
	}

	// All syncyomi.state JSON blobs (including Alice's inactive scope and Bob's scope)
	// must have canonical m100|/manga/bar populated, retain m200|/manga/bar for future
	// unfavorite propagation, and have no non-canonical c200|/h200| keys.
	rows, err := f.db.r.QueryContext(ctx, "SELECT user_id, scope, state FROM syncyomi WHERE state IS NOT NULL AND length(state) > 0")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var uid model.UserID
		var sc, data []byte
		if err := rows.Scan(&uid, &sc, &data); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		var idx syncIndex
		if err := json.Unmarshal(data, &idx); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if _, ok := idx["m100|/manga/bar"]; !ok {
			rows.Close()
			t.Fatalf("syncyomi.state for user=%d scope=%q missing canonical key m100|/manga/bar: %+v", uid, sc, idx)
		}
		if _, ok := idx["m200|/manga/bar"]; !ok {
			rows.Close()
			t.Fatalf("syncyomi.state for user=%d scope=%q dropped old manga key m200|/manga/bar: %+v", uid, sc, idx)
		}
		for k := range idx {
			if strings.HasPrefix(k, "c200|") {
				rows.Close()
				t.Fatalf("syncyomi.state for user=%d scope=%q still contains non-canonical key %q", uid, sc, k)
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()

	// Round 2 PrepareSync for Alice must NOT emit Favorite=false for old alias 200|/manga/bar.
	r2, err := f.db.PrepareSync(ctx, f.alice, aliceActive)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range r2.Request.Backup.Manga {
		if m.Source == 200 && !m.Favorite {
			t.Fatalf("Round 2 PrepareSync emitted stale Favorite=false for old alias 200: %+v", r2.Request.Backup.Manga)
		}
	}

	// Even if remote echoes a stale deletion or Favorite=false for 200|/manga/bar alongside live 100|/manga/bar,
	// CommitSync must keep /manga/bar in Alice's library.
	reply := &mihon.SyncBackup{
		Backup: mihon.Backup{
			Manga: []mihon.Manga{
				{Source: 100, URL: "/manga/bar", Title: "Bar Plugin", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 1, 100, "")},
				{Source: 200, URL: "/manga/bar", Title: "Bar Foreign", Favorite: false, Unknown: mihon.SetSyncVersion(nil, "manga", 5, 500, "")},
			},
		},
		Deletions: []mihon.Deletion{{Kind: "manga", Key: "200|/manga/bar", At: 500}},
	}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 2, Backup: reply}); err != nil {
		t.Fatalf("Round 2 CommitSync failed: %v", err)
	}
	lib, err := f.db.LibraryItems(ctx, f.alice)
	if err != nil || !containsManga(lib, pluginManga[0].ID) {
		t.Fatalf("live favorite was silently removed from library: lib=%v err=%v", lib, err)
	}
}

func TestSyncRemapSourceReverseCanonicalSwitchAndIdempotent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	scope := []byte("fiction-reverse")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	// Plugin initially owns larger MihonID=200.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-rev", Version: "1.0.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{200},
	}}); err != nil {
		t.Fatal(err)
	}
	pluginSource, err := f.db.ResolveMihonSource(ctx, 200, "")
	if err != nil {
		t.Fatal(err)
	}
	pluginManga, err := f.db.AddBrowsedManga(ctx, pluginSource, []model.MangaInfo{
		{URL: "/manga/live", Title: "Live"},
		{URL: "/manga/unfav", Title: "Unfav"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range pluginManga {
		if err := f.db.AddToLibrary(ctx, f.alice, m.ID); err != nil {
			t.Fatal(err)
		}
	}

	// Foreign source owns SMALLER MihonID=100.
	foreignSource, err := f.db.ResolveMihonSource(ctx, 100, "Foreign Smaller")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.AddBrowsedManga(ctx, foreignSource, []model.MangaInfo{{URL: "/manga/live", Title: "Live Foreign"}}); err != nil {
		t.Fatal(err)
	}

	// Round 1 sync records 200|/manga/live and 200|/manga/unfav in syncyomi.state.
	r1, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Unfavorite /manga/unfav under 200 -> legitimate tombstone 200|/manga/unfav.
	if err := f.db.RemoveFromLibrary(ctx, f.alice, pluginManga[1].ID); err != nil {
		t.Fatal(err)
	}
	// Seed a duplicate older tombstone on 100|/manga/unfav to verify dedup keeps max(at),
	// plus a conflicting Deleted=true stamp on 100|/manga/live to verify non-Deleted wins.
	if _, err := f.db.w.ExecContext(ctx, "INSERT INTO syncyomi_removal(user_id, scope, kind, key, at) VALUES(?, ?, 'manga', '100|/manga/unfav', 10)", f.alice, scope); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, "UPDATE syncyomi_removal SET at = 999 WHERE user_id=? AND scope=? AND key='200|/manga/unfav'", f.alice, scope); err != nil {
		t.Fatal(err)
	}
	var seedState []byte
	if err := f.db.r.QueryRowContext(ctx, "SELECT state FROM syncyomi WHERE user_id=? AND scope=?", f.alice, scope).Scan(&seedState); err != nil {
		t.Fatal(err)
	}
	var seedIdx syncIndex
	if err := json.Unmarshal(seedState, &seedIdx); err != nil {
		t.Fatal(err)
	}
	seedIdx["m100|/manga/live"] = syncStamp{Value: "false []", Version: 99, Modified: 999, Deleted: true}
	seedState, err = json.Marshal(seedIdx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, "UPDATE syncyomi SET state=? WHERE user_id=? AND scope=?", seedState, f.alice, scope); err != nil {
		t.Fatal(err)
	}

	// Plugin upgrade claims smaller MihonID=100 alongside 200: canonical min(mihon_id) flips 200 -> 100.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-rev", Version: "1.1.0"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100, 200},
	}}); err != nil {
		t.Fatal(err)
	}

	// Verify syncyomi_removal retains 200|/manga/unfav (at=999) and updates 100|/manga/unfav to max(at)=999.
	removalMap := map[string]int64{}
	rRows, err := f.db.r.QueryContext(ctx, "SELECT key, at FROM syncyomi_removal WHERE user_id=? AND scope=? ORDER BY id", f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	for rRows.Next() {
		var k string
		var at int64
		if err := rRows.Scan(&k, &at); err != nil {
			rRows.Close()
			t.Fatal(err)
		}
		if _, dup := removalMap[k]; dup {
			rRows.Close()
			t.Fatalf("syncyomi_removal contains duplicate key %q", k)
		}
		removalMap[k] = at
	}
	rRows.Close()
	if len(removalMap) != 2 || removalMap["100|/manga/unfav"] != 999 || removalMap["200|/manga/unfav"] != 999 {
		t.Fatalf("syncyomi_removal = %v, want 100|/manga/unfav=999 and 200|/manga/unfav=999", removalMap)
	}

	// Verify syncyomi.state populated 100| keys (preferring non-Deleted over Deleted=true)
	// while retaining old manga key m200|/manga/live for future unfavorite propagation.
	var stateBefore []byte
	if err := f.db.r.QueryRowContext(ctx, "SELECT state FROM syncyomi WHERE user_id=? AND scope=?", f.alice, scope).Scan(&stateBefore); err != nil {
		t.Fatal(err)
	}
	var idx syncIndex
	if err := json.Unmarshal(stateBefore, &idx); err != nil {
		t.Fatal(err)
	}
	if st, ok := idx["m100|/manga/live"]; !ok || st.Deleted {
		t.Fatalf("syncyomi.state m100|/manga/live = (%+v, %v), want present and Deleted=false", st, ok)
	}
	if _, ok := idx["m200|/manga/live"]; !ok {
		t.Fatalf("syncyomi.state dropped old m200|/manga/live: %+v", idx)
	}

	// Re-running InstallPlugin with the same aliases must be strictly idempotent.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "fiction-rev", Version: "1.1.1"}, []PluginSource{{
		Key:      "fiction-site",
		Name:     "Fiction Site",
		MihonIDs: []int64{100, 200},
	}}); err != nil {
		t.Fatalf("idempotent InstallPlugin: %v", err)
	}
	var stateAfter []byte
	if err := f.db.r.QueryRowContext(ctx, "SELECT state FROM syncyomi WHERE user_id=? AND scope=?", f.alice, scope).Scan(&stateAfter); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stateBefore, stateAfter) {
		t.Fatalf("InstallPlugin not idempotent:\nbefore=%s\nafter=%s", stateBefore, stateAfter)
	}
}

func TestSyncInstallPluginImportAliasSmallerIDPreservesCanonicalUnfavorite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	scope := []byte("import-alias-unfav")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	// Plugin v1 declares MihonID=200; favorite /comic/x and sync.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-alias-unfav", Version: "1.0.0"}, []PluginSource{{
		Key:      "site-x",
		Name:     "Site X",
		MihonIDs: []int64{200},
	}}); err != nil {
		t.Fatal(err)
	}
	src200, err := f.db.ResolveMihonSource(ctx, 200, "")
	if err != nil {
		t.Fatal(err)
	}
	manga, err := f.db.AddBrowsedManga(ctx, src200, []model.MangaInfo{{URL: "/comic/x", Title: "Comic X"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, manga[0].ID); err != nil {
		t.Fatal(err)
	}
	r1, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Existing foreign source with smaller MihonID=100.
	if _, err := f.db.ResolveMihonSource(ctx, 100, "Foreign 100"); err != nil {
		t.Fatal(err)
	}

	// Unfavorite /comic/x before plugin upgrade, without syncing yet.
	if err := f.db.RemoveFromLibrary(ctx, f.alice, manga[0].ID); err != nil {
		t.Fatal(err)
	}

	// Plugin v2 adds import alias 100 (smaller than canonical 200) with comic-uuid-path.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-alias-unfav", Version: "2.0.0"}, []PluginSource{{
		Key:      "site-x",
		Name:     "Site X",
		MihonIDs: []int64{200},
		MihonImportAliases: []MihonImportAlias{{
			ID:             100,
			ChapterURLRule: chapteralias.ComicUUIDPath,
		}},
	}}); err != nil {
		t.Fatal(err)
	}

	// Next PrepareSync must emit unfavorite for canonical 200|/comic/x, NOT alias 100|/comic/x.
	r2, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	var saw200Unfav, saw100 bool
	for _, m := range r2.Request.Backup.Manga {
		if m.URL != "/comic/x" {
			continue
		}
		if m.Source == 200 && !m.Favorite {
			saw200Unfav = true
		}
		if m.Source == 100 {
			saw100 = true
		}
	}
	if !saw200Unfav || saw100 {
		t.Fatalf("Round 2 PrepareSync emitted manga=%+v; want 200|/comic/x Favorite=false and no 100|/comic/x", r2.Request.Backup.Manga)
	}
}

func TestSyncInstallPluginImportAliasSmallerIDPreservesChapterVersion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	scope := []byte("import-alias-chver")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	// Plugin v1 declares MihonID=200; favorite /comic/x with one read chapter and sync.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-alias-chver", Version: "1.0.0"}, []PluginSource{{
		Key:      "site-x",
		Name:     "Site X",
		MihonIDs: []int64{200},
	}}); err != nil {
		t.Fatal(err)
	}
	src200, err := f.db.ResolveMihonSource(ctx, 200, "")
	if err != nil {
		t.Fatal(err)
	}
	manga, err := f.db.AddBrowsedManga(ctx, src200, []model.MangaInfo{{URL: "/comic/x", Title: "Comic X"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, manga[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncChaptersByURL(ctx, manga[0].ID, []model.ChapterInfo{{URL: "/comic/x/ch1", Name: "Ch 1", Number: 1}}); err != nil {
		t.Fatal(err)
	}
	chs, err := f.db.Chapters(ctx, manga[0].ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("Chapters = %+v, %v", chs, err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{chs[0].ID}, StatePatch{Read: ptr(true)}); err != nil {
		t.Fatal(err)
	}

	// Round 1: server responds with chapter at version 5.
	r1, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	reply1 := &mihon.SyncBackup{
		Backup: mihon.Backup{
			Manga: []mihon.Manga{{
				Source:   200,
				URL:      "/comic/x",
				Title:    "Comic X",
				Favorite: true,
				Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 100, ""),
				Chapters: []mihon.Chapter{{
					URL:     "/comic/x/ch1",
					Read:    true,
					Unknown: mihon.SetSyncVersion(nil, "chapter", 5, 500, ""),
				}},
			}},
		},
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: reply1}); err != nil {
		t.Fatal(err)
	}

	// Existing foreign source with smaller MihonID=100.
	if _, err := f.db.ResolveMihonSource(ctx, 100, "Foreign 100"); err != nil {
		t.Fatal(err)
	}

	// Before upgrade, mark chapter unread locally.
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{chs[0].ID}, StatePatch{Read: ptr(false)}); err != nil {
		t.Fatal(err)
	}

	// Plugin v2 adds import alias 100 (smaller than canonical 200) with comic-uuid-path.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-alias-chver", Version: "2.0.0"}, []PluginSource{{
		Key:      "site-x",
		Name:     "Site X",
		MihonIDs: []int64{200},
		MihonImportAliases: []MihonImportAlias{{
			ID:             100,
			ChapterURLRule: chapteralias.ComicUUIDPath,
		}},
	}}); err != nil {
		t.Fatal(err)
	}

	// Next PrepareSync must emit chapter /comic/x/ch1 under 200 with Read=false and version 6.
	r2, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	var gotVer int64
	var gotRead bool
	var found bool
	for _, m := range r2.Request.Backup.Manga {
		if m.Source != 200 || m.URL != "/comic/x" {
			continue
		}
		for _, c := range m.Chapters {
			if c.URL == "/comic/x/ch1" {
				gotVer, _, _ = mihon.SyncVersion(c.Unknown, "chapter")
				gotRead = c.Read
				found = true
			}
		}
	}
	if !found || gotRead || gotVer != 6 {
		t.Fatalf("Round 2 PrepareSync chapter = (found=%v read=%v ver=%d), want found=true read=false ver=6; manga=%+v",
			found, gotRead, gotVer, r2.Request.Backup.Manga)
	}
}

func TestSyncRemapSourceDeletedCanonicalReemitsSurvivingAliasAndHigherAliasVersion(t *testing.T) {
	t.Parallel()

	t.Run("DeletedCanonicalReemitsSurvivingAliasAtNextVersion", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newFixture(t)
		scope := []byte("deleted-canon-surviving-alias")
		if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
			t.Fatal(err)
		}

		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-del-canon", Version: "1.0.0"}, []PluginSource{{
			Key:      "site-m",
			Name:     "Site M",
			MihonIDs: []int64{100},
		}}); err != nil {
			t.Fatal(err)
		}
		src100, err := f.db.ResolveMihonSource(ctx, 100, "")
		if err != nil {
			t.Fatal(err)
		}
		m100, err := f.db.AddBrowsedManga(ctx, src100, []model.MangaInfo{{URL: "/m/x", Title: "X 100"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, m100[0].ID); err != nil {
			t.Fatal(err)
		}

		src200, err := f.db.ResolveMihonSource(ctx, 200, "Foreign 200")
		if err != nil {
			t.Fatal(err)
		}
		m200, err := f.db.AddBrowsedManga(ctx, src200, []model.MangaInfo{{URL: "/m/x", Title: "X 200"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, m200[0].ID); err != nil {
			t.Fatal(err)
		}

		// Round 1: sync both 100|/m/x (version 5) and 200|/m/x (version 1) as Favorite=true.
		r1, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		reply1 := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{
					{Source: 100, URL: "/m/x", Title: "X 100", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 5, 500, "")},
					{Source: 200, URL: "/m/x", Title: "X 200", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 1, 100, "")},
				},
			},
		}
		if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: reply1}); err != nil {
			t.Fatal(err)
		}

		// Round 2: remote deletes 100|/m/x (leaving it Deleted=true at version 5), while 200|/m/x stays favorited at version 1.
		r2, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		reply2 := &mihon.SyncBackup{
			Deletions: []mihon.Deletion{{Kind: "manga", Key: "100|/m/x", At: 600}},
		}
		if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 2, Backup: reply2}); err != nil {
			t.Fatal(err)
		}

		// Plugin v2 claims 200 alongside 100.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-del-canon", Version: "2.0.0"}, []PluginSource{{
			Key:      "site-m",
			Name:     "Site M",
			MihonIDs: []int64{100, 200},
		}}); err != nil {
			t.Fatal(err)
		}

		// Next PrepareSync must emit 100|/m/x as Favorite=true with version 6.
		r3, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		var found, fav bool
		var ver int64
		for _, m := range r3.Request.Backup.Manga {
			if m.Source == 100 && m.URL == "/m/x" {
				found = true
				fav = m.Favorite
				ver, _, _ = mihon.SyncVersion(m.Unknown, "manga")
			}
		}
		if !found || !fav || ver != 6 {
			t.Fatalf("Round 3 PrepareSync 100|/m/x = (found=%v fav=%v ver=%d), want found=true fav=true ver=6; manga=%+v",
				found, fav, ver, r3.Request.Backup.Manga)
		}
	})

	t.Run("HigherVersionAliasOverridesCanonicalAndReemits", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newFixture(t)
		scope := []byte("higher-alias-ver")
		if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
			t.Fatal(err)
		}

		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-high-alias", Version: "1.0.0"}, []PluginSource{{
			Key:      "site-m",
			Name:     "Site M",
			MihonIDs: []int64{100},
		}}); err != nil {
			t.Fatal(err)
		}
		src100, err := f.db.ResolveMihonSource(ctx, 100, "")
		if err != nil {
			t.Fatal(err)
		}
		m100, err := f.db.AddBrowsedManga(ctx, src100, []model.MangaInfo{{URL: "/m/y", Title: "Y 100"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, m100[0].ID); err != nil {
			t.Fatal(err)
		}

		src200, err := f.db.ResolveMihonSource(ctx, 200, "Foreign 200")
		if err != nil {
			t.Fatal(err)
		}
		m200, err := f.db.AddBrowsedManga(ctx, src200, []model.MangaInfo{{URL: "/m/y", Title: "Y 200"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, m200[0].ID); err != nil {
			t.Fatal(err)
		}

		// Round 1: canonical 100|/m/y is at version 1, alias 200|/m/y is at version 5 (both Favorite=true).
		r1, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		reply1 := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{
					{Source: 100, URL: "/m/y", Title: "Y 100", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 1, 100, "")},
					{Source: 200, URL: "/m/y", Title: "Y 200", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 5, 500, "")},
				},
			},
		}
		if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: reply1}); err != nil {
			t.Fatal(err)
		}

		// Plugin v2 claims 200 alongside 100.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-high-alias", Version: "2.0.0"}, []PluginSource{{
			Key:      "site-m",
			Name:     "Site M",
			MihonIDs: []int64{100, 200},
		}}); err != nil {
			t.Fatal(err)
		}

		// Next PrepareSync must re-emit 100|/m/y at version 6 so the remote receives the higher version.
		r2, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		var found, fav bool
		var ver int64
		for _, m := range r2.Request.Backup.Manga {
			if m.Source == 100 && m.URL == "/m/y" {
				found = true
				fav = m.Favorite
				ver, _, _ = mihon.SyncVersion(m.Unknown, "manga")
			}
		}
		if !found || !fav || ver != 6 {
			t.Fatalf("Round 2 PrepareSync 100|/m/y = (found=%v fav=%v ver=%d), want found=true fav=true ver=6; manga=%+v",
				found, fav, ver, r2.Request.Backup.Manga)
		}
	})
}

func TestSyncCommitPreservesNormalizedStateAfterInFlightPluginUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	scope := []byte("scope-inflight-norm")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-inflight", Version: "1.0.0"}, []PluginSource{{
		Key:      "site-inflight",
		Name:     "Site Inflight",
		MihonIDs: []int64{100},
	}}); err != nil {
		t.Fatal(err)
	}
	foreignSrc, err := f.db.ResolveMihonSource(ctx, 200, "Foreign 200")
	if err != nil {
		t.Fatal(err)
	}
	foreignManga, err := f.db.AddBrowsedManga(ctx, foreignSrc, []model.MangaInfo{{URL: "/comic/inflight", Title: "Inflight"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, foreignManga[0].ID); err != nil {
		t.Fatal(err)
	}

	// Round 1 establishes baseline under 200|/comic/inflight.
	r1, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Round 2 starts while 200|/comic/inflight is still non-canonical.
	r2, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}

	// While r2 is in flight, plugin v2 claims 200 under 100 and normalizes syncyomi.state.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-inflight", Version: "2.0.0"}, []PluginSource{{
		Key:      "site-inflight",
		Name:     "Site Inflight",
		MihonIDs: []int64{100, 200},
	}}); err != nil {
		t.Fatal(err)
	}

	// CommitSync must reject the stale in-flight round with ErrSyncConflict and
	// preserve normalized syncyomi.state, cursor=1, pending=1, active=1.
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 2, Backup: &mihon.SyncBackup{}}); !errors.Is(err, ErrSyncConflict) {
		t.Fatalf("in-flight CommitSync = %v, want ErrSyncConflict", err)
	}

	var rawState []byte
	var cursor int64
	var pending, active int
	if err := f.db.r.QueryRowContext(ctx, `SELECT state, cursor, pending, active FROM syncyomi WHERE user_id = ? AND scope = ?`, f.alice, scope).Scan(&rawState, &cursor, &pending, &active); err != nil {
		t.Fatal(err)
	}
	if cursor != 1 || pending != 1 || active != 1 {
		t.Fatalf("after conflict rollback: cursor=%d pending=%d active=%d; want 1,1,1", cursor, pending, active)
	}
	var idx syncIndex
	if err := json.Unmarshal(rawState, &idx); err != nil {
		t.Fatal(err)
	}
	for k := range idx {
		if strings.HasPrefix(k, "c200|") {
			t.Fatalf("CommitSync resurrected non-canonical key %q in syncyomi.state: %+v", k, idx)
		}
	}
	if _, ok := idx["m100|/comic/inflight"]; !ok {
		t.Fatalf("syncyomi.state missing normalized key m100|/comic/inflight: %+v", idx)
	}
	if _, ok := idx["m200|/comic/inflight"]; !ok {
		t.Fatalf("syncyomi.state missing retained old key m200|/comic/inflight: %+v", idx)
	}

	// Round 3 retry must request Full=true, Cursor=0, emit canonical 100|/comic/inflight (and never 200|), and commit cleanly.
	r3, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if !r3.Request.Full || r3.Request.Cursor != 0 {
		t.Fatalf("Round 3 PrepareSync Full=%v Cursor=%d; want true, 0", r3.Request.Full, r3.Request.Cursor)
	}
	var foundCanon, foundOld bool
	for _, m := range r3.Request.Backup.Manga {
		if m.Source == 100 && m.URL == "/comic/inflight" && m.Favorite {
			foundCanon = true
		}
		if m.Source == 200 {
			foundOld = true
		}
	}
	if !foundCanon || foundOld {
		t.Fatalf("Round 3 PrepareSync manga=%+v; want 100|/comic/inflight Favorite=true and no 200", r3.Request.Backup.Manga)
	}
	if err := f.db.CommitSync(ctx, r3, syncyomi.Response{Cursor: 2, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatalf("Round 3 CommitSync failed: %v", err)
	}
	if err := f.db.r.QueryRowContext(ctx, `SELECT cursor, pending FROM syncyomi WHERE user_id = ? AND scope = ?`, f.alice, scope).Scan(&cursor, &pending); err != nil {
		t.Fatal(err)
	}
	if cursor != 2 || pending != 0 {
		t.Fatalf("after Round 3 commit: cursor=%d pending=%d; want 2, 0", cursor, pending)
	}
}

func TestSyncRemapSourceUnfavoriteEmitsOldAlias(t *testing.T) {
	t.Parallel()

	type claimCase struct {
		name           string
		hadLocalCanon  bool
		unfavBeforeUpg bool
	}
	cases := []claimCase{
		{name: "AfterClaimWithoutLocalCanonical", hadLocalCanon: false, unfavBeforeUpg: false},
		{name: "AfterClaimWithLocalCanonical", hadLocalCanon: true, unfavBeforeUpg: false},
		{name: "BeforeClaimWithoutLocalCanonical", hadLocalCanon: false, unfavBeforeUpg: true},
		{name: "BeforeClaimWithLocalCanonical", hadLocalCanon: true, unfavBeforeUpg: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newFixture(t)
			scope := []byte("unfav-old-alias-" + tc.name)
			if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
				t.Fatal(err)
			}

			// Plugin v1 declares MihonID=100.
			if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-unfav-old", Version: "1.0.0"}, []PluginSource{{
				Key:      "site-m",
				Name:     "Site M",
				MihonIDs: []int64{100},
			}}); err != nil {
				t.Fatal(err)
			}

			var m100ID model.MangaID
			if tc.hadLocalCanon {
				src100, err := f.db.ResolveMihonSource(ctx, 100, "")
				if err != nil {
					t.Fatal(err)
				}
				ms, err := f.db.AddBrowsedManga(ctx, src100, []model.MangaInfo{{URL: "/m/x", Title: "X 100"}})
				if err != nil {
					t.Fatal(err)
				}
				m100ID = ms[0].ID
				if err := f.db.AddToLibrary(ctx, f.alice, m100ID); err != nil {
					t.Fatal(err)
				}
			}

			// Foreign source 200 has /m/x favorited and synced at remote version 5.
			src200, err := f.db.ResolveMihonSource(ctx, 200, "Foreign 200")
			if err != nil {
				t.Fatal(err)
			}
			ms200, err := f.db.AddBrowsedManga(ctx, src200, []model.MangaInfo{{URL: "/m/x", Title: "X 200"}})
			if err != nil {
				t.Fatal(err)
			}
			m200ID := ms200[0].ID
			if err := f.db.AddToLibrary(ctx, f.alice, m200ID); err != nil {
				t.Fatal(err)
			}

			r1, err := f.db.PrepareSync(ctx, f.alice, scope)
			if err != nil {
				t.Fatal(err)
			}
			reply1 := &mihon.SyncBackup{
				Backup: mihon.Backup{
					Manga: []mihon.Manga{
						{Source: 200, URL: "/m/x", Title: "X 200", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 5, 500, "")},
					},
				},
			}
			if tc.hadLocalCanon {
				reply1.Manga = append(reply1.Manga, mihon.Manga{
					Source: 100, URL: "/m/x", Title: "X 100", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 1, 100, ""),
				})
			}
			if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: reply1}); err != nil {
				t.Fatal(err)
			}

			if tc.unfavBeforeUpg {
				if err := f.db.RemoveFromLibrary(ctx, f.alice, m200ID); err != nil {
					t.Fatal(err)
				}
				if tc.hadLocalCanon {
					if err := f.db.RemoveFromLibrary(ctx, f.alice, m100ID); err != nil {
						t.Fatal(err)
					}
				}
			}

			// Plugin v2 claims {100, 200}.
			if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-unfav-old", Version: "2.0.0"}, []PluginSource{{
				Key:      "site-m",
				Name:     "Site M",
				MihonIDs: []int64{100, 200},
			}}); err != nil {
				t.Fatal(err)
			}

			if !tc.unfavBeforeUpg {
				// After claim, /m/x lives under the plugin source; unfavorite it.
				lib, err := f.db.LibraryItems(ctx, f.alice)
				if err != nil {
					t.Fatal(err)
				}
				var targetID model.MangaID
				for _, item := range lib {
					if item.MangaSummary.Manga.URL == "/m/x" {
						targetID = item.MangaID
						break
					}
				}
				if targetID == 0 {
					t.Fatalf("LibraryItems after claim missing /m/x: %+v", lib)
				}
				if err := f.db.RemoveFromLibrary(ctx, f.alice, targetID); err != nil {
					t.Fatal(err)
				}
			}

			// Next PrepareSync must emit Favorite=false for BOTH 100|/m/x and 200|/m/x at version 6.
			r2, err := f.db.PrepareSync(ctx, f.alice, scope)
			if err != nil {
				t.Fatal(err)
			}
			got := map[int64]struct {
				fav bool
				ver int64
			}{}
			for _, m := range r2.Request.Backup.Manga {
				if m.URL != "/m/x" {
					continue
				}
				v, _, _ := mihon.SyncVersion(m.Unknown, "manga")
				got[m.Source] = struct {
					fav bool
					ver int64
				}{fav: m.Favorite, ver: v}
			}
			for _, id := range []int64{100, 200} {
				entry, ok := got[id]
				if !ok || entry.fav || entry.ver != 6 {
					t.Fatalf("Round 2 PrepareSync %d|/m/x = (ok=%v fav=%v ver=%d), want ok=true fav=false ver=6; all=%+v",
						id, ok, entry.fav, entry.ver, r2.Request.Backup.Manga)
				}
			}
		})
	}

	t.Run("BeforeDroppedOldCanonicalID", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newFixture(t)
		scope := []byte("unfav-dropped-old-id")
		if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
			t.Fatal(err)
		}

		// Plugin v1 declares MihonID=200; favorite /m/x and sync at version 5.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-unfav-drop", Version: "1.0.0"}, []PluginSource{{
			Key:      "site-m",
			Name:     "Site M",
			MihonIDs: []int64{200},
		}}); err != nil {
			t.Fatal(err)
		}
		src200, err := f.db.ResolveMihonSource(ctx, 200, "")
		if err != nil {
			t.Fatal(err)
		}
		ms, err := f.db.AddBrowsedManga(ctx, src200, []model.MangaInfo{{URL: "/m/x", Title: "X 200"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, ms[0].ID); err != nil {
			t.Fatal(err)
		}

		r1, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		reply1 := &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{
					{Source: 200, URL: "/m/x", Title: "X 200", Favorite: true, Unknown: mihon.SetSyncVersion(nil, "manga", 5, 500, "")},
				},
			},
		}
		if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: reply1}); err != nil {
			t.Fatal(err)
		}

		// Unfavorite /m/x before plugin upgrade (unsynced).
		if err := f.db.RemoveFromLibrary(ctx, f.alice, ms[0].ID); err != nil {
			t.Fatal(err)
		}

		// Plugin v2 switches MihonIDs to {300}, dropping 200.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-unfav-drop", Version: "2.0.0"}, []PluginSource{{
			Key:      "site-m",
			Name:     "Site M",
			MihonIDs: []int64{300},
		}}); err != nil {
			t.Fatal(err)
		}

		// Next PrepareSync must still emit Favorite=false for dropped 200|/m/x (and 300|/m/x) at version 6.
		r2, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		got := map[int64]struct {
			fav bool
			ver int64
		}{}
		for _, m := range r2.Request.Backup.Manga {
			if m.URL != "/m/x" {
				continue
			}
			v, _, _ := mihon.SyncVersion(m.Unknown, "manga")
			got[m.Source] = struct {
				fav bool
				ver int64
			}{fav: m.Favorite, ver: v}
		}
		for _, id := range []int64{200, 300} {
			entry, ok := got[id]
			if !ok || entry.fav || entry.ver != 6 {
				t.Fatalf("Round 2 PrepareSync %d|/m/x = (ok=%v fav=%v ver=%d), want ok=true fav=false ver=6; all=%+v",
					id, ok, entry.fav, entry.ver, r2.Request.Backup.Manga)
			}
		}
	})
}

func TestSyncRemapSourceClearHistoryEmitsOldAlias(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		clearBeforeUpg bool
	}{
		{name: "AfterClaim", clearBeforeUpg: false},
		{name: "BeforeClaim", clearBeforeUpg: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newFixture(t)
			scope := []byte("clear-history-old-alias-" + tc.name)
			if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
				t.Fatal(err)
			}

			// Plugin v1 declares MihonID=100.
			if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-hist-old", Version: "1.0.0"}, []PluginSource{{
				Key:      "site-h",
				Name:     "Site H",
				MihonIDs: []int64{100},
			}}); err != nil {
				t.Fatal(err)
			}

			// Round 1: remote sends 200|/m/x with chapter /c/1 and reading history.
			r1, err := f.db.PrepareSync(ctx, f.alice, scope)
			if err != nil {
				t.Fatal(err)
			}
			readAt := time.Unix(1700010000, 0).UnixMilli()
			reply1 := &mihon.SyncBackup{
				Backup: mihon.Backup{
					Manga: []mihon.Manga{{
						Source:   200,
						URL:      "/m/x",
						Title:    "X 200",
						Favorite: true,
						Chapters: []mihon.Chapter{{URL: "/c/1", Name: "Ch 1", Read: true}},
						History:  []mihon.History{{URL: "/c/1", LastRead: readAt}},
						Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 100, ""),
					}},
				},
			}
			if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: reply1}); err != nil {
				t.Fatal(err)
			}

			if tc.clearBeforeUpg {
				if _, err := f.db.ClearHistory(ctx, f.alice, HistoryClear{All: true}); err != nil {
					t.Fatal(err)
				}
			}

			// Plugin v2 claims {100, 200}.
			if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-hist-old", Version: "2.0.0"}, []PluginSource{{
				Key:      "site-h",
				Name:     "Site H",
				MihonIDs: []int64{100, 200},
			}}); err != nil {
				t.Fatal(err)
			}

			if !tc.clearBeforeUpg {
				if _, err := f.db.ClearHistory(ctx, f.alice, HistoryClear{All: true}); err != nil {
					t.Fatal(err)
				}
			}

			// Next PrepareSync must emit history deletions for BOTH 100|/m/x\x1f/c/1 and 200|/m/x\x1f/c/1.
			r2, err := f.db.PrepareSync(ctx, f.alice, scope)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for _, d := range r2.Request.Deletions {
				if d.Kind == "history" {
					got[d.Key] = true
				}
			}
			for _, wantKey := range []string{"100|/m/x\x1f/c/1", "200|/m/x\x1f/c/1"} {
				if !got[wantKey] {
					t.Fatalf("Round 2 PrepareSync missing history deletion %q; got=%+v", wantKey, r2.Request.Deletions)
				}
			}
		})
	}
}

func TestSyncInstallPluginSinglePassMultiSourceNoOpRepeat(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	scope := []byte("single-pass-multi-source")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	const numSources = 20
	v1Sources := make([]PluginSource, 0, numSources)
	v2Sources := make([]PluginSource, 0, numSources)
	for i := range numSources {
		canon := int64(1000 + i*10)
		alias := canon + 1
		v1Sources = append(v1Sources, PluginSource{
			Key:      fmt.Sprintf("site-%02d", i),
			Name:     fmt.Sprintf("Site %02d", i),
			MihonIDs: []int64{canon},
		})
		v2Sources = append(v2Sources, PluginSource{
			Key:      fmt.Sprintf("site-%02d", i),
			Name:     fmt.Sprintf("Site %02d", i),
			MihonIDs: []int64{canon, alias},
		})
	}
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-multi", Version: "1.0.0"}, v1Sources); err != nil {
		t.Fatal(err)
	}

	// Seed syncyomi.state with entries across multiple non-canonical aliases plus unrelated keys.
	seedIdx := syncIndex{}
	for i := range numSources {
		alias := int64(1000 + i*10 + 1)
		seedIdx[fmt.Sprintf("m%d|/m/a", alias)] = syncStamp{Value: "true []", Version: 2, Modified: 200}
		seedIdx[fmt.Sprintf("h%d|/m/a\x1f/c/1", alias)] = syncStamp{Value: "1700000000000", Version: 1, Modified: 100}
		seedIdx[fmt.Sprintf("c%d|/m/a\x1f/c/1", alias)] = syncStamp{Value: "true false 0", Version: 3, Modified: 300}
	}
	seedRaw, err := json.Marshal(seedIdx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.w.ExecContext(ctx, `UPDATE syncyomi SET state = ? WHERE user_id = ? AND scope = ?`, seedRaw, f.alice, scope); err != nil {
		t.Fatal(err)
	}

	// Track actual UPDATE statements on syncyomi.state using a temp audit table + trigger.
	if _, err := f.db.w.ExecContext(ctx, `
		CREATE TABLE test_syncyomi_updates (n INTEGER NOT NULL);
		CREATE TRIGGER test_syncyomi_state_upd AFTER UPDATE OF state ON syncyomi BEGIN
			INSERT INTO test_syncyomi_updates(n) VALUES (1);
		END;
	`); err != nil {
		t.Fatal(err)
	}

	// Upgrade v1 -> v2 must normalize all 20 sources in a SINGLE state UPDATE.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-multi", Version: "2.0.0"}, v2Sources); err != nil {
		t.Fatal(err)
	}
	var updatesAfterUpgrade int
	if err := f.db.r.QueryRowContext(ctx, `SELECT COUNT(*) FROM test_syncyomi_updates`).Scan(&updatesAfterUpgrade); err != nil {
		t.Fatal(err)
	}
	if updatesAfterUpgrade != 1 {
		t.Fatalf("v1->v2 upgrade wrote syncyomi.state %d times, want 1", updatesAfterUpgrade)
	}

	// Verify all 20 sources were normalized properly.
	var stateAfterUpgrade []byte
	if err := f.db.r.QueryRowContext(ctx, `SELECT state FROM syncyomi WHERE user_id = ? AND scope = ?`, f.alice, scope).Scan(&stateAfterUpgrade); err != nil {
		t.Fatal(err)
	}
	var idx syncIndex
	if err := json.Unmarshal(stateAfterUpgrade, &idx); err != nil {
		t.Fatal(err)
	}
	for i := range numSources {
		canon := int64(1000 + i*10)
		alias := canon + 1
		for _, k := range []string{
			fmt.Sprintf("m%d|/m/a", canon),
			fmt.Sprintf("m%d|/m/a", alias),
			fmt.Sprintf("h%d|/m/a\x1f/c/1", canon),
			fmt.Sprintf("h%d|/m/a\x1f/c/1", alias),
			fmt.Sprintf("c%d|/m/a\x1f/c/1", canon),
		} {
			if _, ok := idx[k]; !ok {
				t.Fatalf("missing expected key %q after single-pass upgrade", k)
			}
		}
		if _, leaked := idx[fmt.Sprintf("c%d|/m/a\x1f/c/1", alias)]; leaked {
			t.Fatalf("old chapter key c%d|/m/a\\x1f/c/1 was not removed", alias)
		}
	}

	// Re-installing the exact same v2 manifest must NOT write back syncyomi.state at all.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-multi", Version: "2.0.1"}, v2Sources); err != nil {
		t.Fatal(err)
	}
	var updatesAfterRepeat int
	if err := f.db.r.QueryRowContext(ctx, `SELECT COUNT(*) FROM test_syncyomi_updates`).Scan(&updatesAfterRepeat); err != nil {
		t.Fatal(err)
	}
	if updatesAfterRepeat != 1 {
		t.Fatalf("repeat no-op InstallPlugin wrote syncyomi.state %d additional times, want 0", updatesAfterRepeat-1)
	}
}

func TestSyncInflightNormalizeReturnsConflictAndRecovers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	scope := []byte("scope-inflight-norm-remote")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-inflight-remote", Version: "1.0.0"}, []PluginSource{{
		Key:      "site-inflight-remote",
		Name:     "Site Inflight Remote",
		MihonIDs: []int64{100},
	}}); err != nil {
		t.Fatal(err)
	}
	foreignSrc, err := f.db.ResolveMihonSource(ctx, 200, "Foreign 200")
	if err != nil {
		t.Fatal(err)
	}
	foreignManga, err := f.db.AddBrowsedManga(ctx, foreignSrc, []model.MangaInfo{{URL: "/comic/progress", Title: "Progress"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, foreignManga[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncChapters(ctx, foreignManga[0].ID, []model.ChapterInfo{
		{URL: "/ch/1", Name: "Chapter 1", Number: 1},
	}); err != nil {
		t.Fatal(err)
	}
	chs, err := f.db.Chapters(ctx, foreignManga[0].ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("Chapters = %v, %v", chs, err)
	}
	// Touch chapter state so Round 1 establishes a Version=1 baseline under 200|.
	unread, unbookmarked, page0 := false, false, 0
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{chs[0].ID}, StatePatch{
		Read:       &unread,
		Bookmarked: &unbookmarked,
		LastPage:   &page0,
	}); err != nil {
		t.Fatal(err)
	}

	// Round 1 establishes baseline under 200|/comic/progress (Version=1, Read=false, LastPage=0, Cursor=1).
	r1, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Round 2 starts while 200| is still non-canonical.
	r2, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}

	// While r2 is in flight, plugin v2 claims 200 under 100 and normalizes syncyomi.state.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-inflight-remote", Version: "2.0.0"}, []PluginSource{{
		Key:      "site-inflight-remote",
		Name:     "Site Inflight Remote",
		MihonIDs: []int64{100, 200},
	}}); err != nil {
		t.Fatal(err)
	}

	remoteRes := syncyomi.Response{
		Cursor: 2,
		Backup: &mihon.SyncBackup{
			Backup: mihon.Backup{
				Manga: []mihon.Manga{{
					Source:   100,
					URL:      "/comic/progress",
					Title:    "Progress",
					Favorite: true,
					Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 1700000000, ""),
					Chapters: []mihon.Chapter{{
						URL:          "/ch/1",
						Name:         "Chapter 1",
						Read:         true,
						Bookmark:     true,
						LastPageRead: 25,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 1700000100, ""),
					}},
					History: []mihon.History{{
						URL:      "/ch/1",
						LastRead: 1700000100000,
					}},
				}},
			},
		},
	}

	// CommitSync must reject the stale in-flight round with ErrSyncConflict.
	err = f.db.CommitSync(ctx, r2, remoteRes)
	if !errors.Is(err, ErrSyncConflict) {
		t.Fatalf("in-flight CommitSync after normalize = %v, want ErrSyncConflict", err)
	}

	// Verify transaction rollback preserved cursor=1, pending=1, active=1, and normalized state without c200| keys.
	var cursor int64
	var pending, active int
	var rawState []byte
	if err := f.db.r.QueryRowContext(ctx,
		`SELECT cursor, pending, active, state FROM syncyomi WHERE user_id = ? AND scope = ?`,
		f.alice, scope).Scan(&cursor, &pending, &active, &rawState); err != nil {
		t.Fatal(err)
	}
	if cursor != 1 || pending != 1 || active != 1 {
		t.Fatalf("after conflict: cursor=%d pending=%d active=%d, want 1,1,1", cursor, pending, active)
	}
	var idx syncIndex
	if err := json.Unmarshal(rawState, &idx); err != nil {
		t.Fatal(err)
	}
	for k := range idx {
		if strings.HasPrefix(k, "c200|") {
			t.Fatalf("conflict rollback resurrected non-canonical key %q: %+v", k, idx)
		}
	}
	if _, ok := idx["c100|/comic/progress\x1f/ch/1"]; !ok {
		t.Fatalf("normalized canonical chapter key missing after conflict: %+v", idx)
	}

	// Retry Round 3: must request Full=true, Cursor=0 and cleanly persist remote Version=2 progress.
	r3, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if !r3.Request.Full || r3.Request.Cursor != 0 {
		t.Fatalf("retry PrepareSync Full=%v Cursor=%d, want true, 0", r3.Request.Full, r3.Request.Cursor)
	}
	// Verify unmodified remapped manga/chapter were NOT spuriously bumped to Version=2.
	for _, m := range r3.Request.Backup.Manga {
		if m.Source == 100 && m.URL == "/comic/progress" {
			if mv, _, _ := mihon.SyncVersion(m.Unknown, "manga"); mv != 1 {
				t.Fatalf("retry manga version = %d, want 1 (no spurious bump on remap)", mv)
			}
			for _, c := range m.Chapters {
				if c.URL == "/ch/1" {
					if cv, _, _ := mihon.SyncVersion(c.Unknown, "chapter"); cv != 1 {
						t.Fatalf("retry chapter version = %d, want 1 (no spurious bump on remap)", cv)
					}
				}
			}
		}
	}
	if err := f.db.CommitSync(ctx, r3, remoteRes); err != nil {
		t.Fatalf("retry CommitSync failed: %v", err)
	}

	// Verify remote progress was persisted locally.
	states, err := f.db.ChapterStates(ctx, f.alice, foreignManga[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := states[chs[0].ID]
	if !ok || !st.Read || !st.Bookmarked || st.LastPage != 25 || st.LastReadAt.UnixMilli() != 1700000100000 {
		t.Fatalf("local chapter state after retry = %+v (ok=%v), want Read=true Bookmarked=true LastPage=25 LastReadAt=1700000100000", st, ok)
	}

	// Round 4 must NOT emit a rollback (Version=3 with Read=false/LastPage=0).
	r4, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range r4.Request.Backup.Manga {
		for _, c := range m.Chapters {
			v, _, _ := mihon.SyncVersion(c.Unknown, "chapter")
			t.Fatalf("Round 4 unexpectedly re-emitted chapter %+v (version=%d)", c, v)
		}
	}
}

func TestSyncInflightNormalizePreservesConcurrentEditAndDeletionTombstone(t *testing.T) {
	t.Parallel()

	t.Run("real_local_edit_during_retry_is_preserved", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newFixture(t)
		scope := []byte("scope-inflight-norm-edit")
		if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-edit", Version: "1.0.0"}, []PluginSource{{
			Key:      "site-edit",
			Name:     "Site Edit",
			MihonIDs: []int64{100},
		}}); err != nil {
			t.Fatal(err)
		}
		foreignSrc, err := f.db.ResolveMihonSource(ctx, 200, "Foreign 200")
		if err != nil {
			t.Fatal(err)
		}
		manga, err := f.db.AddBrowsedManga(ctx, foreignSrc, []model.MangaInfo{{URL: "/comic/edit", Title: "Edit"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, manga[0].ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.SyncChapters(ctx, manga[0].ID, []model.ChapterInfo{{URL: "/ch/1", Name: "Ch 1", Number: 1}}); err != nil {
			t.Fatal(err)
		}
		chs, err := f.db.Chapters(ctx, manga[0].ID)
		if err != nil || len(chs) != 1 {
			t.Fatalf("Chapters = %v, %v", chs, err)
		}
		page0 := 0
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{chs[0].ID}, StatePatch{LastPage: &page0}); err != nil {
			t.Fatal(err)
		}

		// Round 1 baseline under 200|.
		r1, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
			t.Fatal(err)
		}

		// Round 2 in-flight when plugin upgrades and normalizes 200 -> 100.
		r2, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-edit", Version: "2.0.0"}, []PluginSource{{
			Key:      "site-edit",
			Name:     "Site Edit",
			MihonIDs: []int64{100, 200},
		}}); err != nil {
			t.Fatal(err)
		}
		remoteRes := syncyomi.Response{
			Cursor: 2,
			Backup: &mihon.SyncBackup{
				Backup: mihon.Backup{
					Manga: []mihon.Manga{{
						Source:   100,
						URL:      "/comic/edit",
						Title:    "Edit",
						Favorite: true,
						Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 1700000000, ""),
						Chapters: []mihon.Chapter{{
							URL:          "/ch/1",
							Name:         "Ch 1",
							Read:         true,
							LastPageRead: 25,
							Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 1700000100, ""),
						}},
					}},
				},
			},
		}
		if err := f.db.CommitSync(ctx, r2, remoteRes); !errors.Is(err, ErrSyncConflict) {
			t.Fatalf("r2 CommitSync = %v, want ErrSyncConflict", err)
		}

		// Retry Round 3: while r3 is in flight, user makes a genuine local edit (LastPage=10).
		r3, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		page10 := 10
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{chs[0].ID}, StatePatch{LastPage: &page10}); err != nil {
			t.Fatal(err)
		}
		if err := f.db.CommitSync(ctx, r3, remoteRes); err != nil {
			t.Fatalf("r3 CommitSync failed: %v", err)
		}

		// Genuine concurrent local edit must be retained locally and emitted on Round 4 at Version=3.
		states, err := f.db.ChapterStates(ctx, f.alice, manga[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[chs[0].ID]; st.LastPage != 10 || st.Read {
			t.Fatalf("local state after concurrent edit = %+v, want LastPage=10 Read=false", st)
		}
		r4, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		var emitted bool
		for _, m := range r4.Request.Backup.Manga {
			for _, c := range m.Chapters {
				if c.URL == "/ch/1" {
					v, _, _ := mihon.SyncVersion(c.Unknown, "chapter")
					if c.LastPageRead != 10 || v != 3 {
						t.Fatalf("Round 4 emitted chapter page=%d ver=%d, want 10, 3", c.LastPageRead, v)
					}
					emitted = true
				}
			}
		}
		if !emitted {
			t.Fatalf("Round 4 did not emit local concurrent edit")
		}
	})

	t.Run("remote_deletion_tombstone_applied_after_retry", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newFixture(t)
		scope := []byte("scope-inflight-norm-del")
		if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-del", Version: "1.0.0"}, []PluginSource{{
			Key:      "site-del",
			Name:     "Site Del",
			MihonIDs: []int64{100},
		}}); err != nil {
			t.Fatal(err)
		}
		foreignSrc, err := f.db.ResolveMihonSource(ctx, 200, "Foreign 200")
		if err != nil {
			t.Fatal(err)
		}
		manga, err := f.db.AddBrowsedManga(ctx, foreignSrc, []model.MangaInfo{{URL: "/comic/del", Title: "Del"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, manga[0].ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.SyncChapters(ctx, manga[0].ID, []model.ChapterInfo{{URL: "/ch/1", Name: "Ch 1", Number: 1}}); err != nil {
			t.Fatal(err)
		}
		chs, err := f.db.Chapters(ctx, manga[0].ID)
		if err != nil || len(chs) != 1 {
			t.Fatalf("Chapters = %v, %v", chs, err)
		}
		read, page15 := true, 15
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{chs[0].ID}, StatePatch{Read: &read, LastPage: &page15}); err != nil {
			t.Fatal(err)
		}

		// Round 1 baseline under 200|.
		r1, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
			t.Fatal(err)
		}

		// Round 2 in-flight when plugin upgrades and normalizes 200 -> 100.
		r2, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-del", Version: "2.0.0"}, []PluginSource{{
			Key:      "site-del",
			Name:     "Site Del",
			MihonIDs: []int64{100, 200},
		}}); err != nil {
			t.Fatal(err)
		}

		delRes := syncyomi.Response{
			Cursor: 2,
			Backup: &mihon.SyncBackup{
				Deletions: []mihon.Deletion{{
					Kind: "chapter",
					Key:  "100|/comic/del\x1f/ch/1",
					At:   1700000200,
				}},
			},
		}
		if err := f.db.CommitSync(ctx, r2, delRes); !errors.Is(err, ErrSyncConflict) {
			t.Fatalf("r2 CommitSync with deletion = %v, want ErrSyncConflict", err)
		}

		// Retry Round 3 must apply the remote chapter deletion tombstone cleanly.
		r3, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.CommitSync(ctx, r3, delRes); err != nil {
			t.Fatalf("r3 CommitSync with deletion failed: %v", err)
		}
		states, err := f.db.ChapterStates(ctx, f.alice, manga[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[chs[0].ID]; st.Read || st.Bookmarked || st.LastPage != 0 {
			t.Fatalf("local chapter state after remote deletion tombstone = %+v, want cleared", st)
		}
	})
}

func TestSyncDeletedMangaNormalizePreservesEmitUntilEmitted(t *testing.T) {
	t.Parallel()

	loadState := func(t *testing.T, f fixture, scope []byte) syncIndex {
		t.Helper()
		var raw []byte
		if err := f.db.r.QueryRowContext(t.Context(),
			`SELECT state FROM syncyomi WHERE user_id = ? AND scope = ?`,
			f.alice, scope).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var idx syncIndex
		if err := json.Unmarshal(raw, &idx); err != nil {
			t.Fatal(err)
		}
		return idx
	}

	setupSkippedDeletedNormalize := func(t *testing.T, scope []byte, pluginID string) (fixture, model.MangaID, []model.Chapter) {
		t.Helper()
		ctx := t.Context()
		f := newFixture(t)
		if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: pluginID, Version: "1.0.0"}, []PluginSource{{
			Key:      "site-" + pluginID,
			Name:     "Site " + pluginID,
			MihonIDs: []int64{100},
		}}); err != nil {
			t.Fatal(err)
		}
		foreignSrc, err := f.db.ResolveMihonSource(ctx, 200, "Foreign Fictional 200")
		if err != nil {
			t.Fatal(err)
		}
		manga, err := f.db.AddBrowsedManga(ctx, foreignSrc, []model.MangaInfo{{URL: "/series/ghost-archive", Title: "Ghost Archive"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.AddToLibrary(ctx, f.alice, manga[0].ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.SyncChapters(ctx, manga[0].ID, []model.ChapterInfo{
			{URL: "/ep/1", Name: "Episode 1", Number: 1},
			{URL: "/ep/2", Name: "Episode 2", Number: 2},
		}); err != nil {
			t.Fatal(err)
		}
		chs, err := f.db.Chapters(ctx, manga[0].ID)
		if err != nil || len(chs) != 2 {
			t.Fatalf("Chapters = %v, %v", chs, err)
		}
		read, page12 := true, 12
		readAt := time.Unix(1700001000, 0)
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{chs[0].ID}, StatePatch{
			Read:     &read,
			LastPage: &page12,
			ReadAt:   readAt,
		}); err != nil {
			t.Fatal(err)
		}

		// Round 1: establish baseline under 200|/series/ghost-archive.
		r1, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
			t.Fatal(err)
		}

		// Round 2: remote manga deletion tombstone leaves local chapter/history intact
		// while marking m200|/series/ghost-archive as Deleted=true.
		r2, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.CommitSync(ctx, r2, syncyomi.Response{
			Cursor: 2,
			Backup: &mihon.SyncBackup{
				Deletions: []mihon.Deletion{{Kind: "manga", Key: "200|/series/ghost-archive", At: 1700002000}},
			},
		}); err != nil {
			t.Fatal(err)
		}

		// Plugin v2 claims 200 under canonical 100, normalizing syncyomi.state with Emit=true.
		if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: pluginID, Version: "2.0.0"}, []PluginSource{{
			Key:      "site-" + pluginID,
			Name:     "Site " + pluginID,
			MihonIDs: []int64{100, 200},
		}}); err != nil {
			t.Fatal(err)
		}

		const (
			mKey = "m100|/series/ghost-archive"
			cKey = "c100|/series/ghost-archive\x1f/ep/1"
			hKey = "h100|/series/ghost-archive\x1f/ep/1"
		)
		idxBefore := loadState(t, f, scope)
		if !idxBefore[mKey].Deleted || !idxBefore[mKey].Emit || !idxBefore[cKey].Emit || !idxBefore[hKey].Emit {
			t.Fatalf("state after normalize = m:%+v c:%+v h:%+v, want m.Deleted=true and Emit=true on all",
				idxBefore[mKey], idxBefore[cKey], idxBefore[hKey])
		}

		// Round 3: childEdit is false, so SyncRound.build must skip the deleted manga
		// without consuming Emit on m/c/h.
		r3, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range r3.Request.Backup.Manga {
			if m.Source == 100 && m.URL == "/series/ghost-archive" {
				t.Fatalf("Round 3 unexpectedly emitted deleted manga: %+v", m)
			}
		}
		idxPrepared := loadState(t, f, scope)
		if !idxPrepared[mKey].Emit || !idxPrepared[cKey].Emit || !idxPrepared[hKey].Emit {
			t.Fatalf("PrepareSync consumed Emit on skipped deleted manga: m:%+v c:%+v h:%+v",
				idxPrepared[mKey], idxPrepared[cKey], idxPrepared[hKey])
		}
		if err := f.db.CommitSync(ctx, r3, syncyomi.Response{Cursor: 3, Backup: &mihon.SyncBackup{}}); err != nil {
			t.Fatal(err)
		}
		idxCommitted := loadState(t, f, scope)
		if !idxCommitted[mKey].Deleted || !idxCommitted[mKey].Emit || !idxCommitted[cKey].Emit || !idxCommitted[hKey].Emit {
			t.Fatalf("CommitSync lost Emit on skipped deleted manga: m:%+v c:%+v h:%+v",
				idxCommitted[mKey], idxCommitted[cKey], idxCommitted[hKey])
		}
		return f, manga[0].ID, chs
	}

	const (
		mKey = "m100|/series/ghost-archive"
		cKey = "c100|/series/ghost-archive\x1f/ep/1"
		hKey = "h100|/series/ghost-archive\x1f/ep/1"
	)

	t.Run("emits_preserved_children_on_refavorite", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		scope := []byte("scope-deleted-emit-refav")
		f, mangaID, _ := setupSkippedDeletedNormalize(t, scope, "p-del-emit-refav")

		if err := f.db.AddToLibrary(ctx, f.alice, mangaID); err != nil {
			t.Fatal(err)
		}
		r4, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		if r4.Request.Full {
			t.Fatalf("Round 4 expected incremental sync (Full=false), got Full=true")
		}
		var gotManga *mihon.Manga
		for i := range r4.Request.Backup.Manga {
			m := &r4.Request.Backup.Manga[i]
			if m.Source == 100 && m.URL == "/series/ghost-archive" {
				gotManga = m
				break
			}
		}
		if gotManga == nil || !gotManga.Favorite {
			t.Fatalf("Round 4 missing refavorited canonical manga: %+v", r4.Request.Backup.Manga)
		}
		var gotEp1 bool
		for _, c := range gotManga.Chapters {
			if c.URL == "/ep/1" {
				v, _, _ := mihon.SyncVersion(c.Unknown, "chapter")
				if !c.Read || c.LastPageRead != 12 || v != 1 {
					t.Fatalf("Round 4 /ep/1 = (read=%v page=%d ver=%d), want true, 12, 1", c.Read, c.LastPageRead, v)
				}
				gotEp1 = true
			}
		}
		if !gotEp1 {
			t.Fatalf("Round 4 did not emit preserved /ep/1 chapter: %+v", gotManga.Chapters)
		}
		var gotHist bool
		for _, h := range gotManga.History {
			if h.URL == "/ep/1" && h.LastRead == 1700001000000 {
				gotHist = true
			}
		}
		if !gotHist {
			t.Fatalf("Round 4 did not emit preserved /ep/1 history: %+v", gotManga.History)
		}

		idxAfter := loadState(t, f, scope)
		if idxAfter[mKey].Emit || idxAfter[cKey].Emit || idxAfter[hKey].Emit {
			t.Fatalf("Round 4 did not clear Emit after emitting manga: m:%+v c:%+v h:%+v",
				idxAfter[mKey], idxAfter[cKey], idxAfter[hKey])
		}
		if err := f.db.CommitSync(ctx, r4, syncyomi.Response{Cursor: 4, Backup: &mihon.SyncBackup{}}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("emits_preserved_children_on_other_child_edit", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		scope := []byte("scope-deleted-emit-child")
		f, _, chs := setupSkippedDeletedNormalize(t, scope, "p-del-emit-child")

		page5 := 5
		if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{chs[1].ID}, StatePatch{LastPage: &page5}); err != nil {
			t.Fatal(err)
		}
		r4, err := f.db.PrepareSync(ctx, f.alice, scope)
		if err != nil {
			t.Fatal(err)
		}
		if r4.Request.Full {
			t.Fatalf("Round 4 expected incremental sync (Full=false), got Full=true")
		}
		var gotManga *mihon.Manga
		for i := range r4.Request.Backup.Manga {
			m := &r4.Request.Backup.Manga[i]
			if m.Source == 100 && m.URL == "/series/ghost-archive" {
				gotManga = m
				break
			}
		}
		if gotManga == nil {
			t.Fatalf("Round 4 missing canonical manga after child edit: %+v", r4.Request.Backup.Manga)
		}
		var gotEp1, gotEp2 bool
		for _, c := range gotManga.Chapters {
			switch c.URL {
			case "/ep/1":
				gotEp1 = c.Read && c.LastPageRead == 12
			case "/ep/2":
				gotEp2 = c.LastPageRead == 5
			}
		}
		if !gotEp1 || !gotEp2 {
			t.Fatalf("Round 4 chapters = %+v, want both /ep/1 and /ep/2 emitted", gotManga.Chapters)
		}
		if len(gotManga.History) != 1 || gotManga.History[0].URL != "/ep/1" {
			t.Fatalf("Round 4 history = %+v, want /ep/1 history emitted", gotManga.History)
		}

		idxAfter := loadState(t, f, scope)
		if idxAfter[mKey].Deleted || idxAfter[mKey].Emit || idxAfter[cKey].Emit || idxAfter[hKey].Emit {
			t.Fatalf("Round 4 state after emit = m:%+v c:%+v h:%+v, want Deleted=false and Emit=false on all",
				idxAfter[mKey], idxAfter[cKey], idxAfter[hKey])
		}
		if err := f.db.CommitSync(ctx, r4, syncyomi.Response{Cursor: 4, Backup: &mihon.SyncBackup{}}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSyncCommitDirtyChapterAndHistoryInheritRemoteVersionFloorWithTombstone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	scope := []byte("scope-dirty-tombstone-floor")
	if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	// Plugin owns canonical MihonID=100 and alias MihonID=200.
	if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-dirty-tombstone", Version: "1.0.0"}, []PluginSource{{
		Key:      "site-dirty-tombstone",
		Name:     "Site Dirty Tombstone",
		MihonIDs: []int64{100, 200},
	}}); err != nil {
		t.Fatal(err)
	}
	src100, err := f.db.ResolveMihonSource(ctx, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	manga, err := f.db.AddBrowsedManga(ctx, src100, []model.MangaInfo{{URL: "/series/fictional-lantern", Title: "Fictional Lantern"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AddToLibrary(ctx, f.alice, manga[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SyncChapters(ctx, manga[0].ID, []model.ChapterInfo{
		{URL: "/ep/dirty", Name: "Dirty Episode", Number: 1},
		{URL: "/ep/clean", Name: "Clean Episode", Number: 2},
	}); err != nil {
		t.Fatal(err)
	}
	chs, err := f.db.Chapters(ctx, manga[0].ID)
	if err != nil || len(chs) != 2 {
		t.Fatalf("Chapters = %v, %v", chs, err)
	}
	var dirtyCh, cleanCh model.Chapter
	for _, c := range chs {
		switch c.URL {
		case "/ep/dirty":
			dirtyCh = c
		case "/ep/clean":
			cleanCh = c
		}
	}

	// Initial local progress on both chapters (baseline Version=1 in Round 1).
	readFalse, page3 := false, 3
	readTrue, page9 := true, 9
	baseReadAt := time.Unix(1700001000, 0)
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{dirtyCh.ID}, StatePatch{
		Read:     &readFalse,
		LastPage: &page3,
		ReadAt:   baseReadAt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{cleanCh.ID}, StatePatch{
		Read:     &readTrue,
		LastPage: &page9,
		ReadAt:   baseReadAt,
	}); err != nil {
		t.Fatal(err)
	}

	// Round 1: establish baseline at Version=1 for both chapters and histories.
	r1, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Round 2: prepare sync, then perform concurrent local edits on /ep/dirty
	// (both chapter progress and reading history) while Round 2 is in flight.
	r2, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	bmTrue, page22 := true, 22
	concurrentReadAt := time.Unix(1700005000, 0)
	if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{dirtyCh.ID}, StatePatch{
		Read:       &readTrue,
		Bookmarked: &bmTrue,
		LastPage:   &page22,
		ReadAt:     concurrentReadAt,
	}); err != nil {
		t.Fatal(err)
	}

	// Remote Round 2 response contains live canonical 100 entries with higher remote Version=5
	// (chapter) and older Modified=1700002000 (chapter & history) alongside newer alias 200
	// deletion tombstones with At=1700003000 (>= remote mod) for both /ep/dirty and /ep/clean.
	const (
		remoteModSec  = int64(1700002000)
		remoteTombSec = int64(1700003000)
		remoteChVer   = int64(5)
		dirtyChKey    = "c100|/series/fictional-lantern\x1f/ep/dirty"
		dirtyHistKey  = "h100|/series/fictional-lantern\x1f/ep/dirty"
		cleanChKey    = "c100|/series/fictional-lantern\x1f/ep/clean"
		cleanHistKey  = "h100|/series/fictional-lantern\x1f/ep/clean"
	)
	reply := &mihon.SyncBackup{
		Backup: mihon.Backup{
			Manga: []mihon.Manga{{
				Source:   100,
				URL:      "/series/fictional-lantern",
				Title:    "Fictional Lantern",
				Favorite: true,
				Unknown:  mihon.SetSyncVersion(nil, "manga", 1, remoteModSec, ""),
				Chapters: []mihon.Chapter{
					{
						URL:          "/ep/dirty",
						Read:         true,
						Bookmark:     false,
						LastPageRead: 11,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", remoteChVer, remoteModSec, ""),
					},
					{
						URL:          "/ep/clean",
						Read:         true,
						Bookmark:     true,
						LastPageRead: 14,
						Unknown:      mihon.SetSyncVersion(nil, "chapter", 4, remoteModSec, ""),
					},
				},
				History: []mihon.History{
					{URL: "/ep/dirty", LastRead: remoteModSec * 1000, ReadDuration: 300},
					{URL: "/ep/clean", LastRead: remoteModSec * 1000, ReadDuration: 300},
				},
			}},
		},
		Deletions: []mihon.Deletion{
			{Kind: "chapter", Key: "200|/series/fictional-lantern\x1f/ep/dirty", At: remoteTombSec},
			{Kind: "history", Key: "200|/series/fictional-lantern\x1f/ep/dirty", At: remoteTombSec},
			{Kind: "chapter", Key: "200|/series/fictional-lantern\x1f/ep/clean", At: remoteTombSec},
			{Kind: "history", Key: "200|/series/fictional-lantern\x1f/ep/clean", At: remoteTombSec},
		},
	}
	if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 2, Backup: reply}); err != nil {
		t.Fatalf("Round 2 CommitSync: %v", err)
	}

	// Verify local DB:
	// - /ep/dirty retains concurrent local edits (not overwritten by remote or cleared by tombstone).
	// - /ep/clean (non-dirty) IS cleared by the remote chapter & history tombstones.
	states, err := f.db.ChapterStates(ctx, f.alice, manga[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	gotDirty := states[dirtyCh.ID]
	if !gotDirty.Read || !gotDirty.Bookmarked || gotDirty.LastPage != 22 || gotDirty.LastReadAt.UnixMilli() != concurrentReadAt.UnixMilli() {
		t.Fatalf("dirty local state = %+v, want read=true bookmarked=true last_page=22 last_read=%d", gotDirty, concurrentReadAt.UnixMilli())
	}
	gotClean := states[cleanCh.ID]
	if gotClean.Read || gotClean.Bookmarked || gotClean.LastPage != 0 || !gotClean.LastReadAt.IsZero() {
		t.Fatalf("clean local state = %+v, want cleared by remote tombstones", gotClean)
	}

	// Verify persisted syncyomi.state:
	// - dirty canonical chapter inherited remote Version=5 and Modified=remoteModSec floor.
	// - dirty history kept its preflight stamp (baseReadAt) so Round 3 unconditionally emits concurrentReadAt.
	// - non-dirty chapter is marked Deleted=true; non-dirty history is removed from r.sent.
	var rawState []byte
	if err := f.db.r.QueryRowContext(ctx, `SELECT state FROM syncyomi WHERE user_id = ? AND scope = ?`, f.alice, scope).Scan(&rawState); err != nil {
		t.Fatal(err)
	}
	var idx syncIndex
	if err := json.Unmarshal(rawState, &idx); err != nil {
		t.Fatal(err)
	}
	if st := idx[dirtyChKey]; st.Version != remoteChVer || st.Modified != remoteModSec || st.Deleted {
		t.Fatalf("persisted %s = %+v, want Version=%d Modified=%d Deleted=false", dirtyChKey, st, remoteChVer, remoteModSec)
	}
	if st := idx[dirtyHistKey]; st.Value != strconv.FormatInt(baseReadAt.UnixMilli(), 10) || st.Modified != baseReadAt.Unix() {
		t.Fatalf("persisted %s = %+v, want preflight Value=%d Modified=%d", dirtyHistKey, st, baseReadAt.UnixMilli(), baseReadAt.Unix())
	}
	if st := idx[cleanChKey]; !st.Deleted {
		t.Fatalf("persisted %s = %+v, want Deleted=true", cleanChKey, st)
	}
	if _, exists := idx[cleanHistKey]; exists {
		t.Fatalf("persisted %s should be deleted from syncyomi.state, got %+v", cleanHistKey, idx[cleanHistKey])
	}

	// Round 3 PrepareSync: incremental delta must emit /ep/dirty chapter at Version=6 (> remoteChVer=5)
	// and /ep/dirty history at concurrentReadAt, while NOT re-emitting /ep/clean.
	r3, err := f.db.PrepareSync(ctx, f.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if r3.Request.Full {
		t.Fatalf("Round 3 expected incremental sync (Full=false), got Full=true")
	}
	if len(r3.Request.Backup.Manga) != 1 {
		t.Fatalf("Round 3 manga count = %d, want 1", len(r3.Request.Backup.Manga))
	}
	m3 := r3.Request.Backup.Manga[0]
	if len(m3.Chapters) != 1 || m3.Chapters[0].URL != "/ep/dirty" {
		t.Fatalf("Round 3 chapters = %+v, want only /ep/dirty", m3.Chapters)
	}
	v3, _, _ := mihon.SyncVersion(m3.Chapters[0].Unknown, "chapter")
	if v3 != remoteChVer+1 {
		t.Fatalf("Round 3 /ep/dirty chapter version = %d, want %d (> remote floor %d)", v3, remoteChVer+1, remoteChVer)
	}
	if !m3.Chapters[0].Read || !m3.Chapters[0].Bookmark || m3.Chapters[0].LastPageRead != 22 {
		t.Fatalf("Round 3 /ep/dirty chapter payload = %+v, want read=true bookmark=true page=22", m3.Chapters[0])
	}
	if len(m3.History) != 1 || m3.History[0].URL != "/ep/dirty" || m3.History[0].LastRead != concurrentReadAt.UnixMilli() {
		t.Fatalf("Round 3 history = %+v, want only /ep/dirty at %d", m3.History, concurrentReadAt.UnixMilli())
	}
}

func TestSyncCommitDirtyLegacyZeroStampCanonicalChapterDoesNotInheritAliasVersion(t *testing.T) {
	t.Parallel()
	const (
		aliasModSec  = int64(1700002000)
		aliasTombSec = int64(1700003000)
		aliasChVer   = int64(7)
		dirtyChKey   = "c100|/series/fictional-legacy-zero\x1f/ep/legacy"
	)

	for _, tc := range []struct {
		name      string
		canonLast bool
	}{
		{name: "canon_before_alias", canonLast: false},
		{name: "alias_before_canon", canonLast: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newFixture(t)
			scope := []byte("scope-legacy-zero-canon-" + tc.name)
			if _, err := f.db.SyncDevice(ctx, f.alice, scope, true); err != nil {
				t.Fatal(err)
			}

			// Plugin owns canonical MihonID=100 and alias MihonID=200.
			if _, err := f.db.InstallPlugin(ctx, PluginRecord{ID: "p-legacy-zero", Version: "1.0.0"}, []PluginSource{{
				Key:      "site-legacy-zero",
				Name:     "Site Legacy Zero",
				MihonIDs: []int64{100, 200},
			}}); err != nil {
				t.Fatal(err)
			}
			src100, err := f.db.ResolveMihonSource(ctx, 100, "")
			if err != nil {
				t.Fatal(err)
			}
			manga, err := f.db.AddBrowsedManga(ctx, src100, []model.MangaInfo{{URL: "/series/fictional-legacy-zero", Title: "Fictional Legacy Zero"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.AddToLibrary(ctx, f.alice, manga[0].ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.SyncChapters(ctx, manga[0].ID, []model.ChapterInfo{
				{URL: "/ep/legacy", Name: "Legacy Episode", Number: 1},
			}); err != nil {
				t.Fatal(err)
			}
			chs, err := f.db.Chapters(ctx, manga[0].ID)
			if err != nil || len(chs) != 1 {
				t.Fatalf("Chapters = %v, %v", chs, err)
			}
			legacyCh := chs[0]

			// Initial local progress (Round 1 baseline).
			readFalse, page2 := false, 2
			if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{legacyCh.ID}, StatePatch{
				Read:     &readFalse,
				LastPage: &page2,
			}); err != nil {
				t.Fatal(err)
			}
			r1, err := f.db.PrepareSync(ctx, f.alice, scope)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.CommitSync(ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
				t.Fatal(err)
			}

			// Round 2: prepare sync, then apply a real concurrent local edit in flight.
			r2, err := f.db.PrepareSync(ctx, f.alice, scope)
			if err != nil {
				t.Fatal(err)
			}
			readTrue, bmTrue, page25 := true, true, 25
			if err := f.db.PatchChapterStates(ctx, f.alice, []model.ChapterID{legacyCh.ID}, StatePatch{
				Read:       &readTrue,
				Bookmarked: &bmTrue,
				LastPage:   &page25,
			}); err != nil {
				t.Fatal(err)
			}

			// Remote Round 2 response contains:
			// 1. Live legacy-client canonical chapter (100|) with NO sync stamp (ver=0, mod=0);
			// 2. Live alias chapter (200|) with higher version (ver=7, mod=aliasModSec);
			// 3. Newer alias chapter tombstone (200|, At=aliasTombSec >= aliasModSec).
			canonManga := mihon.Manga{
				Source:   100,
				URL:      "/series/fictional-legacy-zero",
				Title:    "Fictional Legacy Zero",
				Favorite: true,
				Unknown:  mihon.SetSyncVersion(nil, "manga", 1, aliasModSec, ""),
				Chapters: []mihon.Chapter{{
					URL:          "/ep/legacy",
					Read:         false,
					Bookmark:     false,
					LastPageRead: 5,
					Unknown:      nil, // Legacy client: no x-shiki version/modified stamp (0, 0).
				}},
			}
			aliasManga := mihon.Manga{
				Source:   200,
				URL:      "/series/fictional-legacy-zero",
				Title:    "Fictional Legacy Zero",
				Favorite: true,
				Unknown:  mihon.SetSyncVersion(nil, "manga", 1, aliasModSec, ""),
				Chapters: []mihon.Chapter{{
					URL:          "/ep/legacy",
					Read:         true,
					Bookmark:     false,
					LastPageRead: 12,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", aliasChVer, aliasModSec, ""),
				}},
			}
			remoteManga := []mihon.Manga{canonManga, aliasManga}
			if tc.canonLast {
				remoteManga = []mihon.Manga{aliasManga, canonManga}
			}
			reply := &mihon.SyncBackup{
				Backup: mihon.Backup{Manga: remoteManga},
				Deletions: []mihon.Deletion{
					{Kind: "chapter", Key: "200|/series/fictional-legacy-zero\x1f/ep/legacy", At: aliasTombSec},
				},
			}
			if err := f.db.CommitSync(ctx, r2, syncyomi.Response{Cursor: 2, Backup: reply}); err != nil {
				t.Fatalf("Round 2 CommitSync: %v", err)
			}

			// Local DB must retain the real concurrent local edit.
			states, err := f.db.ChapterStates(ctx, f.alice, manga[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			got := states[legacyCh.ID]
			if !got.Read || !got.Bookmarked || got.LastPage != 25 {
				t.Fatalf("local state = %+v, want read=true bookmarked=true last_page=25", got)
			}

			// Persisted canonical baseline must NOT inherit the alias's (ver=7, mod=aliasModSec);
			// it must stay at the canonical chapter's (0, 0) stamp.
			var rawState []byte
			if err := f.db.r.QueryRowContext(ctx, `SELECT state FROM syncyomi WHERE user_id = ? AND scope = ?`, f.alice, scope).Scan(&rawState); err != nil {
				t.Fatal(err)
			}
			var idx syncIndex
			if err := json.Unmarshal(rawState, &idx); err != nil {
				t.Fatal(err)
			}
			if st := idx[dirtyChKey]; st.Version != 0 || st.Modified != 0 || st.Deleted {
				t.Fatalf("persisted %s = %+v, want canonical baseline Version=0 Modified=0 Deleted=false (must not inherit alias Version=%d)",
					dirtyChKey, st, aliasChVer)
			}

			// Round 3 PrepareSync: incremental delta must emit Version=1 (canonical 0+1),
			// NOT aliasChVer+1 (8), with the real concurrent local edit.
			r3, err := f.db.PrepareSync(ctx, f.alice, scope)
			if err != nil {
				t.Fatal(err)
			}
			if r3.Request.Full {
				t.Fatalf("Round 3 expected incremental sync (Full=false), got Full=true")
			}
			if len(r3.Request.Backup.Manga) != 1 || len(r3.Request.Backup.Manga[0].Chapters) != 1 {
				t.Fatalf("Round 3 payload = %+v, want 1 manga with 1 chapter", r3.Request.Backup.Manga)
			}
			ch3 := r3.Request.Backup.Manga[0].Chapters[0]
			if ch3.URL != "/ep/legacy" || !ch3.Read || !ch3.Bookmark || ch3.LastPageRead != 25 {
				t.Fatalf("Round 3 chapter = %+v, want /ep/legacy read=true bookmark=true page=25", ch3)
			}
			v3, _, _ := mihon.SyncVersion(ch3.Unknown, "chapter")
			if v3 != 1 {
				t.Fatalf("Round 3 /ep/legacy chapter version = %d, want 1 (canonical 0+1, not alias %d+1)", v3, aliasChVer)
			}
		})
	}
}
