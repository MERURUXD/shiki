package client_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki"
	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/auth"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

func TestMain(m *testing.M) {
	auth.Iterations = 1000
	os.Exit(m.Run())
}

func newServer(t *testing.T, embedded bool) (*shiki.Server, string) {
	t.Helper()
	dir := t.TempDir()
	storetest.SeedFile(t, filepath.Join(dir, "shiki.db"))
	s, err := shiki.New(context.Background(), shiki.Options{DataDir: dir, Embedded: embedded})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

// transports runs fn against a standalone server over TCP and in process,
// and against an embedded server in process. connect returns a new client
// of the server; login, nil in embedded mode, claims it as the admin.
func transports(t *testing.T, fn func(t *testing.T, connect func() *client.Client, login func(*client.Client))) {
	setup := func(dir string) func(*client.Client) {
		return func(c *client.Client) {
			t.Helper()
			tok, err := os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Setup(context.Background(), "admin", "admin-pass-1", strings.TrimSpace(string(tok))); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("tcp", func(t *testing.T) {
		t.Parallel()
		s, dir := newServer(t, false)
		ts := httptest.NewServer(s.Handler())
		t.Cleanup(ts.Close)
		fn(t, func() *client.Client { return client.New(ts.URL, ts.Client()) }, setup(dir))
	})
	t.Run("in-process", func(t *testing.T) {
		t.Parallel()
		s, dir := newServer(t, false)
		fn(t, func() *client.Client { return client.NewInProcess(s.Handler()) }, setup(dir))
	})
	t.Run("embedded", func(t *testing.T) {
		t.Parallel()
		s, _ := newServer(t, true)
		fn(t, func() *client.Client { return client.NewInProcess(s.Handler()) }, nil)
	})
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// second drops a result to check only the error.
func second[T any](_ T, err error) error { return err }

func fictionalBackup(t *testing.T) []byte {
	b := &mihon.Backup{
		Categories: []mihon.Category{{Name: "收藏", Order: 0}},
		Sources:    []mihon.Source{{Name: "虚构源", SourceID: 42}},
		Meta:       map[string]string{"sukimi.theme": "dark"},
	}
	for i, title := range []string{"甲", "乙"} {
		m := mihon.Manga{Source: 42, URL: "/comic/" + title, Title: title, Favorite: true, DateAdded: int64(1_700_000_000_000 + i)}
		for n := range 3 {
			m.Chapters = append(m.Chapters, mihon.Chapter{URL: m.URL + "/" + string(rune('1'+n)), Name: "话", ChapterNumber: float32(n + 1), SourceOrder: int64(2 - n)})
		}
		m.Chapters[0].Read = true
		m.History = []mihon.History{{URL: m.Chapters[0].URL, LastRead: int64(1_700_000_100_000 + i)}}
		if i == 0 {
			m.Categories = []int64{0}
		}
		b.Manga = append(b.Manga, m)
	}
	var buf bytes.Buffer
	if err := mihon.Encode(&buf, b); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestContract runs one user's whole workflow over every transport.
func TestContract(t *testing.T) {
	t.Parallel()
	transports(t, func(t *testing.T, connect func() *client.Client, login func(*client.Client)) {
		ctx := context.Background()
		c := connect()
		info := must[api.ServerInfo](t)(c.Info(ctx))
		if info.AuthRequired != (login != nil) || info.SetupRequired != (login != nil) {
			t.Fatalf("info = %+v", info)
		}
		if login != nil {
			if _, err := c.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
				t.Fatalf("unauthenticated me: %v", err)
			}
			login(c)
		}
		me := must[api.User](t)(c.Me(ctx))
		if me.Role != "admin" {
			t.Fatalf("me = %+v", me)
		}

		// Seed through a backup import, followed on the event stream.
		evCtx, stop := context.WithCancel(ctx)
		defer stop()
		events := must[<-chan api.Event](t)(c.Events(evCtx))
		file := fictionalBackup(t)
		v := must[api.BackupValidation](t)(c.ValidateBackup(ctx, file))
		if len(v.MissingSources) != 1 || v.MissingSources[0].MihonID != 42 {
			t.Fatalf("validation = %+v", v)
		}
		job := must[api.Job](t)(c.ImportBackup(ctx, file))
		deadline := time.After(10 * time.Second)
		for job.State == api.JobRunning {
			select {
			case ev, ok := <-events:
				if !ok {
					t.Fatal("event stream closed")
				}
				if ev.Type == api.EventJob && ev.Job.ID == job.ID {
					job = *ev.Job
				}
			case <-deadline:
				t.Fatal("import did not finish")
			}
		}
		if job.State != api.JobSucceeded {
			t.Fatalf("job = %+v", job)
		}
		if got := must[api.Job](t)(c.Job(ctx, job.ID)); got.State != api.JobSucceeded || len(must[[]api.Job](t)(c.Jobs(ctx))) != 1 {
			t.Fatalf("job lookup = %+v", got)
		}

		lib := must[api.Library](t)(c.Library(ctx))
		if len(lib.Entries) != 2 || len(lib.Categories) != 4 {
			t.Fatalf("library = %+v", lib)
		}
		first := lib.Entries[0] // newest first: 乙
		if first.Manga.Title != "乙" || first.UnreadCount != 2 || len(first.Categories) != 0 {
			t.Fatalf("first entry = %+v", first)
		}

		cat := must[api.Category](t)(c.CreateCategory(ctx, "新分类"))
		must[api.Category](t)(c.UpdateCategory(ctx, cat.ID, api.CategoryPatch{Name: ptr("改名")}))
		if err := c.ReorderCategories(ctx, append([]int64{cat.ID}, categoryIDs(lib.Categories)...)); err != nil {
			t.Fatal(err)
		}
		if err := c.SetMangaCategories(ctx, first.Manga.ID, []int64{cat.ID}); err != nil {
			t.Fatal(err)
		}
		cats := must[[]api.Category](t)(c.Categories(ctx))
		if len(cats) != 5 || cats[0].Name != "改名" {
			t.Fatalf("categories = %+v", cats)
		}

		d := must[api.MangaDetail](t)(c.Manga(ctx, first.Manga.ID))
		if len(d.Chapters) != 3 || d.Categories[0] != cat.ID {
			t.Fatalf("detail = %+v", d)
		}
		at := time.Date(2026, 7, 1, 8, 0, 0, 0, time.UTC)
		last := d.Chapters[len(d.Chapters)-1].ID
		unread, err := c.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{last}, Read: ptr(true), LastPage: ptr(9), ReadAt: &at})
		if err != nil {
			t.Fatal(err)
		}
		sum := must[[]api.MangaSummary](t)(c.MangaSummaries(ctx, first.Manga.ID))[0]
		if want := []api.MangaUnread{{ID: first.Manga.ID, UnreadCount: sum.UnreadCount}}; !slices.Equal(unread, want) {
			t.Fatalf("unread after patch = %+v, want %+v", unread, want)
		}
		if _, err := c.PatchChapters(ctx, api.PatchChapters{ChapterIDs: []int64{999999}, Read: ptr(true)}); !client.IsCode(err, api.CodeNotFound) {
			t.Fatalf("patching a missing chapter: %v", err)
		}

		h := must[api.HistoryPage](t)(c.History(ctx, "", 1))
		if len(h.Entries) != 1 || h.Entries[0].Chapter.ID != last || h.Next == "" {
			t.Fatalf("history page 1 = %+v", h)
		}
		h = must[api.HistoryPage](t)(c.History(ctx, h.Next, 5))
		if len(h.Entries) != 1 || h.Entries[0].Manga.Title != "甲" || h.Next != "" {
			t.Fatalf("history page 2 = %+v", h)
		}
		byChapter := must[api.HistoryPage](t)(c.ChapterHistory(ctx, "", 0))
		if n := must[int](t)(c.DeleteHistory(ctx, api.HistoryDelete{ChapterIDs: []int64{last}})); n != 1 {
			t.Fatalf("deleted %d", n)
		}
		if after := must[api.HistoryPage](t)(c.ChapterHistory(ctx, "", 0)); len(after.Entries) != len(byChapter.Entries)-1 {
			t.Fatalf("per chapter %d before, %d after deleting one", len(byChapter.Entries), len(after.Entries))
		}

		meta := must[[]api.MetaEntry](t)(c.Meta(ctx, client.MetaQuery{Prefix: "sukimi."}))
		if len(meta) != 1 || meta[0].Value != "dark" {
			t.Fatalf("imported meta = %+v", meta)
		}
		target := first.Manga.ID
		if err := c.SetMeta(ctx, api.MetaEntry{MetaKey: api.MetaKey{Scope: "manga", Target: target, Key: "reader.mode"}, Value: "webtoon"}); err != nil {
			t.Fatal(err)
		}
		if got := must[[]api.MetaEntry](t)(c.Meta(ctx, client.MetaQuery{Scope: "manga", Target: &target})); len(got) != 1 {
			t.Fatalf("manga meta = %+v", got)
		}
		if err := c.DeleteMeta(ctx, api.MetaKey{Scope: "manga", Target: target, Key: "reader.mode"}); err != nil {
			t.Fatal(err)
		}

		var exported bytes.Buffer
		if skipped, err := c.ExportBackup(ctx, &exported); err != nil || skipped != 0 {
			t.Fatalf("export: %d, %v", skipped, err)
		}
		out, err := mihon.Decode(&exported, 1<<20)
		if err != nil || len(out.Manga) != 2 {
			t.Fatalf("exported %v manga: %v", len(out.Manga), err)
		}

		if err := c.RemoveFromLibrary(ctx, first.Manga.ID); err != nil {
			t.Fatal(err)
		}
		if err := c.AddToLibrary(ctx, first.Manga.ID); err != nil {
			t.Fatal(err)
		}
		d = must[api.MangaDetail](t)(c.Manga(ctx, first.Manga.ID))
		if !d.Chapters[len(d.Chapters)-1].State.Read {
			t.Fatal("progress lost on remove and re-add")
		}
		if err := c.DeleteCategory(ctx, cat.ID); err != nil {
			t.Fatal(err)
		}
	})
}

func ptr[T any](v T) *T { return &v }

func TestAccounts(t *testing.T) {
	t.Parallel()
	transports(t, func(t *testing.T, connect func() *client.Client, login func(*client.Client)) {
		if login == nil {
			t.Skip("embedded mode has no accounts")
		}
		ctx := context.Background()
		c := connect()
		login(c)
		u := must[api.User](t)(c.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}))
		if _, err := c.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}); !client.IsCode(err, api.CodeConflict) {
			t.Fatalf("duplicate user: %v", err)
		}
		if users := must[[]api.User](t)(c.Users(ctx)); len(users) != 2 {
			t.Fatalf("users = %+v", users)
		}

		r := connect()
		if _, err := r.Login(ctx, "reader", "wrong-pass"); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("wrong password: %v", err)
		}
		must[api.Session](t)(r.Login(ctx, "reader", "reader-pass"))
		if _, err := r.Users(ctx); !client.IsCode(err, api.CodeForbidden) {
			t.Fatalf("user lists users: %v", err)
		}
		if err := r.ChangePassword(ctx, "reader-pass", "reader-pass-2"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("session survived password change: %v", err)
		}
		must[api.Session](t)(r.Login(ctx, "reader", "reader-pass-2"))
		if err := c.ResetPassword(ctx, u.ID, "reset-pass-3"); err != nil {
			t.Fatal(err)
		}
		if me := must[api.User](t)(c.Me(ctx)); me.Role != "admin" {
			t.Fatalf("admin session after resetting another user = %+v", me)
		}
		must[api.Session](t)(r.Login(ctx, "reader", "reset-pass-3"))
		if err := r.Logout(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("after logout: %v", err)
		}
		if err := c.DeleteUser(ctx, u.ID); err != nil {
			t.Fatal(err)
		}
		admin := must[api.User](t)(c.Me(ctx))
		if err := c.ResetPassword(ctx, admin.ID, "admin-pass-2"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Me(ctx); !client.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("admin session survived self password reset: %v", err)
		}
	})
}

