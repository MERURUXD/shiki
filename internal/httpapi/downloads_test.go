package httpapi

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

const completedPath = "/api/v1/downloads/completed"

func TestCompletedDownloadPages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, dir := newDownloadsEnv(t)
	admin, reader := e.twoUsers()
	if err := e.s.Sources.PauseDownloads(); err != nil {
		t.Fatal(err)
	}
	_, ids := e.seedManga("Coast", 2)
	ch := model.ChapterID(ids[0])
	tasks, err := e.db.QueueDownloads(ctx, []model.ChapterID{ch, model.ChapterID(ids[1])}, true)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("queue = %+v, %v", tasks, err)
	}
	base := fmt.Sprintf("%s/%d/pages", completedPath, ch)
	query := "?taskId=" + url.QueryEscape(tasks[0].TaskID)
	list := base + query
	e.want(401, "GET", list, "", nil, nil)
	e.want(409, "GET", list, reader, nil, nil)

	archive := func(text string) []byte {
		t.Helper()
		var b bytes.Buffer
		w := zip.NewWriter(&b)
		for i := range 2 {
			f, err := w.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("%d.png", i), Method: zip.Store})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(f, "\x89PNG\r\n\x1a\n%s%d", text, i); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	data := archive("first")
	finish := func(file string) []api.Page {
		t.Helper()
		if ok, err := e.db.StartDownload(ctx, ch); err != nil || !ok {
			t.Fatalf("start = %t, %v", ok, err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := e.db.FinishDownload(ctx, ch, file, 2, int64(len(data))); err != nil || !ok {
			t.Fatalf("finish = %t, %v", ok, err)
		}
		var pages []api.Page
		e.want(200, "GET", list, reader, nil, &pages)
		if len(pages) != 2 {
			t.Fatalf("pages = %+v", pages)
		}
		for i, p := range pages {
			u, err := url.Parse(p.URL)
			if err != nil || p.Index != i || u.Path != fmt.Sprintf("%s/%d", base, i) ||
				u.Query().Get("taskId") != tasks[0].TaskID || u.Query().Get("snapshot") == "" || strings.Contains(p.URL, file) {
				t.Fatalf("page %d = %+v, %v", i, p, err)
			}
			r := httptest.NewRequest("GET", p.URL, nil)
			r.Header.Set("Authorization", "Bearer "+admin)
			w := httptest.NewRecorder()
			e.h.ServeHTTP(w, r)
			if w.Code != 200 || w.Body.String() != fmt.Sprintf("\x89PNG\r\n\x1a\nfirst%d", i) {
				t.Fatalf("page %d: status %d, body %q", i, w.Code, w.Body.String())
			}
		}
		return pages
	}
	first := finish("initial.cbz")
	page := first[0].URL
	e.want(401, "GET", page, "", nil, nil)
	other := fmt.Sprintf("%s/%d/pages", completedPath, ids[1])
	for _, path := range []string{list, page} {
		e.want(409, "GET", strings.Replace(path, base, other, 1), reader, nil, nil)
		for _, task := range []string{"", tasks[1].TaskID} {
			e.want(409, "GET", strings.Replace(path, tasks[0].TaskID, task, 1), reader, nil, nil)
		}
		for _, suffix := range []string{"&taskId=", "&taskId=%zz", "&extra=1", "&taskId=other"} {
			e.want(400, "GET", path+suffix, reader, nil, nil)
		}
	}
	for _, path := range []string{
		base, base + "?taskId", base + "?taskId=%zz", base + "?taskId=%00", base + "?taskId=%ff",
		base + "/0", base + "/0" + query, base + "/0" + query + "&snapshot=" + strings.Repeat("z", 64),
		page + "&snapshot=other", strings.Replace(page, "taskId=", "other=", 1),
		strings.Replace(page, "/pages/0", "/pages/-1", 1), completedPath + "/0/pages" + query,
	} {
		e.want(400, "GET", path, reader, nil, nil)
	}
	e.want(404, "GET", strings.Replace(page, "/pages/0", "/pages/2", 1), reader, nil, nil)

	// Verification reuses the task ID. Even an identical repair has a new file.
	if ok, err := e.db.RequeueDamagedDownload(ctx, ch, "initial.cbz"); err != nil || !ok {
		t.Fatalf("repair = %t, %v", ok, err)
	}
	e.want(409, "GET", page, reader, nil, nil)
	second := finish("repaired.cbz")
	e.want(409, "GET", first[1].URL, reader, nil, nil)
	path := filepath.Join(dir, "repaired.cbz")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, archive("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	e.want(409, "GET", second[1].URL, reader, nil, nil)
	for _, broken := range [][]byte{make([]byte, len(data)), data[:10], nil} {
		if broken == nil {
			err = os.Remove(path)
		} else {
			err = os.WriteFile(path, broken, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{list, second[0].URL} {
			var problem api.Error
			e.want(503, "GET", target, reader, nil, &problem)
			if problem.Code != api.CodeDownloadUnreadable {
				t.Fatalf("unreadable file: %v", &problem)
			}
		}
		e.want(409, "GET", first[0].URL, reader, nil, nil)
	}
	if err := os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{list, second[0].URL} {
		var problem api.Error
		e.want(409, "GET", target, reader, nil, &problem)
		if problem.Code != api.CodeConflict {
			t.Fatalf("missing volume: %v", &problem)
		}
	}
}

func TestDownloadTaskMatchesOnlyItsOwnCompletion(t *testing.T) {
	t.Parallel()
	e, dir := newDownloadsEnv(t)
	admin, reader := e.twoUsers()
	if err := e.s.Sources.PauseDownloads(); err != nil {
		t.Fatal(err)
	}
	_, ids := e.seedManga("Shared", 2)
	const path = "/api/v1/downloads"
	req := api.DownloadRequest{ChapterIDs: []int64{ids[0], ids[0]}}
	queue := func(url, user string) string {
		t.Helper()
		var r api.DownloadEnqueued
		e.want(200, "POST", url, user, req, &r)
		if r.Queued != 1 || len(r.Tasks) != 1 || r.Tasks[0].ChapterID != ids[0] || r.Tasks[0].TaskID == "" {
			t.Fatalf("newly queued tasks = %+v", r)
		}
		return r.Tasks[0].TaskID
	}
	first := queue(path, reader)
	var active []api.Download
	e.want(200, "GET", path, admin, nil, &active)
	if len(active) != 1 || active[0].TaskID != first {
		t.Fatalf("active task lost its identity: %+v", active)
	}
	e.want(204, "POST", path+"/cancel", admin, req, nil)
	second := queue(path+"/keep", admin)
	if second == first {
		t.Fatal("requeue reused another request's identity")
	}
	seedFinishedDownload(t, e.db, dir, ids[0], "shared.cbz")
	var skipped api.DownloadEnqueued
	e.want(200, "POST", path+"/keep", reader, req, &skipped)
	if skipped.Queued != 0 || len(skipped.Tasks) > 0 {
		t.Fatalf("existing file claimed as new: %+v", skipped)
	}
	e.want(200, "POST", path, reader, api.DownloadRequest{ChapterIDs: ids}, nil)
	e.want(204, "POST", path+"/cancel", reader, api.DownloadRequest{ChapterIDs: ids}, nil)
	var result api.CompletedDownloadPage
	e.want(200, "GET", completedPath, reader, nil, &result)
	if len(result.Items) != 1 || result.Items[0].ChapterID != ids[0] || result.Items[0].TaskID != second {
		t.Fatalf("cancelling the queue changed an existing completion: %+v", result)
	}
}

func TestCompletedDownloadsRequest(t *testing.T) {
	t.Parallel()
	e, dir := newDownloadsEnv(t)
	admin, reader := e.twoUsers()
	e.want(401, "GET", completedPath, "", nil, nil)
	for _, q := range []string{
		"limit=0", "limit=501", "limit=no", "limit=1&limit=2", "cursor=no", "cursor=1", "cursor=-1.1",
		"cursor=1.0", "cursor=1.-1", "cursor=1.2.3", "cursor=%zz", "cursor=1.2&cursor=bad", "cursor=9223372036854775808.1",
	} {
		e.want(400, "GET", completedPath+"?"+q, reader, nil, nil)
	}
	if err := e.s.Sources.PauseDownloads(); err != nil {
		t.Fatal(err)
	}
	manga, ch := e.seedManga("Fiction", 1)
	chapters := []model.ChapterInfo{
		{URL: "/comic/Fiction/1", Name: "第1话", Number: 1},
		{URL: "/comic/Fiction/extra", Name: "Extra", Number: -1, SourceOrder: 1, Scanlator: "Fiction Studio"},
	}
	res, err := e.db.SyncChapters(t.Context(), model.MangaID(manga), chapters)
	if err != nil {
		t.Fatal(err)
	}
	extra := int64(res.IDs[1])
	seedFinishedDownload(t, e.db, dir, extra, "private-file.cbz")
	e.want(200, "POST", "/api/v1/downloads", reader, api.DownloadRequest{ChapterIDs: ch}, nil)
	if _, err := e.db.SyncChapters(t.Context(), model.MangaID(manga), chapters[:1]); err != nil {
		t.Fatal(err)
	}
	var raw json.RawMessage
	e.want(200, "GET", completedPath+"?limit=200", reader, nil, &raw)
	for _, private := range []string{"private-file.cbz", dir, "/comic/", `"file"`, `"url"`} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("response contains %q", private)
		}
	}
	var page api.CompletedDownloadPage
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Items) != 1 || page.Next != "" ||
		page.Items[0].ChapterID != extra || !page.Items[0].Missing || page.Items[0].Cover != "" ||
		page.Items[0].Number != -1 || page.Items[0].SourceOrder != 1 || page.Items[0].Scanlator != "Fiction Studio" {
		t.Fatalf("withdrawn download outside library = %s, %v", raw, err)
	}
	var queue []api.Download
	e.want(200, "GET", "/api/v1/downloads", admin, nil, &queue)
	if len(queue) != 1 || queue[0].ChapterID != ch[0] {
		t.Fatalf("active queue = %+v", queue)
	}
}

func TestCompletedDownloadsVisibilityAndCursor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newLocalBatchFixture(t, true, 1, 201)
	// A local original is readable by the admin, but cannot substitute for
	// a missing CBZ. Other users must not even learn the chapter exists.
	base := fmt.Sprintf("%s/%d/pages", completedPath, f.localChapters[0])
	for _, path := range []string{base + "?taskId=", base + "/0?taskId=&snapshot=" + strings.Repeat("0", 64)} {
		f.env.want(404, "GET", path, f.userToken, nil, nil)
		f.env.want(409, "GET", path, f.adminToken, nil, nil)
	}
	// The queue refuses local originals. Seed an isolated copy with legacy
	// rows to check that even the cursor reveals no hidden chapters.
	path := filepath.Join(t.TempDir(), "catalog.db")
	if err := f.env.db.Snapshot(ctx, path); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx, `INSERT INTO download(chapter_id,state,position,file,queued_at,completed_at)
		SELECT id, 'done', id, id || '.cbz', 1, CASE WHEN manga_id = ? THEN 1000 END FROM chapter`, f.localManga); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := server{Config: f.env.s.Config}
	s.DB = db
	get := func(user model.User, query string) api.CompletedDownloadPage {
		t.Helper()
		r := httptest.NewRequest("GET", completedPath+"?"+query, nil).WithContext(withUser(ctx, user))
		w := httptest.NewRecorder()
		if err := s.completedDownloads(w, r); err != nil {
			t.Fatal(err)
		}
		var page api.CompletedDownloadPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	if p := get(f.adminUser, "limit=1"); len(p.Items) != 1 || p.Items[0].MangaID != int64(f.localManga) || p.Next == "" {
		t.Fatalf("admin page = %+v", p)
	}
	p := get(f.regularUser, "limit=200")
	if len(p.Items) != 200 || p.Next == "" {
		t.Fatalf("first page has %d entries, next = %q", len(p.Items), p.Next)
	}
	for i, d := range p.Items {
		if d.ChapterID != int64(f.remoteChaps[200-i]) || !d.CompletedAt.IsZero() {
			t.Fatalf("item %d = %+v", i, d)
		}
	}
	p = get(f.regularUser, "limit=1&cursor="+url.QueryEscape(p.Next))
	if len(p.Items) != 1 || p.Next != "" || p.Items[0].ChapterID != int64(f.remoteChaps[0]) {
		t.Fatalf("last page = %+v", p)
	}
}

