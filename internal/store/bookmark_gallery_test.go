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