func TestSettings(t *testing.T) {
	t.Parallel()
	transports(t, func(t *testing.T, connect func() *client.Client, login func(*client.Client)) {
		ctx := context.Background()
		c := connect()
		if login != nil {
			login(c)
		}
		// The embedded mode's local user is an admin too.
		def := must[api.ServerSettings](t)(c.ServerSettings(ctx))
		if def.BackupIntervalHours != 0 || def.LibraryUpdateIntervalHours != 0 || def.DownloadsAtOnce != 3 || def.BackupKeep != 7 {
			t.Fatalf("defaults = %+v", def)
		}
		set := must[api.ServerSettings](t)(c.UpdateServerSettings(ctx, api.ServerSettingsPatch{DownloadsAtOnce: ptr(5), BackupKeep: ptr(3)}))
		if set.DownloadsAtOnce != 5 || set.BackupKeep != 3 || set.ImageCacheMiB != def.ImageCacheMiB {
			t.Fatalf("updated = %+v", set)
		}
		if _, err := c.UpdateServerSettings(ctx, api.ServerSettingsPatch{BackupKeep: ptr(4), ImageCacheMiB: ptr(1)}); !client.IsCode(err, api.CodeInvalid) {
			t.Fatalf("tiny image cache: %v", err)
		}
		if got := must[api.ServerSettings](t)(c.ServerSettings(ctx)); got != set {
			t.Fatalf("a refused change applied: %+v", got)
		}
		set = must[api.ServerSettings](t)(c.UpdateServerSettings(ctx, api.ServerSettingsPatch{Proxy: ptr("socks5://127.0.0.1:7890")}))
		if set.Proxy != "socks5://127.0.0.1:7890" || set.DownloadsAtOnce != 5 {
			t.Fatalf("proxy = %+v", set)
		}
		for _, bad := range []string{"http://someone:secret@127.0.0.1:8080", "ftp://127.0.0.1:21", "http://127.0.0.1", "http://127.0.0.1:8080/path"} {
			if _, err := c.UpdateServerSettings(ctx, api.ServerSettingsPatch{Proxy: ptr(bad)}); !client.IsCode(err, api.CodeInvalid) {
				t.Fatalf("proxy %q: %v", bad, err)
			}
		}
		if def.DownloadsMaxMiB != 0 {
			t.Fatalf("downloads capped by default: %+v", def)
		}
		if set = must[api.ServerSettings](t)(c.UpdateServerSettings(ctx, api.ServerSettingsPatch{DownloadsMaxMiB: ptr(2048)})); set.DownloadsMaxMiB != 2048 {
			t.Fatalf("downloads cap = %+v", set)
		}
		for _, bad := range []int{-1, 10} {
			if _, err := c.UpdateServerSettings(ctx, api.ServerSettingsPatch{DownloadsMaxMiB: ptr(bad)}); !client.IsCode(err, api.CodeInvalid) {
				t.Fatalf("downloads cap %d: %v", bad, err)
			}
		}
		if def.PluginFakeIP {
			t.Fatalf("fake IP allowed by default: %+v", def)
		}
		if set = must[api.ServerSettings](t)(c.UpdateServerSettings(ctx, api.ServerSettingsPatch{PluginFakeIP: ptr(true)})); !set.PluginFakeIP || set.DownloadsMaxMiB != 2048 {
			t.Fatalf("fake IP on = %+v", set)
		}

		mine := must[api.UserSettings](t)(c.Settings(ctx))
		if !mine.UpdateSkipUnread || mine.UpdateDefaultCategory != "unset" || mine.AutoDownload || !mine.AutoDownloadSkipUnread ||
			mine.DownloadDefaultCategory != "unset" || mine.AutoDownloadLimit != 0 || mine.AutoDownloadIgnoreReuploads {
			t.Fatalf("own defaults = %+v", mine)
		}
		mine = must[api.UserSettings](t)(c.UpdateSettings(ctx, api.UserSettingsPatch{AutoDownload: ptr(true), AutoDownloadLimit: ptr(5),
			AutoDownloadSkipUnread: ptr(false), AutoDownloadIgnoreReuploads: ptr(true), DownloadDefaultCategory: ptr("include")}))
		if !mine.AutoDownload || mine.AutoDownloadLimit != 5 || mine.AutoDownloadSkipUnread || !mine.AutoDownloadIgnoreReuploads ||
			mine.DownloadDefaultCategory != "include" || !mine.UpdateSkipUnread {
			t.Fatalf("download settings = %+v", mine)
		}
		if _, err := c.UpdateSettings(ctx, api.UserSettingsPatch{AutoDownloadLimit: ptr(-1)}); !client.IsCode(err, api.CodeInvalid) {
			t.Fatalf("negative limit: %v", err)
		}
		mine = must[api.UserSettings](t)(c.UpdateSettings(ctx, api.UserSettingsPatch{UpdateSkipUnread: ptr(false), UpdateDefaultCategory: ptr("exclude")}))
		if mine.UpdateSkipUnread || mine.UpdateDefaultCategory != "exclude" || !mine.UpdateSkipCompleted {
			t.Fatalf("own settings = %+v", mine)
		}
		if _, err := c.UpdateSettings(ctx, api.UserSettingsPatch{UpdateDefaultCategory: ptr("often")}); !client.IsCode(err, api.CodeInvalid) {
			t.Fatalf("bad inclusion: %v", err)
		}

		cat := must[api.Category](t)(c.CreateCategory(ctx, "Later"))
		if cat.IncludeInUpdate != "unset" || cat.IncludeInDownload != "unset" {
			t.Fatalf("new category = %+v", cat)
		}
		if cat = must[api.Category](t)(c.UpdateCategory(ctx, cat.ID, api.CategoryPatch{IncludeInUpdate: ptr("exclude")})); cat.IncludeInUpdate != "exclude" {
			t.Fatalf("patched category = %+v", cat)
		}
		if cat = must[api.Category](t)(c.UpdateCategory(ctx, cat.ID, api.CategoryPatch{IncludeInDownload: ptr("include")})); cat.IncludeInDownload != "include" || cat.IncludeInUpdate != "exclude" {
			t.Fatalf("patched category = %+v", cat)
		}
		for _, p := range []api.CategoryPatch{{IncludeInUpdate: ptr("never")}, {IncludeInDownload: ptr("never")}} {
			if _, err := c.UpdateCategory(ctx, cat.ID, p); !client.IsCode(err, api.CodeInvalid) {
				t.Fatalf("bad inclusion: %v", err)
			}
		}
		if cats := must[[]api.Category](t)(c.Categories(ctx)); len(cats) != 4 || !slices.ContainsFunc(cats, func(c api.Category) bool {
			return c.ID == cat.ID && c.IncludeInUpdate == "exclude" && c.IncludeInDownload == "include"
		}) {
			t.Fatalf("categories = %+v", cats)
		}

		if login == nil {
			return
		}
		must[api.User](t)(c.CreateUser(ctx, api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}))
		r := connect()
		must[api.Session](t)(r.Login(ctx, "reader", "reader-pass"))
		if _, err := r.ServerSettings(ctx); !client.IsCode(err, api.CodeForbidden) {
			t.Fatalf("user reads server settings: %v", err)
		}
		if _, err := r.UpdateServerSettings(ctx, api.ServerSettingsPatch{DownloadsAtOnce: ptr(1)}); !client.IsCode(err, api.CodeForbidden) {
			t.Fatalf("user changes server settings: %v", err)
		}
		if _, err := r.VerifyDownloads(ctx); !client.IsCode(err, api.CodeForbidden) {
			t.Fatalf("user verifies downloads: %v", err)
		}
		if theirs := must[api.UserSettings](t)(r.Settings(ctx)); !theirs.UpdateSkipUnread || theirs.UpdateDefaultCategory != "unset" {
			t.Fatalf("another user's settings leaked: %+v", theirs)
		}
	})
}

