package store

import (
	"database/sql"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

const testBookmarkKey = "sukimi.pageBookmarks"

func checkBookmarkRows(t *testing.T, db *DB, uid model.UserID, cid int64, raw, pages string) {
	t.Helper()
	var meta, indexed string
	err := db.r.QueryRow(`SELECT coalesce((SELECT value FROM user_meta WHERE user_id=?1 AND scope='chapter' AND target_id=?2 AND key=?3),''),
		coalesce(group_concat(page ORDER BY page),'') FROM page_bookmark WHERE user_id=?1 AND chapter_id=?2`, uid, cid, testBookmarkKey).Scan(&meta, &indexed)
	if err != nil || meta != raw || indexed != pages {
		t.Fatalf("meta=%q pages=%q, want %q and %q: %v", meta, indexed, raw, pages, err)
	}
}

func bookmarkStamp(t *testing.T, db *DB, uid model.UserID, cid int64, page int) (id, stamp int64) {
	t.Helper()
	if err := db.r.QueryRow("SELECT id, created_at FROM page_bookmark WHERE user_id=? AND chapter_id=? AND page=?", uid, cid, page).Scan(&id, &stamp); err != nil {
		t.Fatal(err)
	}
	return
}

func TestPageBookmarkUpgradeAndRewrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const raw = " 02,0, 2,-1,+4,3.5,１２,9223372036854775808, ,bad"
	db := upgradeFrom(t, 34, `INSERT INTO users (id,name,role,created_at) VALUES (1,'fiction','user',0)`,
		`INSERT INTO user_meta VALUES (1,'chapter',77,'sukimi.pageBookmarks','`+raw+`'),(1,'manga',77,'sukimi.pageBookmarks','99')`)
	checkBookmarkRows(t, db, 1, 77, raw, "0,2")
	id, stamp := bookmarkStamp(t, db, 1, 77, 2)
	if stamp != 0 {
		t.Fatal(stamp)
	}
	k := model.MetaKey{Scope: model.MetaChapter, TargetID: 77, Key: testBookmarkKey}
	start := now()
	if err := db.SetMeta(ctx, 1, map[model.MetaKey]string{k: "3,2"}); err != nil {
		t.Fatal(err)
	}
	checkBookmarkRows(t, db, 1, 77, "3,2", "2,3")
	if i, s := bookmarkStamp(t, db, 1, 77, 2); i != id || s != 0 {
		t.Fatal(i, s)
	}
	id, stamp = bookmarkStamp(t, db, 1, 77, 3)
	if stamp < start || stamp > now() {
		t.Fatal(stamp)
	}
	if err := db.SetMeta(ctx, 1, map[model.MetaKey]string{k: "03,3"}); err != nil {
		t.Fatal(err)
	}
	if i, s := bookmarkStamp(t, db, 1, 77, 3); i != id || s != stamp {
		t.Fatal(i, s)
	}
	if _, err := db.w.Exec("CREATE TRIGGER reject_page BEFORE INSERT ON page_bookmark BEGIN SELECT raise(ABORT,'reject'); END"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta(ctx, 1, map[model.MetaKey]string{k: "5"}); err == nil {
		t.Fatal("expected rollback")
	}
	checkBookmarkRows(t, db, 1, 77, "03,3", "3")
	if err := db.DeleteMeta(ctx, 1, k); err != nil {
		t.Fatal(err)
	}
	checkBookmarkRows(t, db, 1, 77, "", "")
}

func TestPageBookmarkRestoreCopyAndMerge(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	a, b := int64(f.chapters[0]), int64(f.chapters[1])
	for _, uid := range []model.UserID{f.alice, f.bob} {
		if err := f.db.SetMeta(ctx, uid, map[model.MetaKey]string{
			{Scope: model.MetaChapter, TargetID: a, Key: testBookmarkKey}: "2,4",
			{Scope: model.MetaChapter, TargetID: b, Key: testBookmarkKey}: "0,2",
		}); err != nil {
			t.Fatal(err)
		}
	}
	_, stamp := bookmarkStamp(t, f.db, f.alice, a, 4)
	for range 2 {
		_, err := f.db.ImportManga(ctx, f.alice, f.source, ImportManga{Info: model.MangaInfo{URL: "/comic/fiction", Title: "Fiction"}, Chapters: []ImportChapter{{Info: model.ChapterInfo{URL: "fiction/1", Name: "one"}, Meta: map[string]string{testBookmarkKey: "1,2,bad"}}}})
		if err != nil {
			t.Fatal(err)
		}
		checkBookmarkRows(t, f.db, f.alice, a, "1,2,4", "1,2,4")
	}
	if err := f.db.tx(ctx, func(tx *sql.Tx) error { return copyChapterData(ctx, tx, f.alice, a, b) }); err != nil {
		t.Fatal(err)
	}
	checkBookmarkRows(t, f.db, f.alice, a, "1,2,4", "1,2,4")
	checkBookmarkRows(t, f.db, f.alice, b, "0,1,2,4", "0,1,2,4")
	checkBookmarkRows(t, f.db, f.bob, b, "0,2", "0,2")
	if err := f.db.tx(ctx, func(tx *sql.Tx) error { return mergeChapter(ctx, tx, a, b) }); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []model.UserID{f.alice, f.bob} {
		checkBookmarkRows(t, f.db, uid, a, "", "")
	}
	checkBookmarkRows(t, f.db, f.bob, b, "0,2,4", "0,2,4")
	checkBookmarkRows(t, f.db, f.alice, b, "0,1,2,4", "0,1,2,4")
	if _, s := bookmarkStamp(t, f.db, f.alice, b, 1); s != 0 {
		t.Fatal(s)
	}
	if _, s := bookmarkStamp(t, f.db, f.alice, b, 4); s != stamp || s == 0 {
		t.Fatal(s)
	}
}
