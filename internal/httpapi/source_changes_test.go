package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestSharedMangaChangeIncludesUnfavoritedWorkMembers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	var adminUser, readerUser api.User
	e.want(200, "GET", "/api/v1/me", admin, nil, &adminUser)
	e.want(200, "GET", "/api/v1/me", reader, nil, &readerUser)
	favorite, _ := e.seedManga("shared favorite", 0)
	linked, _ := e.seedManga("unfavorited edition", 0)
	unrelated, _ := e.seedManga("another edition", 0)
	for _, token := range []string{admin, reader} {
		e.want(204, "PUT", "/api/v1/library/"+itoa(favorite), token, nil, nil)
	}
	e.want(200, "POST", "/api/v1/works", admin, api.SaveWork{
		PrimaryMangaID: favorite, MangaIDs: []int64{favorite, linked},
	}, nil)
	e.want(200, "POST", "/api/v1/works", reader, api.SaveWork{
		PrimaryMangaID: favorite, MangaIDs: []int64{favorite, unrelated},
	}, nil)
	adminEvents, readerEvents := e.sse(admin), e.sse(reader)
	changed := []model.MangaID{model.MangaID(linked), model.MangaID(favorite), model.MangaID(favorite)}
	e.s.sharedMangaChanged(changed)

	for _, sub := range []struct {
		events <-chan api.Event
		user   api.User
		want   []int64
	}{
		{adminEvents, adminUser, []int64{favorite, linked}},
		{readerEvents, readerUser, []int64{favorite}},
	} {
		const marker = "test-catalog-changes-complete"
		e.s.bus.Publish(model.UserID(sub.user.ID), api.Event{Type: marker})
		select {
		case ev := <-sub.events:
			if ev.Type != api.EventManga || ev.Changed == nil || !slices.Equal(ev.Changed.MangaIDs, sub.want) {
				t.Fatalf("%s change = %+v, want changed manga %v", sub.user.Name, ev, sub.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not receive a manga change", sub.user.Name)
		}
		select {
		case ev := <-sub.events:
			if ev.Type != marker {
				t.Fatalf("%s received an extra event: %+v", sub.user.Name, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not receive the marker event", sub.user.Name)
		}
	}

	byUser, err := e.db.CatalogMangaAudience(t.Context(), changed)
	if err != nil {
		t.Fatal(err)
	}
	if len(byUser) != 2 || !slices.Equal(byUser[model.UserID(adminUser.ID)], []model.MangaID{model.MangaID(favorite), model.MangaID(linked)}) ||
		!slices.Equal(byUser[model.UserID(readerUser.ID)], []model.MangaID{model.MangaID(favorite)}) {
		t.Fatalf("catalog manga audience = %v", byUser)
	}

	// Non-nil empty slice must not query or publish any event.
	e.s.sharedMangaChanged([]model.MangaID{})
	if got := collectMangaEvents(t, e.s, model.UserID(adminUser.ID), adminEvents); len(got) != 0 {
		t.Fatalf("empty sharedMangaChanged emitted %+v", got)
	}
}

func requireGenericChange(t *testing.T, stream <-chan api.Event, typ string) {
	t.Helper()
	select {
	case ev := <-stream:
		if ev.Type != typ || ev.Changed == nil || len(ev.Changed.MangaIDs) != 0 {
			t.Fatalf("event = %+v, want a generic %s change", ev, typ)
		}
	default:
		t.Fatalf("missing %s change", typ)
	}
}

func TestSharedMangaChangeLookupFailureInvalidatesWithoutIDs(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	first, dropFirst := e.s.bus.Subscribe(1)
	second, dropSecond := e.s.bus.Subscribe(2)
	defer dropFirst()
	defer dropSecond()
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	e.s.sharedMangaChanged([]model.MangaID{12})
	requireGenericChange(t, first, api.EventManga)
	requireGenericChange(t, second, api.EventManga)
}

func TestInstalledPluginInvalidatesSourceCatalog(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	first, dropFirst := e.s.bus.Subscribe(1)
	second, dropSecond := e.s.bus.Subscribe(2)
	defer dropFirst()
	defer dropSecond()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/upload", nil)
	w := httptest.NewRecorder()
	if err := e.s.writeInstalled(w, req, http.StatusCreated, sources.Installed{}); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d", w.Code)
	}
	requireGenericChange(t, first, api.EventSources)
	requireGenericChange(t, second, api.EventSources)
}

func newDownloadsEnv(t *testing.T) (*env, string) {
	t.Helper()
	dlDir := filepath.Join(t.TempDir(), "downloads")
	var mgr *sources.Manager
	e := newEnv(t, func(cfg *Config) {
		rt, err := plugin.NewRuntime(context.Background(), plugin.Config{CacheDir: filepath.Join(t.TempDir(), "wasm-cache")})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close(context.Background()) })
		mgr, err = sources.New(sources.Config{
			DB:        cfg.DB,
			Runtime:   rt,
			Dir:       filepath.Join(t.TempDir(), "plugins"),
			Downloads: dlDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(mgr.Close)
		cfg.Sources = mgr
	})
	return e, dlDir
}

func seedFinishedDownload(t *testing.T, db *store.DB, dlDir string, chapterID int64, file string) {
	t.Helper()
	ctx := context.Background()
	cid := model.ChapterID(chapterID)
	if err := os.WriteFile(filepath.Join(dlDir, file), []byte("synthetic-cbz-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueDownloads(ctx, []model.ChapterID{cid}); err != nil {
		t.Fatal(err)
	}
	ok, err := db.StartDownload(ctx, cid)
	if err != nil || !ok {
		t.Fatalf("StartDownload(%d) = %v, %v", cid, ok, err)
	}
	ok, err = db.FinishDownload(ctx, cid, file, 1, int64(len("synthetic-cbz-data")))
	if err != nil || !ok {
		t.Fatalf("FinishDownload(%d) = %v, %v", cid, ok, err)
	}
}

func collectMangaEvents(t *testing.T, s *server, uid model.UserID, stream <-chan api.Event) []api.Event {
	t.Helper()
	const marker = "test-download-delete-marker"
	s.bus.Publish(uid, api.Event{Type: marker})
	var out []api.Event
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-stream:
			if ev.Type == marker {
				return out
			}
			if ev.Type == api.EventManga {
				out = append(out, ev)
			}
		case <-deadline:
			t.Fatalf("user %d did not receive marker event", uid)
		}
	}
}

func TestDeleteReadDownloadsWorkMemberAudienceAndFallback(t *testing.T) {
	t.Parallel()
	e, dlDir := newDownloadsEnv(t)
	admin, reader := e.twoUsers()
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "bystander", Password: "bystander-pass", Role: "user"}, nil)
	bystander := e.login("bystander", "bystander-pass").AccessToken

	var adminUser, readerUser, bystanderUser api.User
	e.want(200, "GET", "/api/v1/me", admin, nil, &adminUser)
	e.want(200, "GET", "/api/v1/me", reader, nil, &readerUser)
	e.want(200, "GET", "/api/v1/me", bystander, nil, &bystanderUser)

	primary, _ := e.seedManga("synthetic primary edition", 1)
	linked, linkedChapters := e.seedManga("synthetic work-member edition", 2)

	// Admin has only primary in library_entry, and links linked via work_member.
	e.want(204, "PUT", "/api/v1/library/"+itoa(primary), admin, nil, nil)
	e.want(200, "POST", "/api/v1/works", admin, api.SaveWork{
		PrimaryMangaID: primary, MangaIDs: []int64{primary, linked},
	}, nil)
	// Reader follows linked directly.
	e.want(204, "PUT", "/api/v1/library/"+itoa(linked), reader, nil, nil)

	// Both admin and reader opt into DeleteAfterRead.
	for _, tok := range []string{admin, reader} {
		e.want(200, "PATCH", "/api/v1/me/settings", tok, api.UserSettingsPatch{DeleteAfterRead: ptr(true)}, nil)
	}

	// Admin has already read both chapters of linked.
	readAt := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	e.want(200, "PATCH", "/api/v1/chapters/state", admin, api.PatchChapters{
		ChapterIDs: linkedChapters, Read: ptr(true), ReadAt: &readAt,
	}, nil)

	// Only chapter 0 is downloaded; chapter 1 is not downloaded.
	seedFinishedDownload(t, e.db, dlDir, linkedChapters[0], "linked-ch0.cbz")

	adminEvents := e.sse(admin)
	readerEvents := e.sse(reader)
	bystanderEvents := e.sse(bystander)

	// Reader finishes chapter 0 -> triggers deleteReadDownloads for the shared download.
	later := readAt.Add(time.Minute)
	e.want(200, "PATCH", "/api/v1/chapters/state", reader, api.PatchChapters{
		ChapterIDs: linkedChapters[:1], Read: ptr(true), ReadAt: &later,
	}, nil)

	adminManga := collectMangaEvents(t, e.s, model.UserID(adminUser.ID), adminEvents)
	if len(adminManga) != 1 || adminManga[0].Changed == nil || !slices.Equal(adminManga[0].Changed.MangaIDs, []int64{linked}) {
		t.Fatalf("work_member recipient manga events = %+v, want one event for [%d]", adminManga, linked)
	}
	readerManga := collectMangaEvents(t, e.s, model.UserID(readerUser.ID), readerEvents)
	if len(readerManga) != 1 || readerManga[0].Changed == nil || !slices.Equal(readerManga[0].Changed.MangaIDs, []int64{linked}) {
		t.Fatalf("triggering reader manga events = %+v, want exactly one event for [%d] (not duplicated)", readerManga, linked)
	}
	bystanderManga := collectMangaEvents(t, e.s, model.UserID(bystanderUser.ID), bystanderEvents)
	if len(bystanderManga) != 0 {
		t.Fatalf("bystander received unexpected manga events: %+v", bystanderManga)
	}

	// Reader finishes undownloaded chapter 1 -> no download deleted, so work_member recipient gets no EventManga.
	later2 := later.Add(time.Minute)
	e.want(200, "PATCH", "/api/v1/chapters/state", reader, api.PatchChapters{
		ChapterIDs: linkedChapters[1:2], Read: ptr(true), ReadAt: &later2,
	}, nil)
	if got := collectMangaEvents(t, e.s, model.UserID(adminUser.ID), adminEvents); len(got) != 0 {
		t.Fatalf("work_member recipient received manga events when nothing was deleted: %+v", got)
	}
	_ = collectMangaEvents(t, e.s, model.UserID(readerUser.ID), readerEvents)

	// Lookup failure fallback: seed another finished download, replace s.DB with a closed DB
	// so Sources.DeleteReadDownloads succeeds while CatalogMangaAudience fails.
	seedFinishedDownload(t, e.db, dlDir, linkedChapters[0], "linked-ch0-retry.cbz")
	closedDB, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := closedDB.Close(); err != nil {
		t.Fatal(err)
	}
	origDB := e.s.DB
	e.s.DB = closedDB
	defer func() { e.s.DB = origDB }()

	e.s.deleteReadDownloads(context.Background(), model.UserID(readerUser.ID), []model.ChapterID{model.ChapterID(linkedChapters[0])})

	adminFallback := collectMangaEvents(t, e.s, model.UserID(adminUser.ID), adminEvents)
	if len(adminFallback) != 1 || adminFallback[0].Changed == nil || len(adminFallback[0].Changed.MangaIDs) != 0 {
		t.Fatalf("fallback admin manga events = %+v, want one generic EventManga without IDs", adminFallback)
	}
	bystanderFallback := collectMangaEvents(t, e.s, model.UserID(bystanderUser.ID), bystanderEvents)
	if len(bystanderFallback) != 1 || bystanderFallback[0].Changed == nil || len(bystanderFallback[0].Changed.MangaIDs) != 0 {
		t.Fatalf("fallback bystander manga events = %+v, want one generic EventManga without IDs", bystanderFallback)
	}
}