// noCrossOriginRedirect mirrors sukimi-desktop's CheckRedirect policy:
// follow up to 10 same-origin redirects, and return http.ErrUseLastResponse
// on cross-origin redirects or redirect loops so Bearer tokens are not leaked.
func noCrossOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return http.ErrUseLastResponse
	}
	if len(via) > 0 {
		prev := via[0].URL
		if req.URL.Scheme != prev.Scheme || req.URL.Host != prev.Host {
			return http.ErrUseLastResponse
		}
	}
	return nil
}

func TestClientRejects3xxRedirects(t *testing.T) {
	t.Parallel()
	const redirectHTML = "<html><body>Redirecting to SSO...</body></html>"
	const rawLocation = "https://alice:topsecret@sso.example/login?next=/api&token=secret-tok#frag"

	newRedirectClient := func(t *testing.T, handler http.HandlerFunc) *client.Client {
		t.Helper()
		ts := httptest.NewServer(handler)
		t.Cleanup(ts.Close)
		hc := ts.Client()
		hc.CheckRedirect = noCrossOriginRedirect
		c := client.New(ts.URL, hc)
		c.SetSession(api.Session{AccessToken: "fictional-token", ExpiresIn: 3600})
		return c
	}

	assertRedirectError := func(t *testing.T, err error, wantStatus int) *client.Error {
		t.Helper()
		if err == nil {
			t.Fatalf("got nil error, want *client.Error with status %d", wantStatus)
		}
		var ce *client.Error
		if !errors.As(err, &ce) {
			t.Fatalf("got error %T (%v), want *client.Error", err, err)
		}
		if ce.Status != wantStatus {
			t.Fatalf("status = %d, want %d (err = %v)", ce.Status, wantStatus, ce)
		}
		if ce.Code != api.CodeInternal {
			t.Fatalf("code = %q, want %q (err = %v)", ce.Code, api.CodeInternal, ce)
		}
		for _, leaked := range []string{"token=", "secret-tok", "topsecret", "alice", "next=", "#frag", "<html>", "Redirecting to SSO"} {
			if strings.Contains(ce.Message, leaked) {
				t.Fatalf("message %q leaked %q", ce.Message, leaked)
			}
		}
		return ce
	}

	t.Run("no-body writes reject 302/303/307/308", func(t *testing.T) {
		for _, status := range []int{http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				c := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Location", rawLocation)
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, redirectHTML)
				})
				ctx := context.Background()

				ce := assertRedirectError(t, c.AddToLibrary(ctx, 42), status)
				if !strings.Contains(ce.Message, "https://sso.example/login") {
					t.Fatalf("AddToLibrary message = %q, want sanitized target", ce.Message)
				}

				ce = assertRedirectError(t, c.DeleteServerBackup(ctx, "fictional.zip"), status)
				if !strings.Contains(ce.Message, "https://sso.example/login") {
					t.Fatalf("DeleteServerBackup message = %q, want sanitized target", ce.Message)
				}
			})
		}
	})

	t.Run("json read returns client.Error instead of json.SyntaxError", func(t *testing.T) {
		c := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", rawLocation)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusFound)
			_, _ = io.WriteString(w, redirectHTML)
		})
		_, err := c.Info(context.Background())
		ce := assertRedirectError(t, err, http.StatusFound)
		if !strings.Contains(ce.Message, "https://sso.example/login") {
			t.Fatalf("Info message = %q, want sanitized target", ce.Message)
		}
	})

	t.Run("DownloadServerBackup writes zero bytes on 302", func(t *testing.T) {
		c := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", rawLocation)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusFound)
			_, _ = io.WriteString(w, redirectHTML)
		})
		var dst bytes.Buffer
		err := c.DownloadServerBackup(context.Background(), "fictional.zip", &dst)
		assertRedirectError(t, err, http.StatusFound)
		if dst.Len() != 0 {
			t.Fatalf("DownloadServerBackup wrote %d bytes (%q), want 0", dst.Len(), dst.String())
		}
	})

	t.Run("Events rejects 302", func(t *testing.T) {
		c := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", rawLocation)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusFound)
			_, _ = io.WriteString(w, redirectHTML)
		})
		ch, err := c.Events(context.Background())
		assertRedirectError(t, err, http.StatusFound)
		if ch != nil {
			t.Fatalf("Events returned non-nil channel on 302")
		}
	})

	t.Run("Open 304 exemption and 302 rejection", func(t *testing.T) {
		c := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/pages/cached":
				w.WriteHeader(http.StatusNotModified)
			case "/api/v1/pages/redirected":
				w.Header().Set("Location", rawLocation)
				w.WriteHeader(http.StatusFound)
				_, _ = io.WriteString(w, redirectHTML)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		ctx := context.Background()

		// With etag, 304 is allowed and passed through.
		resp, err := c.Open(ctx, "/api/v1/pages/cached", `"etag-1"`)
		if err != nil {
			t.Fatalf("Open with etag on 304: unexpected err %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotModified {
			t.Fatalf("Open with etag status = %d, want 304", resp.StatusCode)
		}

		// Without etag, 304 is rejected as *client.Error.
		resp, err = c.Open(ctx, "/api/v1/pages/cached", "")
		if resp != nil {
			resp.Body.Close()
			t.Fatalf("Open without etag on 304 returned non-nil resp")
		}
		assertRedirectError(t, err, http.StatusNotModified)

		// 302 is rejected regardless of etag.
		for _, etag := range []string{"", `"etag-1"`} {
			resp, err := c.Open(ctx, "/api/v1/pages/redirected", etag)
			if resp != nil {
				resp.Body.Close()
				t.Fatalf("Open(etag=%q) on 302 returned non-nil resp", etag)
			}
			assertRedirectError(t, err, http.StatusFound)
		}
	})

	t.Run("Location edge cases fall back safely without panic", func(t *testing.T) {
		cases := []struct {
			name     string
			status   int
			location string
			wantMsg  string
		}{
			{name: "missing", status: http.StatusFound, location: "", wantMsg: "unexpected redirect (Found)"},
			{name: "malformed", status: http.StatusMultipleChoices, location: "://bad url", wantMsg: "unexpected redirect (Multiple Choices)"},
			{name: "query-only", status: http.StatusFound, location: "?token=secret-tok", wantMsg: "unexpected redirect (Found)"},
			{name: "relative-path", status: http.StatusFound, location: "/sso/login?token=secret-tok#frag", wantMsg: "unexpected redirect to /sso/login"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
					if tc.location != "" {
						w.Header().Set("Location", tc.location)
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, redirectHTML)
				})
				ce := assertRedirectError(t, c.AddToLibrary(context.Background(), 42), tc.status)
				if ce.Message != tc.wantMsg {
					t.Fatalf("message = %q, want %q", ce.Message, tc.wantMsg)
				}
			})
		}
	})
}
