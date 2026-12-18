package store

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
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
	ctx := t.Context()
	f, prepare := syncFixture(t)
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
	f, prepare := syncFixture(t)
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