func TestDeleteDownloadsBroadcastsToFullAudience(t *testing.T) {
	t.Parallel()
	e, dlDir := newDownloadsEnv(t)
	admin, direct := e.twoUsers()
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "workmember", Password: "workmember-pass", Role: "user"}, nil)
	workMember := e.login("workmember", "workmember-pass").AccessToken
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "bystander", Password: "bystander-pass", Role: "user"}, nil)
	bystander := e.login("bystander", "bystander-pass").AccessToken

	var adminUser, directUser, workMemberUser, bystanderUser api.User
	e.want(200, "GET", "/api/v1/me", admin, nil, &adminUser)
	e.want(200, "GET", "/api/v1/me", direct, nil, &directUser)
	e.want(200, "GET", "/api/v1/me", workMember, nil, &workMemberUser)
	e.want(200, "GET", "/api/v1/me", bystander, nil, &bystanderUser)

	primary, _ := e.seedManga("synthetic work primary", 1)
	downloadedManga, downloadedChapters := e.seedManga("synthetic downloaded manga", 1)
	undownloadedManga, undownloadedChapters := e.seedManga("synthetic undownloaded manga", 1)

	// Admin and directUser follow both manga directly.
	for _, tok := range []string{admin, direct} {
		e.want(204, "PUT", "/api/v1/library/"+itoa(downloadedManga), tok, nil, nil)
		e.want(204, "PUT", "/api/v1/library/"+itoa(undownloadedManga), tok, nil, nil)
	}
	// workMemberUser follows only primary directly and links downloadedManga via work_member.
	e.want(204, "PUT", "/api/v1/library/"+itoa(primary), workMember, nil, nil)
	e.want(200, "POST", "/api/v1/works", workMember, api.SaveWork{
		PrimaryMangaID: primary, MangaIDs: []int64{primary, downloadedManga},
	}, nil)

	seedFinishedDownload(t, e.db, dlDir, downloadedChapters[0], "dl-ch0.cbz")

	adminDevice1 := e.sse(admin)
	adminDevice2 := e.sse(admin)
	directEvents := e.sse(direct)
	workMemberEvents := e.sse(workMember)
	bystanderEvents := e.sse(bystander)

	// Admin deletes one downloaded chapter and one undownloaded chapter in the same request.
	var resp api.DownloadsDeleted
	e.want(200, "POST", "/api/v1/downloads/delete", admin, api.DownloadRequest{
		ChapterIDs: []int64{downloadedChapters[0], undownloadedChapters[0]},
	}, &resp)
	if len(resp.Manga) != 2 {
		t.Fatalf("DownloadsDeleted.Manga = %+v, want 2 manga entries", resp.Manga)
	}

	for _, sub := range []struct {
		name   string
		uid    model.UserID
		events <-chan api.Event
		want   []int64
	}{
		{"admin device 1", model.UserID(adminUser.ID), adminDevice1, []int64{downloadedManga}},
		{"admin device 2", model.UserID(adminUser.ID), adminDevice2, []int64{downloadedManga}},
		{"direct follower", model.UserID(directUser.ID), directEvents, []int64{downloadedManga}},
		{"work_member follower", model.UserID(workMemberUser.ID), workMemberEvents, []int64{downloadedManga}},
	} {
		got := collectMangaEvents(t, e.s, sub.uid, sub.events)
		if len(got) != 1 || got[0].Changed == nil || !slices.Equal(got[0].Changed.MangaIDs, sub.want) {
			t.Fatalf("%s manga events = %+v, want one event for %v", sub.name, got, sub.want)
		}
	}
	if got := collectMangaEvents(t, e.s, model.UserID(bystanderUser.ID), bystanderEvents); len(got) != 0 {
		t.Fatalf("bystander received unexpected manga events: %+v", got)
	}

	// Deleting only an undownloaded chapter must not publish any EventManga.
	e.want(200, "POST", "/api/v1/downloads/delete", admin, api.DownloadRequest{
		ChapterIDs: []int64{undownloadedChapters[0]},
	}, &resp)
	for _, sub := range []struct {
		name   string
		uid    model.UserID
		events <-chan api.Event
	}{
		{"admin device 1", model.UserID(adminUser.ID), adminDevice1},
		{"direct follower", model.UserID(directUser.ID), directEvents},
		{"work_member follower", model.UserID(workMemberUser.ID), workMemberEvents},
		{"bystander", model.UserID(bystanderUser.ID), bystanderEvents},
	} {
		if got := collectMangaEvents(t, e.s, sub.uid, sub.events); len(got) != 0 {
			t.Fatalf("%s received manga events when no download was deleted: %+v", sub.name, got)
		}
	}
}

