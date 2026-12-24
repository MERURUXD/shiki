package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
)

// TestImportBackupAs: naming the Suwayomi account a backup was taken as
// makes that account's page bookmarks the user's own, even when the backup
// holds several accounts.
func TestImportBackupAs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	b := &mihon.Backup{Sources: []mihon.Source{{Name: "虚构源", SourceID: 42}}}
	m := mihon.Manga{Source: 42, URL: "/comic/甲", Title: "甲", Favorite: true}
	m.Chapters = []mihon.Chapter{
		{URL: "/comic/甲/1", Name: "第1话", ChapterNumber: 1, Meta: map[string]string{"sukimi.pageBookmarks.0": "[2]", "sukimi.pageBookmarks.7": "[5]"}},
	}
	b.Manga = []mihon.Manga{m}
	var buf bytes.Buffer
	if err := mihon.Encode(&buf, b); err != nil {
		t.Fatal(err)
	}
	if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 2 {
		t.Fatalf("server level %d cannot take the account", info.APILevel)
	}
	j := waitJob(t, c, must[api.Job](t)(c.ImportBackupAs(ctx, buf.Bytes(), 7)))
	if j.State != api.JobSucceeded {
		t.Fatalf("import = %+v", j)
	}
	var res api.ImportResult
	if err := json.Unmarshal(j.Result, &res); err != nil || res.MetaAccounts != nil {
		t.Fatalf("result = %s, %v", j.Result, err)
	}
	lib := must[api.Library](t)(c.Library(ctx))
	d := must[api.MangaDetail](t)(c.Manga(ctx, lib.Entries[0].Manga.ID))
	if got := d.Chapters[0].Meta; got["sukimi.pageBookmarks"] != "[5]" || got["sukimi.pageBookmarks.0"] != "[2]" {
		t.Fatalf("chapter meta = %v", got)
	}
}
