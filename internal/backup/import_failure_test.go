package backup

import (
	"bytes"
	"database/sql"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestImportCountsOnlyCommittedManga(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "shiki.db")
	db, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	user, err := db.CreateUser(ctx, "reader", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}

	file := url.URL{Path: filepath.ToSlash(path)}
	raw, err := sql.Open("sqlite", "file:"+file.EscapedPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.ExecContext(ctx, `CREATE TRIGGER reject_second_chapter BEFORE INSERT ON chapter
		WHEN NEW.url = 'fiction/rejected-2'
		BEGIN SELECT RAISE(ABORT, 'synthetic import failure'); END`); err != nil {
		t.Fatal(err)
	}

	var wire bytes.Buffer
	if err := mihon.Encode(&wire, &mihon.Backup{Manga: []mihon.Manga{
		{
			Source: copyID, URL: "fiction/rejected", Title: "Rejected", Favorite: true,
			Categories: []int64{99},
			Chapters: []mihon.Chapter{
				{URL: "fiction/rejected-1", Name: "1", Read: true},
				{URL: "fiction/rejected-2", Name: "2", Read: true},
			},
			History: []mihon.History{{URL: "fiction/absent", LastRead: 1700000000000}},
		},
		{
			Source: copyID, URL: "fiction/kept", Title: "Kept", Favorite: true,
			Chapters: []mihon.Chapter{{URL: "fiction/kept-1", Name: "1", Read: true}},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	input, err := mihon.Decode(&wire, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Import(ctx, db, user.ID, input, Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var manga, chapters int
	if err := raw.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM manga), (SELECT count(*) FROM chapter)`).
		Scan(&manga, &chapters); err != nil {
		t.Fatal(err)
	}
	if manga != 1 || chapters != 1 {
		t.Fatalf("database contains %d manga and %d chapters, want one each", manga, chapters)
	}
	out := (env{ctx: ctx, db: db}).mustExport(t, user.ID)
	if len(out.Manga) != 1 || out.Manga[0].URL != "fiction/kept" {
		t.Fatalf("exported manga = %+v, want only the committed work", out.Manga)
	}
	if len(rep.Failed) != 1 || rep.Failed[0].URL != "fiction/rejected" || rep.Manga != 1 || rep.Chapters != 1 ||
		rep.OrphanHistory != 0 || rep.UnknownCategory != 0 {
		t.Fatalf("import report = %+v, want only counts from the committed work", rep)
	}
}