func TestVerifyDownloadsBroadcastsReloadAndMangaAudience(t *testing.T) {
	t.Parallel()
	e, dlDir := newDownloadsEnv(t)
	admin, direct := e.twoUsers()
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "workmember", Password: "workmember-pass", Role: "user"}, nil)
	workMember := e.login("workmember", "workmember-pass").AccessToken
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "bystander", Password: "bystander-pass", Role: "user"}, nil)
	bystander := e.login("bystander", "bystander-pass").AccessToken

	var adminUser, directUser, workMemberUser, bystanderUser api.User
	e.want(200, "GET", "/api/v1/me", admin, nil, &adminUser)
	e.want(200, "GET", "/api/v1/me", direct, nil, &directUser)
	e.want(200, "GET", "/api/v1/me", workMember, nil, &workMemberUser)
	e.want(200, "GET", "/api/v1/me", bystander, nil, &bystanderUser)

	primary, _ := e.seedManga("synthetic verify primary", 1)
	mangaA, chaptersA := e.seedManga("synthetic verify manga A", 1)
	_, chaptersB := e.seedManga("synthetic verify manga B", 1)

	// admin and direct follow mangaA directly; workMember links mangaA via work_member.
	for _, tok := range []string{admin, direct} {
		e.want(204, "PUT", "/api/v1/library/"+itoa(mangaA), tok, nil, nil)
	}
	e.want(204, "PUT", "/api/v1/library/"+itoa(primary), workMember, nil, nil)
	e.want(200, "POST", "/api/v1/works", workMember, api.SaveWork{
		PrimaryMangaID: primary, MangaIDs: []int64{primary, mangaA},
	}, nil)

	// Seed two damaged downloads (synthetic non-zip payloads). mangaA's chapter is
	// queued first so it is requeued before cancellation hits chapter 2 (mangaB).
	seedFinishedDownload(t, e.db, dlDir, chaptersA[0], "verify-a-ch0.cbz")
	seedFinishedDownload(t, e.db, dlDir, chaptersB[0], "verify-b-ch0.cbz")

	// Pause downloader so we observe the VerifyDownloads reload signal cleanly without
	// unrelated plugin-missing download failures racing the SSE stream.
	if err := e.s.Sources.PauseDownloads(); err != nil {
		t.Fatal(err)
	}

	adminEvents := e.sse(admin)
	directEvents := e.sse(direct)
	workMemberEvents := e.sse(workMember)
	bystanderEvents := e.sse(bystander)

	// Deterministically cancel the verify job after chapter 1 (mangaA) has been
	// requeued and progress(1, 2) fires for chapter 2 (mangaB).
	e.s.jobs.ProgressInterval = 0
	origOnChange := e.s.jobs.OnChange
	atSecond := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	e.s.jobs.OnChange = func(j jobs.Job) {
		if origOnChange != nil {
			origOnChange(j)
		}
		if j.Kind == jobDownloadsVerify && j.State == jobs.Running && j.Done == 1 && j.Total == 2 {
			once.Do(func() {
				close(atSecond)
				select {
				case <-resume:
				case <-time.After(5 * time.Second):
				}
			})
		}
	}

	var job api.Job
	e.want(202, "POST", "/api/v1/downloads/verify", admin, struct{}{}, &job)

	select {
	case <-atSecond:
	case <-time.After(5 * time.Second):
		t.Fatal("verify job did not reach second chapter")
	}

	closeDone := make(chan struct{})
	go func() {
		e.s.jobs.Close()
		close(closeDone)
	}()
	// Wait until jobs.Close() has cancelled its context before letting progress(1, 2) return.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := e.s.jobs.Start(jobs.Everyone, "verify-cancel-probe", func(context.Context, func(int, int)) (any, error) {
			return nil, nil
		}); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("jobs.Close did not cancel manager context in time")
		}
		time.Sleep(time.Millisecond)
	}
	close(resume)
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("jobs.Close did not finish in time")
	}

	collectVerifyEvents := func(uid model.UserID, stream <-chan api.Event) (reloads int, manga []api.Event) {
		t.Helper()
		const marker = "test-verify-downloads-marker"
		e.s.bus.Publish(uid, api.Event{Type: marker})
		timer := time.After(5 * time.Second)
		for {
			select {
			case ev := <-stream:
				switch ev.Type {
				case marker:
					return reloads, manga
				case api.EventDownload:
					if ev.Download != nil && ev.Download.ChapterID == 0 {
						reloads++
					}
				case api.EventManga:
					manga = append(manga, ev)
				}
			case <-timer:
				t.Fatalf("user %d did not receive marker event", uid)
			}
		}
	}

	for _, sub := range []struct {
		name   string
		uid    model.UserID
		events <-chan api.Event
		want   []int64
	}{
		{"admin", model.UserID(adminUser.ID), adminEvents, []int64{mangaA}},
		{"direct follower", model.UserID(directUser.ID), directEvents, []int64{mangaA}},
		{"work_member follower", model.UserID(workMemberUser.ID), workMemberEvents, []int64{mangaA}},
		{"bystander", model.UserID(bystanderUser.ID), bystanderEvents, nil},
	} {
		reloads, mangaEvs := collectVerifyEvents(sub.uid, sub.events)
		if reloads == 0 {
			t.Fatalf("%s did not receive EventDownload queue reload signal", sub.name)
		}
		if sub.want == nil {
			if len(mangaEvs) != 0 {
				t.Fatalf("%s received unexpected EventManga: %+v", sub.name, mangaEvs)
			}
			continue
		}
		if len(mangaEvs) != 1 || mangaEvs[0].Changed == nil || !slices.Equal(mangaEvs[0].Changed.MangaIDs, sub.want) {
			t.Fatalf("%s manga events = %+v, want one event for %v", sub.name, mangaEvs, sub.want)
		}
	}
}

