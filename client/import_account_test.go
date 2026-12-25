package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// TestImportBackupPreference: an import keeps the user's own values unless
// it asks to prefer the backup, and the server refuses a preference it does
// not know rather than guess.
func TestImportBackupPreference(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	b := &mihon.Backup{
		Sources: []mihon.Source{{Name: "虚构源", SourceID: 42}},
		Manga: []mihon.Manga{{Source: 42, URL: "/comic/甲", Title: "甲", Favorite: true,
			Meta: map[string]string{"sukimi.reader.mode": "old"}}},
	}
	var buf bytes.Buffer
	if err := mihon.Encode(&buf, b); err != nil {
		t.Fatal(err)
	}
	run := func(opts client.ImportOptions) {
		t.Helper()
		if j := waitJob(t, c, must[api.Job](t)(c.ImportBackupWith(ctx, buf.Bytes(), opts))); j.State != api.JobSucceeded {
			t.Fatalf("import = %+v", j)
		}
	}
	run(client.ImportOptions{})
	mid := must[api.Library](t)(c.Library(ctx)).Entries[0].Manga.ID
	key := api.MetaKey{Scope: "manga", Target: mid, Key: "sukimi.reader.mode"}
	if err := c.SetMeta(ctx, api.MetaEntry{MetaKey: key, Value: "new"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		opts client.ImportOptions
		want string
	}{{client.ImportOptions{}, "new"}, {client.ImportOptions{PreferBackup: true}, "old"}} {
		run(tc.opts)
		got := must[[]api.MetaEntry](t)(c.Meta(ctx, client.MetaQuery{Scope: "manga", Target: &mid}))
		if len(got) != 1 || got[0].Value != tc.want {
			t.Fatalf("meta after import with %+v = %+v, want %q", tc.opts, got, tc.want)
		}
	}

	for prefer, want := range map[string]int{api.ImportPreferCurrent: http.StatusAccepted, "newest": http.StatusBadRequest} {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/backup/import?"+api.ImportPreferParam+"="+prefer, bytes.NewReader(buf.Bytes()))
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("import with prefer=%s = %d %s, want %d", prefer, w.Code, w.Body, want)
		}
	}
}
