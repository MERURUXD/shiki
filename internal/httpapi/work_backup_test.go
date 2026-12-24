package httpapi

import (
	"bytes"
	"errors"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/backup"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/snapshot"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestWorkBackupsRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	var adminUser, readerUser api.User
	e.want(200, "GET", "/api/v1/me", admin, nil, &adminUser)
	e.want(200, "GET", "/api/v1/me", reader, nil, &readerUser)
	adminID, readerID := model.UserID(adminUser.ID), model.UserID(readerUser.ID)

	input, err := mihon.Decode(bytes.NewReader(fictionalBackup()), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	tracking := mihon.AppendTracking(nil, mihon.Tracking{SyncID: 2, MediaID: 1001, Status: 1})
	input.Sources = append(input.Sources, mihon.Source{Name: "Second source", SourceID: 1234568})
	input.Manga = append(input.Manga, mihon.Manga{
		Source: 1234568, URL: "/alternate", Title: "Alternate edition", Unknown: tracking,
		Chapters: []mihon.Chapter{{URL: "/alternate/1", Read: true, LastPageRead: 3}},
		History:  []mihon.History{{URL: "/alternate/1", LastRead: 1_700_000_200_000}},
	})
	importManga := func(db *store.DB, user model.UserID, file *mihon.Backup) {
		t.Helper()
		rep, err := backup.Import(ctx, db, user, file, backup.Options{}, nil)
		if err != nil || rep.Manga != 2 || len(rep.Failed) != 0 {
			t.Fatalf("import = %+v, %v", rep, err)
		}
	}
	importManga(e.db, readerID, input)

	refs := []store.MihonManga{
		{Source: input.Manga[0].Source, URL: input.Manga[0].URL},
		{Source: input.Manga[1].Source, URL: input.Manga[1].URL},
	}
	manga, err := e.db.ResolveMihonManga(ctx, refs)
	if err != nil {
		t.Fatal(err)
	}
	linkedOnly, _ := e.seedManga("Only linked", 1)
	create := func(token string, primary int64, members ...int64) api.Work {
		t.Helper()
		var w api.Work
		e.want(200, "POST", "/api/v1/works", token, api.SaveWork{PrimaryMangaID: primary, MangaIDs: members}, &w)
		return w
	}
	readerWork := create(reader, int64(manga[1]), int64(manga[0]), int64(manga[1]), linkedOnly)
	e.want(204, "PUT", "/api/v1/work-marks", reader, []api.WorkMarkEdit{
		{MangaID: int64(manga[0]), WorkID: readerWork.ID, Feature: "favorite", Value: "101"},
		{MangaID: linkedOnly, WorkID: readerWork.ID, Feature: "later"},
	}, nil)
	var extra api.Category
	e.want(201, "POST", "/api/v1/categories", reader, map[string]string{"name": "Extra"}, &extra)
	e.want(204, "POST", "/api/v1/library/works", reader, api.WorkLibraryEdit{
		Targets: []api.WorkLibraryTarget{{MangaID: linkedOnly, WorkID: readerWork.ID, Revision: readerWork.Revision}},
		Action:  "change", Categories: []int64{extra.ID},
	}, nil)
	readerWork.Revision++
	const previewPath = "/api/v1/backup/export/preview"
	for _, tc := range []struct {
		token  string
		works  int
		marked int
	}{{reader, 1, 1}, {admin, 0, 0}} {
		var preview api.BackupExportPreview
		e.want(200, "GET", previewPath, tc.token, nil, &preview)
		if preview.WorksOmitted != tc.works || preview.WorkMarksOmitted != tc.marked || preview.Skipped != 0 || len(preview.SkippedTitles) != 0 {
			t.Fatalf("preview = %+v, want %d works, %d with omitted marks, and zero skipped manga", preview, tc.works, tc.marked)
		}
	}
	adminWork := create(admin, int64(manga[0]), int64(manga[0]), int64(manga[1]))
	assertWorks := func(db *store.DB) {
		t.Helper()
		for _, pair := range []struct {
			user model.UserID
			want api.Work
		}{{adminID, adminWork}, {readerID, readerWork}} {
			got, err := db.WorkForManga(ctx, pair.user, manga[0])
			if err != nil || !reflect.DeepEqual(toAPIWork(got), pair.want) {
				t.Fatalf("user %d work = %+v, %v, want %+v", pair.user, got, err, pair.want)
			}
			other := adminWork.ID
			if pair.user == adminID {
				other = readerWork.ID
			}
			if _, err := db.Work(ctx, pair.user, model.WorkID(other)); !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("user %d read another user's work: %v", pair.user, err)
			}
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.url+"/api/v1/backup/export", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+reader)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Shiki-Skipped") != "0" {
		t.Fatalf("Mihon export status = %d, skipped = %q", resp.StatusCode, resp.Header.Get("X-Shiki-Skipped"))
	}
	portable, err := mihon.Decode(resp.Body, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	// Only the favorite preset and the two ordinary categories have members.
	if len(portable.Manga) != 2 || len(portable.Categories) != 5 {
		t.Fatalf("Mihon export = %+v", portable)
	}
	for key := range portable.Meta {
		if strings.HasPrefix(key, store.WorkMarkPrefix) {
			t.Fatalf("Mihon export leaked non-portable metadata key %q", key)
		}
	}
	var memberships []int64
	for _, cat := range portable.Categories {
		switch cat.Name {
		case "特别关心", "Extra", input.Categories[0].Name:
			memberships = append(memberships, cat.Order)
		}
	}
	original, alternate := portable.Manga[0], portable.Manga[1]
	if original.Source != input.Manga[0].Source || !original.Favorite || len(memberships) != 3 || !slices.Equal(original.Categories, memberships) ||
		alternate.Source != input.Manga[1].Source || alternate.Favorite || !bytes.Equal(alternate.Unknown, tracking) ||
		len(alternate.Chapters) != 1 || alternate.Chapters[0].LastPageRead != 3 ||
		len(alternate.History) != 1 || alternate.History[0].LastRead != input.Manga[1].History[0].LastRead {
		t.Fatalf("Mihon exported editions = %+v", portable.Manga)
	}

	dir := t.TempDir()
	open := func(path string) *store.DB {
		t.Helper()
		db, err := store.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}

	archive := filepath.Join(dir, "backup.zip")
	if _, err := snapshot.Write(ctx, snapshot.Source{DB: e.db, Version: "test"}, archive); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "restored")
	if _, err := snapshot.Restore(ctx, archive, target); err != nil {
		t.Fatal(err)
	}
	restored := open(filepath.Join(target, "shiki.db"))
	assertWorks(restored)
	marks, _, err := restored.WorkMarks(ctx, readerID)
	if err != nil || len(marks) != 1 || int64(marks[0].ID) != readerWork.ID ||
		!maps.Equal(marks[0].Values, map[string]string{"favorite": "101", "later": ""}) {
		t.Fatalf("native restore marks = %+v, %v", marks, err)
	}
	restoredExport, _, err := backup.Export(ctx, restored, readerID)
	sourceExport, _, sourceErr := backup.Export(ctx, e.db, readerID)
	if err != nil || sourceErr != nil || !reflect.DeepEqual(restoredExport, sourceExport) {
		t.Fatalf("restored per-source records differ from original: restore error %v, original error %v", err, sourceErr)
	}

	if portable.Meta == nil {
		portable.Meta = make(map[string]string)
	}
	portable.Meta[store.WorkMarkPrefix+strconv.FormatInt(readerWork.ID, 10)] = `{"favorite":"999","nsfw":"0"}`
	importManga(e.db, readerID, portable)
	assertWorks(e.db)
	afterImport, _, err := e.db.WorkMarks(ctx, readerID)
	if err != nil || len(afterImport) != 1 || !maps.Equal(afterImport[0].Values, map[string]string{"favorite": "101", "later": ""}) {
		t.Fatalf("portable import overwrote a matching Work ID: %+v, %v", afterImport, err)
	}

	fresh := open(filepath.Join(dir, "fresh.db"))
	user, err := fresh.CreateUser(ctx, "fictional-reader", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	importManga(fresh, user.ID, portable)
	resolved, err := fresh.ResolveMihonManga(ctx, refs)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range resolved {
		if _, err := fresh.WorkForManga(ctx, user.ID, id); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("import into an empty database associated manga %d with a work: %v", id, err)
		}
	}
	lib, err := fresh.Library(ctx, user.ID)
	if err != nil || len(lib) != 1 || lib[0].MangaID != resolved[0] || len(lib[0].Categories) != 3 {
		t.Fatalf("library after portable import = %+v, %v", lib, err)
	}
	// The exported favorite shelf becomes the fresh account's preset.
	cats, err := fresh.Categories(ctx, user.ID)
	if err != nil || !slices.ContainsFunc(cats, func(c model.Category) bool { return c.Preset == "favorite" && c.Name == "特别关心" }) {
		t.Fatalf("categories after portable import = %+v, %v", cats, err)
	}
}