func TestForgetMissingDownloadsOverAPI(t *testing.T) {
	t.Parallel()
	e, dlDir := newDownloadsEnv(t)
	admin, reader := e.twoUsers()
	_, chs := e.seedManga("Synthetic Missing Manga", 1)
	seedFinishedDownload(t, e.db, dlDir, chs[0], "missing-ch0.cbz")
	if err := os.RemoveAll(dlDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Sources.VerifyDownloads(t.Context(), func(int, int) {}); err == nil {
		t.Fatal("verified without files")
	}
	var st api.Downloader
	e.want(200, "GET", "/api/v1/downloader", reader, nil, &st)
	if !st.FilesMissing || !st.Paused {
		t.Fatalf("state = %+v", st)
	}
	e.want(409, "PUT", "/api/v1/downloader", reader, api.DownloaderChange{Paused: false}, nil)
	e.want(403, "POST", "/api/v1/downloads/forget-missing", reader, struct{}{}, nil)
	events, drop := e.s.bus.Subscribe(99)
	defer drop()
	var out api.DownloadsForgotten
	e.want(200, "POST", "/api/v1/downloads/forget-missing", admin, struct{}{}, &out)
	if out.Forgotten != 1 {
		t.Fatalf("forgot %+v", out)
	}
	for {
		select {
		case ev := <-events:
			if ev.Type != api.EventDownloader {
				continue
			}
			if ev.Downloader.FilesMissing || ev.Downloader.Paused {
				t.Fatalf("event = %+v", ev.Downloader)
			}
			return
		case <-time.After(10 * time.Second):
			t.Fatal("no downloader event")
		}
	}
}

func TestForgetMissingDownloadsOverAPIOrphanQuota(t *testing.T) {
	t.Parallel()
	const orphanSize = 1024
	e, dlDir := newDownloadsEnv(t)
	admin, reader := e.twoUsers()
	mangaID, _ := e.seedManga("Synthetic Orphan Quota Manga", 0)

	old := model.ChapterInfo{URL: "/api-orphan-old", Name: "Chapter 1", Number: 1}
	keep := model.ChapterInfo{URL: "/api-orphan-keep", Name: "Chapter 1", Number: 1}
	res, err := e.db.SyncChapters(t.Context(), model.MangaID(mangaID), []model.ChapterInfo{old, keep})
	if err != nil || len(res.IDs) != 2 {
		t.Fatalf("sync chapters: %+v, %v", res, err)
	}
	if _, err := e.db.EnqueueDownloads(t.Context(), res.IDs); err != nil {
		t.Fatal(err)
	}
	for i, f := range []struct {
		name string
		size int64
	}{
		{"api-orphan.cbz", orphanSize},
		{"api-keep.cbz", 64},
	} {
		if err := os.WriteFile(filepath.Join(dlDir, f.name), make([]byte, f.size), 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := e.db.StartDownload(t.Context(), res.IDs[i]); !ok || err != nil {
			t.Fatalf("start %s: %v, %v", f.name, ok, err)
		}
		if ok, err := e.db.FinishDownload(t.Context(), res.IDs[i], f.name, 1, f.size); !ok || err != nil {
			t.Fatalf("finish %s: %v, %v", f.name, ok, err)
		}
	}
	if res, err := e.db.SyncChapters(t.Context(), model.MangaID(mangaID), []model.ChapterInfo{keep}); err != nil || res.Transferred != 1 {
		t.Fatalf("merge chapters: %+v, %v", res, err)
	}

	e.s.Sources.SetDownloadsMax(orphanSize)
	deadline := time.Now().Add(5 * time.Second)
	for !e.s.Sources.DownloadsFull() {
		if time.Now().After(deadline) {
			t.Fatal("downloader did not become full")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := os.RemoveAll(dlDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Sources.VerifyDownloads(t.Context(), func(int, int) {}); err == nil {
		t.Fatal("verified without files")
	}

	var st api.Downloader
	e.want(200, "GET", "/api/v1/downloader", reader, nil, &st)
	if !st.FilesMissing || !st.Paused || !st.Full {
		t.Fatalf("state before forget = %+v; want FilesMissing=true, Paused=true, Full=true", st)
	}

	events, drop := e.s.bus.Subscribe(99)
	defer drop()
	var out api.DownloadsForgotten
	e.want(200, "POST", "/api/v1/downloads/forget-missing", admin, struct{}{}, &out)
	if out.Forgotten != 1 {
		t.Fatalf("forgot = %+v; want 1", out)
	}

	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Type != api.EventDownloader || ev.Downloader == nil {
				continue
			}
			if ev.Downloader.FilesMissing || ev.Downloader.Paused {
				t.Fatalf("unexpected held downloader event = %+v", ev.Downloader)
			}
			if !ev.Downloader.Full {
				if orphans, err := e.db.DownloadOrphans(t.Context()); err != nil || len(orphans) != 0 {
					t.Fatalf("orphans after forget = %v, %v; want empty", orphans, err)
				}
				if used, err := e.db.DownloadedBytes(t.Context()); err != nil || used != 0 {
					t.Fatalf("DownloadedBytes after forget = %d, %v; want 0", used, err)
				}
				e.want(200, "GET", "/api/v1/downloader", reader, nil, &st)
				if st.FilesMissing || st.Paused || st.Full {
					t.Fatalf("state after forget = %+v; want all false", st)
				}
				return
			}
		case <-timeout:
			t.Fatal("timed out waiting for EventDownloader with Full=false")
		}
	}
}

func TestDownloadDoneNotifiesMangaAudienceAndIsolatesNonCompletion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	startedCancel := make(chan struct{})
	canceledFetch := make(chan struct{})
	var startOnce, cancelOnce sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("GET api.fiction.test/list", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":"1","title":"Synthetic Downloaded Series","cover":"https://img.fiction.test/cover.png"}]}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"1","title":"Synthetic Downloaded Series","cover":"https://img.fiction.test/cover.png"}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"chapters":[{"id":"c-ok","name":"Chapter 1"},{"id":"c-fail","name":"Chapter 2"},{"id":"c-cancel","name":"Chapter 3"}]}`)
	})
	mux.HandleFunc("GET api.fiction.test/chapter/c-ok", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"images":["https://img.fiction.test/ok-0.png","https://img.fiction.test/ok-1.png"]}`)
	})
	mux.HandleFunc("GET api.fiction.test/chapter/c-fail", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"images":["https://img.fiction.test/fail-0.png"]}`)
	})
	mux.HandleFunc("GET api.fiction.test/chapter/c-cancel", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"images":["https://img.fiction.test/cancel-0.png"]}`)
	})
	mux.HandleFunc("GET img.fiction.test/{file}", func(w http.ResponseWriter, r *http.Request) {
		file := r.PathValue("file")
		switch file {
		case "fail-0.png":
			http.Error(w, "synthetic upstream failure", http.StatusInternalServerError)
			return
		case "cancel-0.png":
			startOnce.Do(func() { close(startedCancel) })
			<-r.Context().Done()
			cancelOnce.Do(func() { close(canceledFetch) })
			return
		default:
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n" + file))
		}
	})

	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:    plugintest.CacheDir(t),
		SharedCache: true,
		Transport:   plugintest.Site(t, mux),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	dir := t.TempDir()
	var mgr *sources.Manager
	e := newEnv(t, func(cfg *Config) {
		var merr error
		mgr, merr = sources.New(sources.Config{
			DB:              cfg.DB,
			Runtime:         rt,
			Dir:             filepath.Join(dir, "plugins"),
			Downloads:       filepath.Join(dir, "downloads"),
			DownloadRetries: []time.Duration{},
		})
		if merr != nil {
			t.Fatal(merr)
		}
		t.Cleanup(mgr.Close)
		cfg.Sources = mgr
	})

	if _, err := mgr.InstallFile(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs, err := e.db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var srcID model.SourceID
	for _, s := range srcs {
		if s.Key == "fiction" {
			srcID = s.ID
			break
		}
	}
	if srcID == 0 {
		t.Fatal("fiction source not installed")
	}
	list, _, err := mgr.Browse(ctx, srcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(list) != 1 {
		t.Fatalf("Browse = %+v, %v", list, err)
	}
	targetManga := int64(list[0].ID)
	if _, err := mgr.Refresh(ctx, list[0].ID); err != nil {
		t.Fatal(err)
	}
	chs, err := e.db.Chapters(ctx, list[0].ID)
	if err != nil || len(chs) != 3 {
		t.Fatalf("Chapters = %+v, %v", chs, err)
	}
	chByName := map[string]int64{}
	for _, ch := range chs {
		chByName[ch.Name] = int64(ch.ID)
	}
	chOK, chFail, chCancel := chByName["Chapter 1"], chByName["Chapter 2"], chByName["Chapter 3"]
	if chOK == 0 || chFail == 0 || chCancel == 0 {
		t.Fatalf("unexpected chapter map: %+v", chByName)
	}

	admin, reader := e.twoUsers()
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "bystander", Password: "bystander-pass", Role: "user"}, nil)
	bystander := e.login("bystander", "bystander-pass").AccessToken

	var adminUser, readerUser, bystanderUser api.User
	e.want(200, "GET", "/api/v1/me", admin, nil, &adminUser)
	e.want(200, "GET", "/api/v1/me", reader, nil, &readerUser)
	e.want(200, "GET", "/api/v1/me", bystander, nil, &bystanderUser)

	primary, _ := e.seedManga("synthetic work primary", 1)

	// reader directly follows targetManga.
	e.want(204, "PUT", "/api/v1/library/"+itoa(targetManga), reader, nil, nil)
	// admin directly follows primary and links targetManga via work_member.
	e.want(204, "PUT", "/api/v1/library/"+itoa(primary), admin, nil, nil)
	e.want(200, "POST", "/api/v1/works", admin, api.SaveWork{
		PrimaryMangaID: primary,
		MangaIDs:       []int64{primary, targetManga},
	}, nil)

	adminEvents := e.sse(admin)
	readerEvents := e.sse(reader)
	bystanderEvents := e.sse(bystander)

	// 1. Successful download: both reader (direct) and admin (work_member) must
	// receive EventManga with [targetManga]; bystander must receive 0 EventManga.
	e.want(200, "POST", "/api/v1/downloads", reader, api.DownloadRequest{
		ChapterIDs: []int64{chOK},
	}, nil)

	waitDoneAndManga := func(name string, stream <-chan api.Event) []api.Event {
		t.Helper()
		var gotDone bool
		var mangaEvs []api.Event
		deadline := time.After(5 * time.Second)
		for !gotDone || len(mangaEvs) == 0 {
			select {
			case ev := <-stream:
				switch ev.Type {
				case api.EventDownload:
					if ev.Download != nil && ev.Download.ChapterID == chOK && ev.Download.State == string(store.DownloadDone) {
						gotDone = true
					}
				case api.EventManga:
					mangaEvs = append(mangaEvs, ev)
				}
			case <-deadline:
				t.Fatalf("%s timed out waiting for download done (%t) and EventManga (%+v)", name, gotDone, mangaEvs)
			}
		}
		return mangaEvs
	}

	readerManga := waitDoneAndManga("reader", readerEvents)
	// Immediately after receiving EventManga, reader queries library and manga detail
	// and must observe committed downloadedCount=1 and Chapter.Downloaded=true.
	var lib api.Library
	e.want(200, "GET", "/api/v1/library", reader, nil, &lib)
	if len(lib.Entries) != 1 || lib.Entries[0].Manga.ID != targetManga || lib.Entries[0].DownloadedCount != 1 {
		t.Fatalf("reader library after EventManga = %+v, want manga %d with downloadedCount=1", lib.Entries, targetManga)
	}
	var detail api.MangaDetail
	e.want(200, "GET", "/api/v1/manga/"+itoa(targetManga), reader, nil, &detail)
	var sawDownloaded bool
	for _, ch := range detail.Chapters {
		if ch.ID == chOK {
			sawDownloaded = ch.Downloaded
		}
	}
	if !sawDownloaded {
		t.Fatalf("chapter %d downloaded = false after EventManga; chapters = %+v", chOK, detail.Chapters)
	}

	adminManga := waitDoneAndManga("admin", adminEvents)
	readerManga = append(readerManga, collectMangaEvents(t, e.s, model.UserID(readerUser.ID), readerEvents)...)
	adminManga = append(adminManga, collectMangaEvents(t, e.s, model.UserID(adminUser.ID), adminEvents)...)
	bystanderManga := collectMangaEvents(t, e.s, model.UserID(bystanderUser.ID), bystanderEvents)

	for _, got := range []struct {
		name string
		evs  []api.Event
	}{
		{"reader", readerManga},
		{"admin", adminManga},
	} {
		if len(got.evs) != 1 || got.evs[0].Changed == nil || !slices.Equal(got.evs[0].Changed.MangaIDs, []int64{targetManga}) {
			t.Fatalf("%s manga events = %+v, want 1 event for [%d]", got.name, got.evs, targetManga)
		}
	}
	if len(bystanderManga) != 0 {
		t.Fatalf("bystander received unexpected manga events on download done: %+v", bystanderManga)
	}

	// 2. Failed download (err != nil, finished == false): must emit 0 EventManga.
	e.want(200, "POST", "/api/v1/downloads", reader, api.DownloadRequest{
		ChapterIDs: []int64{chFail},
	}, nil)
	waitFailed := func(name string, uid model.UserID, stream <-chan api.Event) []api.Event {
		t.Helper()
		var mangaEvs []api.Event
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-stream:
				switch ev.Type {
				case api.EventDownload:
					if ev.Download != nil && ev.Download.ChapterID == chFail && ev.Download.State == string(store.DownloadFailed) {
						return append(mangaEvs, collectMangaEvents(t, e.s, uid, stream)...)
					}
				case api.EventManga:
					mangaEvs = append(mangaEvs, ev)
				}
			case <-deadline:
				t.Fatalf("%s timed out waiting for failed download event", name)
			}
		}
	}
	for _, sub := range []struct {
		name   string
		uid    model.UserID
		events <-chan api.Event
	}{
		{"reader", model.UserID(readerUser.ID), readerEvents},
		{"admin", model.UserID(adminUser.ID), adminEvents},
		{"bystander", model.UserID(bystanderUser.ID), bystanderEvents},
	} {
		if got := waitFailed(sub.name, sub.uid, sub.events); len(got) != 0 {
			t.Fatalf("%s received unexpected EventManga on failed download: %+v", sub.name, got)
		}
	}

	// 3. Cancelled download while in flight (finished == false): must emit 0 EventManga.
	e.want(200, "POST", "/api/v1/downloads", reader, api.DownloadRequest{
		ChapterIDs: []int64{chCancel},
	}, nil)
	select {
	case <-startedCancel:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancellable download to start")
	}
	e.want(204, "POST", "/api/v1/downloads/cancel", reader, api.DownloadRequest{
		ChapterIDs: []int64{chCancel},
	}, nil)
	select {
	case <-canceledFetch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancelled download fetch to abort")
	}
	// Wait until the cancelled chapter is no longer in the queue so the worker has settled.
	waitDeadline := time.Now().Add(5 * time.Second)
	for {
		var q []api.Download
		e.want(200, "GET", "/api/v1/downloads", reader, nil, &q)
		found := false
		for _, item := range q {
			if item.ChapterID == chCancel {
				found = true
				break
			}
		}
		if !found {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatalf("cancelled chapter %d still in queue: %+v", chCancel, q)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, sub := range []struct {
		name   string
		uid    model.UserID
		events <-chan api.Event
	}{
		{"reader", model.UserID(readerUser.ID), readerEvents},
		{"admin", model.UserID(adminUser.ID), adminEvents},
		{"bystander", model.UserID(bystanderUser.ID), bystanderEvents},
	} {
		if got := collectMangaEvents(t, e.s, sub.uid, sub.events); len(got) != 0 {
			t.Fatalf("%s received unexpected EventManga on cancelled download: %+v", sub.name, got)
		}
	}
}