func TestCompletedDownloadsIndividualFileAvailability(t *testing.T) {
	t.Parallel()
	e, dir := newDownloadsEnv(t)
	_, reader := e.twoUsers()
	mid, ids := e.seedManga("Harbor", 2)
	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", mid), reader, nil, nil)
	seedFinishedDownload(t, e.db, dir, ids[0], "first.cbz")
	seedFinishedDownload(t, e.db, dir, ids[1], "second.cbz")
	path := filepath.Join(dir, "first.cbz")
	check := func(unavailable bool) {
		t.Helper()
		var p api.CompletedDownloadPage
		e.want(200, "GET", completedPath, reader, nil, &p)
		if len(p.Items) != 2 || e.s.Sources.DownloadsMissing() {
			t.Fatalf("Files: %+v", p)
		}
		for _, d := range p.Items {
			if d.Unavailable != (unavailable && d.ChapterID == ids[0]) {
				t.Fatalf("Unexpected availability: %+v", d)
			}
		}
		req := api.PreviewShelf{Match: "all", Rules: []api.ShelfRule{{Field: "downloaded", Op: "gte", Number: 2}}}
		var preview api.ShelfPreview
		e.want(200, "POST", "/api/v1/shelves/preview", reader, req, &preview)
		if (len(preview.Matched) == 1) == unavailable {
			t.Fatalf("Shelf with unavailable=%t: %+v", unavailable, preview)
		}
		req.DeviceChapterIDs = []int64{ids[0]}
		e.want(200, "POST", "/api/v1/shelves/preview", reader, req, &preview)
		if len(preview.Matched) != 1 {
			t.Fatal("A device download must count even if a server file is missing")
		}
	}
	check(false)
	// Root and some non-POSIX systems can still open a mode-000 file.
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(path); err == nil {
		f.Close()
	} else if errors.Is(err, os.ErrPermission) {
		check(true)
	} else {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Rename(path, path+".away"); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".away", path); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestShelfDownloadVolumeMissing(t *testing.T) {
	t.Parallel()
	e, dir := newDownloadsEnv(t)
	_, reader := e.twoUsers()
	mid, ids := e.seedManga("Archive", 2)
	empty, _ := e.seedManga("Nothing downloaded", 1)
	for _, id := range []int64{mid, empty} {
		e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", id), reader, nil, nil)
	}
	seedFinishedDownload(t, e.db, dir, ids[0], "archive.cbz")
	zero := []api.ShelfRule{{Field: "downloaded", Op: "eq", Number: 0}}
	var shelf api.Shelf
	e.want(200, "POST", "/api/v1/shelves", reader, api.SaveShelf{Name: "Zero", Match: "all", Rules: zero}, &shelf)
	if err := os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(dir+".offline", dir)
	// A shelf can be opened before anyone visits the download queue.
	check := func(rules []api.ShelfRule, device []int64, matched, unknown bool) {
		t.Helper()
		var p api.ShelfPreview
		e.want(200, "POST", "/api/v1/shelves/preview", reader, api.PreviewShelf{Match: "all", Rules: rules, DeviceChapterIDs: device}, &p)
		if p.UnverifiedDownloads == nil || !slices.Equal(p.UnverifiedDownloads, p.Unknown) {
			t.Errorf("rules %+v, device %v: unverified %v, unknown %v", rules, device, p.UnverifiedDownloads, p.Unknown)
		}
		if slices.Contains(p.Matched, mid) != matched || slices.Contains(p.Unknown, mid) != unknown || slices.Contains(p.Unknown, empty) {
			t.Errorf("rules %+v, device %v: matched %v, unknown %v", rules, device, p.Matched, p.Unknown)
		}
	}
	check(zero, nil, false, true)
	check([]api.ShelfRule{{Field: "downloadedUnread", Op: "eq"}}, nil, false, true)
	check([]api.ShelfRule{{Field: "downloaded", Op: "gte", Number: 1}}, ids[1:], true, false)
	check(zero, ids[1:], false, false)
	check([]api.ShelfRule{{Field: "downloaded", Op: "eq", Number: 1}}, ids[:1], true, false)
	var shelves []api.ShelfResult
	e.want(200, "GET", "/api/v1/shelves", reader, nil, &shelves)
	i := slices.IndexFunc(shelves, func(r api.ShelfResult) bool { return r.ID == shelf.ID })
	if i < 0 || !slices.Equal(shelves[i].Matched, []int64{empty}) || !slices.Equal(shelves[i].Unknown, []int64{mid}) {
		t.Fatalf("wrong missing volume membership: %+v", shelves)
	}
	if !slices.Equal(shelves[i].UnverifiedDownloads, []int64{mid}) {
		t.Fatalf("missing volume was indistinguishable from other unknowns: %+v", shelves[i])
	}
	e.want(200, "POST", "/api/v1/shelves/evaluate", reader, api.EvaluateShelves{DeviceChapterIDs: ids[:1]}, &shelves)
	i = slices.IndexFunc(shelves, func(r api.ShelfResult) bool { return r.ID == shelf.ID })
	if i < 0 || shelves[i].UnverifiedDownloads == nil || len(shelves[i].UnverifiedDownloads) != 0 || len(shelves[i].Unknown) != 0 {
		t.Fatalf("the device confirmed the chapter: %+v", shelves)
	}
	// The device settles the download rule. An unknown reading date
	// must not be reported as an inaccessible download.
	var mixed api.ShelfPreview
	e.want(200, "POST", "/api/v1/shelves/preview", reader, api.PreviewShelf{
		Match: "all", DeviceChapterIDs: ids[1:],
		Rules: []api.ShelfRule{{Field: "downloaded", Op: "gte", Number: 1}, {Field: "lastReadDays", Op: "gte", Number: 1}},
	}, &mixed)
	if !slices.Contains(mixed.Unknown, mid) || mixed.UnverifiedDownloads == nil || len(mixed.UnverifiedDownloads) != 0 {
		t.Fatalf("missing reading date mistaken for a missing file: %+v", mixed)
	}
	e.want(204, "PUT", fmt.Sprintf("/api/v1/shelves/%d/overrides", shelf.ID), reader, api.ShelfOverrides{MangaIDs: []int64{mid}, Mode: "include"}, nil)
	shelves = nil
	e.want(200, "GET", "/api/v1/shelves", reader, nil, &shelves)
	i = slices.IndexFunc(shelves, func(r api.ShelfResult) bool { return r.ID == shelf.ID })
	if i < 0 || !slices.Contains(shelves[i].Matched, mid) || len(shelves[i].UnverifiedDownloads) != 0 {
		t.Fatalf("a manual override must settle the membership: %+v", shelves)
	}
}

func TestCompletedDownloadsMissingVolume(t *testing.T) {
	t.Parallel()
	e, dir := newDownloadsEnv(t)
	_, reader := e.twoUsers()
	_, ch := e.seedManga("Archive", 1)
	seedFinishedDownload(t, e.db, dir, ch[0], "archive.cbz")
	if err := os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	// Listing an idle queue is the first access after the volume goes away.
	e.want(409, "GET", completedPath, reader, nil, nil)
	if !e.s.Sources.DownloadsMissing() {
		t.Fatal("missing volume did not hold the queue")
	}
	if err := os.Rename(dir+".offline", dir); err != nil {
		t.Fatal(err)
	}
	e.want(200, "PUT", "/api/v1/downloader", reader, api.DownloaderChange{}, nil)
	var page api.CompletedDownloadPage
	e.want(200, "GET", completedPath, reader, nil, &page)
	if len(page.Items) != 1 || page.Items[0].ChapterID != ch[0] {
		t.Fatalf("after remount = %+v", page)
	}
}
