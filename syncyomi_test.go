package shiki

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

const syncCaps = `{"version":2,"features":["known-fields","deletions"],"knownFields":{"kinds":["manga","history","chapter"]}}`

func syncServer(t *testing.T, dir string) *Server {
	t.Helper()
	s, err := New(t.Context(), Options{DataDir: dir, Embedded: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestSyncYomiRoundTrip(t *testing.T) {
	ctx := t.Context()
	source := mihon.Manga{Source: 73, URL: "42", Title: "Fiction", Favorite: true, Categories: []int64{3},
		Chapters: []mihon.Chapter{{URL: "42/1", Name: "First", LastPageRead: 7, Bookmark: true, Unknown: mihon.SetSyncVersion(nil, "chapter", 4, 1700000000, "")}},
		History:  []mihon.History{{URL: "42/1", LastRead: 1700000000123}}}
	remote := mihon.SyncBackup{Backup: mihon.Backup{Manga: []mihon.Manga{source}, Categories: []mihon.Category{{Name: "Space", Order: 3, Unknown: mihon.SetSyncVersion(nil, "category", 3, 1700000000, "54")}}}}
	var calls atomic.Int32
	var device string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, syncCaps)
			return
		}
		n := calls.Add(1)
		b, err := mihon.DecodeSync(r.Body, 1<<20)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if n == 1 {
			device = r.Header.Get("X-Device-ID")
		}
		if r.Header.Get("X-Device-ID") != device || device == "" {
			t.Error("device changed")
		}
		full := r.Header.Get("X-Sync-Full") == "true"
		if full != (n == 1 || n == 4 || n == 6) {
			t.Errorf("request %d full=%v", n, full)
		}
		if n > 1 && len(b.Categories) != 4 {
			t.Error("missing category")
		}
		w.Header().Set("X-Sync-Cursor", "12")
		switch n {
		case 1:
			if len(b.Manga) != 0 {
				t.Error("expected empty initial upload")
			}
		case 2, 5:
			if len(b.Manga) != 0 {
				t.Error("echoed unchanged manga")
			}
			if n == 5 {
				w.Header().Set("X-Sync-Full-Requested", "true")
				return
			}
		case 3, 4, 6:
			if len(b.Manga) != 1 || len(b.Manga[0].Chapters) != 1 {
				t.Error("missing concurrent edit")
				return
			}
			c := b.Manga[0].Chapters[0]
			v, _, _ := mihon.SyncVersion(c.Unknown, "chapter")
			if c.LastPageRead != 2 || c.Bookmark || v != 5 {
				t.Errorf("wrong local edit page=%d book=%v version=%d", c.LastPageRead, c.Bookmark, v)
			}
			if n == 3 {
				// Server committed but the response was lost.
				w.Header().Set("Content-Length", "32")
				w.Write([]byte{1})
				return
			}
			remote.Backup = b.Backup
		default:
			t.Error("unexpected request")
		}
		if err = mihon.EncodeSync(w, &remote); err != nil {
			t.Error(err)
		}
	}))
	defer ts.Close()
	s := syncServer(t, t.TempDir())
	cfg := SyncYomiConfig{URL: ts.URL, Token: "fictional"}
	if err := s.SyncYomi(ctx, cfg, nil); !errors.Is(err, ErrSyncYomiConsent) || calls.Load() != 0 {
		t.Fatal("missing consent gate")
	}
	cfg.Confirm = true
	if err := s.SyncYomi(ctx, cfg, nil); err != nil {
		t.Fatal(err)
	}
	cfg.Confirm = false
	cov, err := s.PreviewSyncYomi(ctx)
	if err != nil || cov != (SyncYomiCoverage{Manga: 1, Categories: 4}) {
		t.Fatal(cov, err)
	}
	uid := s.syncHost.user
	lib, err := s.db.Library(ctx, uid)
	if err != nil || len(lib) != 1 || len(lib[0].Categories) != 1 {
		t.Fatal("membership", err)
	}
	states, err := s.db.ChapterStates(ctx, uid, lib[0].MangaID)
	if err != nil || len(states) != 1 {
		t.Fatal(err)
	}
	var chapter model.ChapterID
	for id, st := range states {
		chapter = id
		if st.LastPage != 7 || !st.Bookmarked || st.LastReadAt.UnixMilli() != 1700000000123 {
			t.Fatal("bad first restore")
		}
	}
	var phases []string
	err = s.SyncYomi(ctx, cfg, func(phase string) {
		phases = append(phases, phase)
		if phase == "apply" {
			page, bookmark := 2, false
			if e := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{chapter}, store.StatePatch{LastPage: &page, Bookmarked: &bookmark}); e != nil {
				t.Fatal(e)
			}
		}
	})
	if err != nil || !slices.Equal(phases, []string{"probe", "prepare", "merge", "apply"}) {
		t.Fatal(err, phases)
	}
	if err = s.SyncYomi(ctx, cfg, nil); err == nil {
		t.Fatal("acknowledged truncated merge")
	}
	for range 2 {
		if err = s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 6 {
		t.Fatal("missing full retry")
	}
	cfg.Token = "other"
	if err = s.SyncYomi(ctx, cfg, nil); !errors.Is(err, ErrSyncYomiConsent) {
		t.Fatal(err)
	}
}

