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
		if n > 1 && len(b.Categories) != 1 {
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
	if err != nil || cov != (SyncYomiCoverage{Manga: 1, Categories: 1}) {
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