func TestSyncYomiCancel(t *testing.T) {
	s := syncServer(t, t.TempDir())
	started := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer ts.Close()
	cfg := SyncYomiConfig{URL: ts.URL, Token: "fiction", Confirm: true}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.SyncYomi(ctx, cfg, nil) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !errors.Is(s.SyncYomi(ctx, cfg, nil), ErrSyncYomiBusy) {
		t.Fatal("overlapping sync")
	}
	if _, err := s.db.CreateCategory(ctx, s.syncHost.user, "Offline"); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestSyncYomiRetriesInFlightPluginNormalize(t *testing.T) {
	ctx := t.Context()
	s := syncServer(t, t.TempDir())
	uid := s.syncHost.user

	if _, err := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-e2e-norm", Version: "1.0.0"}, []store.PluginSource{{
		Key:      "site-e2e-norm",
		Name:     "Site E2E Norm",
		MihonIDs: []int64{100},
	}}); err != nil {
		t.Fatal(err)
	}
	foreignSrc, err := s.db.ResolveMihonSource(ctx, 200, "Foreign 200")
	if err != nil {
		t.Fatal(err)
	}
	manga, err := s.db.AddBrowsedManga(ctx, foreignSrc, []model.MangaInfo{{URL: "/comic/e2e", Title: "E2E"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.AddToLibrary(ctx, uid, manga[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.SyncChapters(ctx, manga[0].ID, []model.ChapterInfo{{URL: "/ch/1", Name: "Ch 1", Number: 1}}); err != nil {
		t.Fatal(err)
	}
	chs, err := s.db.Chapters(ctx, manga[0].ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("Chapters = %v, %v", chs, err)
	}
	unread, unbookmarked, page0 := false, false, 0
	if err := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{chs[0].ID}, store.StatePatch{
		Read:       &unread,
		Bookmarked: &unbookmarked,
		LastPage:   &page0,
	}); err != nil {
		t.Fatal(err)
	}

	remoteUpdate := mihon.SyncBackup{
		Backup: mihon.Backup{
			Manga: []mihon.Manga{{
				Source:   100,
				URL:      "/comic/e2e",
				Title:    "E2E",
				Favorite: true,
				Unknown:  mihon.SetSyncVersion(nil, "manga", 1, 1700000000, ""),
				Chapters: []mihon.Chapter{{
					URL:          "/ch/1",
					Name:         "Ch 1",
					Read:         true,
					Bookmark:     true,
					LastPageRead: 25,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, 1700000100, ""),
				}},
			}},
		},
	}

	var mergeCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, syncCaps)
			return
		}
		n := mergeCalls.Add(1)
		b, err := mihon.DecodeSync(r.Body, 1<<20)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		switch n {
		case 1:
			w.Header().Set("X-Sync-Cursor", "1")
			if err := mihon.EncodeSync(w, &mihon.SyncBackup{}); err != nil {
				t.Error(err)
			}
		case 2:
			w.Header().Set("X-Sync-Cursor", "2")
			if err := mihon.EncodeSync(w, &remoteUpdate); err != nil {
				t.Error(err)
			}
		case 3:
			if r.Header.Get("X-Sync-Full") != "true" || r.Header.Get("X-Sync-Cursor") != "0" {
				t.Errorf("retry headers full=%q cursor=%q, want true, 0", r.Header.Get("X-Sync-Full"), r.Header.Get("X-Sync-Cursor"))
			}
			w.Header().Set("X-Sync-Cursor", "2")
			if err := mihon.EncodeSync(w, &remoteUpdate); err != nil {
				t.Error(err)
			}
		case 4:
			for _, m := range b.Manga {
				if len(m.Chapters) > 0 {
					t.Errorf("post-recovery sync unexpectedly re-emitted chapters: %+v", m.Chapters)
				}
			}
			w.Header().Set("X-Sync-Cursor", "2")
			if err := mihon.EncodeSync(w, &mihon.SyncBackup{}); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected merge call %d", n)
		}
	}))
	defer ts.Close()

	cfg := SyncYomiConfig{URL: ts.URL, Token: "fictional-norm", Confirm: true}
	// Round 1 establishes baseline under 200|.
	if err := s.SyncYomi(ctx, cfg, nil); err != nil {
		t.Fatalf("Round 1 SyncYomi failed: %v", err)
	}
	cfg.Confirm = false

	// Round 2: while CommitSync is about to run, plugin upgrade normalizes 200 -> 100.
	// Server.SyncYomi must transparently retry once and persist remote progress.
	var phases []string
	var upgraded bool
	err = s.SyncYomi(ctx, cfg, func(phase string) {
		phases = append(phases, phase)
		if phase == "apply" && !upgraded {
			upgraded = true
			if _, e := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-e2e-norm", Version: "2.0.0"}, []store.PluginSource{{
				Key:      "site-e2e-norm",
				Name:     "Site E2E Norm",
				MihonIDs: []int64{100, 200},
			}}); e != nil {
				t.Fatal(e)
			}
		}
	})
	if err != nil {
		t.Fatalf("Round 2 SyncYomi failed: %v", err)
	}
	wantPhases := []string{"probe", "prepare", "merge", "apply", "prepare", "merge", "apply"}
	if !slices.Equal(phases, wantPhases) {
		t.Fatalf("phases = %v, want %v", phases, wantPhases)
	}

	states, err := s.db.ChapterStates(ctx, uid, manga[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if st := states[chs[0].ID]; !st.Read || !st.Bookmarked || st.LastPage != 25 {
		t.Fatalf("local chapter state after transparent retry = %+v, want Read=true Bookmarked=true LastPage=25", st)
	}

	// Round 3 must be clean and idempotent (no rollback).
	if err := s.SyncYomi(ctx, cfg, nil); err != nil {
		t.Fatalf("Round 3 SyncYomi failed: %v", err)
	}
	if got := mergeCalls.Load(); got != 4 {
		t.Fatalf("mergeCalls = %d, want 4", got)
	}
}

func TestSyncYomiBoundedRetryOnPersistentConflict(t *testing.T) {
	ctx := t.Context()
	s := syncServer(t, t.TempDir())
	uid := s.syncHost.user

	var mergeCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, syncCaps)
			return
		}
		mergeCalls.Add(1)
		w.Header().Set("X-Sync-Cursor", "1")
		if err := mihon.EncodeSync(w, &mihon.SyncBackup{}); err != nil {
			t.Error(err)
		}
	}))
	defer ts.Close()

	cfg := SyncYomiConfig{URL: ts.URL, Token: "fictional-bounded", Confirm: true}
	var applyCount int
	err := s.SyncYomi(ctx, cfg, func(phase string) {
		if phase == "apply" {
			applyCount++
			// Create a new category before CommitSync on every attempt to trigger ErrSyncConflict.
			name := "ConflictCat1"
			if applyCount > 1 {
				name = "ConflictCat2"
			}
			if _, e := s.db.CreateCategory(ctx, uid, name); e != nil {
				t.Fatal(e)
			}
		}
	})
	if err == nil {
		t.Fatal("expected SyncYomi to fail after bounded retries on persistent conflict")
	}
	if err.Error() != "syncyomi: local transaction failed" {
		t.Fatalf("err = %q, want %q", err.Error(), "syncyomi: local transaction failed")
	}
	if got := mergeCalls.Load(); got != 2 {
		t.Fatalf("mergeCalls = %d, want 2 (bounded retry)", got)
	}
}
