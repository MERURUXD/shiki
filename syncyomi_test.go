package shiki

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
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

type v191Manga struct {
	data         mihon.Manga
	ver          int64
	mod          int64
	deleted      bool
	seq          int64
	originDevice string
}

type v191Chapter struct {
	mangaKey     string
	data         mihon.Chapter
	ver          int64
	mod          int64
	deleted      bool
	seq          int64
	originDevice string
}

type v191History struct {
	mangaKey     string
	data         mihon.History
	mod          int64
	deleted      bool
	seq          int64
	originDevice string
}

type v191Category struct {
	data         mihon.Category
	ver          int64
	mod          int64
	deleted      bool
	seq          int64
	originDevice string
}

type v191MergeRecord struct {
	Full   bool
	Cursor int64
	Backup *mihon.SyncBackup
}

type v191Outcome int

const (
	v191Keep v191Outcome = iota
	v191Write
	v191Return
)

// syncYomiV191Server is an in-memory SyncYomi v1.9.1-equivalent server for tests.
// It mirrors SyncYomi v1.9.1 per-kind merge rules (internal/merge/merge.go:34-46,
// 81-166), tombstone writes (internal/database/syncstore.go:310-361), and Full vs
// Delta response rendering (internal/sync/merge.go:336-355, 920-952).
type syncYomiV191Server struct {
	mu         sync.Mutex
	cursor     int64
	now        func() int64
	manga      map[string]v191Manga
	chapters   map[string]v191Chapter
	history    map[string]v191History
	categories map[string]v191Category
	merges     []v191MergeRecord
	httpServer *httptest.Server
}

func newSyncYomiV191Server(t *testing.T) *syncYomiV191Server {
	t.Helper()
	srv := &syncYomiV191Server{
		now:        func() int64 { return time.Now().Unix() },
		manga:      map[string]v191Manga{},
		chapters:   map[string]v191Chapter{},
		history:    map[string]v191History{},
		categories: map[string]v191Category{},
	}
	srv.httpServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/capabilities"):
			_, _ = io.WriteString(w, syncCaps)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deletions"):
			srv.handleDeletions(t, w, r)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/merge"):
			srv.handleMerge(t, w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.httpServer.Close)
	return srv
}

func v191NormalizeTimestamp(ts int64) int64 {
	const epochMilliThreshold = 100_000_000_000
	if ts >= epochMilliThreshold {
		return ts / 1000
	}
	return ts
}

func v191TombstoneTime(at, now int64) int64 {
	if at == 0 {
		return now
	}
	return min(at, now)
}

func v191Tiebreak(inMod, curMod int64, sameContent, returnFullTie bool) v191Outcome {
	if sameContent {
		return v191Keep
	}
	switch {
	case inMod > curMod:
		return v191Write
	case inMod < curMod, returnFullTie:
		return v191Return
	default:
		return v191Keep
	}
}

// v191MergeVersioned mirrors SyncYomi v1.9.1 internal/merge/merge.go:127-152
// (KindManga, KindChapter, KindHistory). For a deleted item, either a higher
// Version OR a newer ModifiedAt allows writing (resurrection).
func v191MergeVersioned(inVer, inMod int64, exists bool, curVer, curMod int64, curDeleted, sameContent bool) v191Outcome {
	switch {
	case !exists:
		return v191Write
	case curDeleted:
		if inVer > curVer || inMod > curMod {
			return v191Write
		}
		return v191Return
	case inVer > curVer:
		return v191Write
	case inVer < curVer:
		return v191Return
	default:
		return v191Tiebreak(inMod, curMod, sameContent, false)
	}
}

// v191MergeByVersion mirrors SyncYomi v1.9.1 internal/merge/merge.go:100-118
// (KindCategory with returnFullTie=false, custom kinds with returnFullTie=true).
// For a deleted item, ONLY a strictly higher Version allows writing.
func v191MergeByVersion(inVer, inMod int64, exists bool, curVer, curMod int64, curDeleted, sameContent, returnFullTie bool) v191Outcome {
	switch {
	case !exists:
		return v191Write
	case curDeleted:
		if inVer > curVer {
			return v191Write
		}
		return v191Return
	case inVer > curVer:
		return v191Write
	case inVer < curVer:
		return v191Return
	default:
		return v191Tiebreak(inMod, curMod, sameContent, returnFullTie)
	}
}

func v191SameManga(a, b mihon.Manga) bool {
	return a.Source == b.Source && a.URL == b.URL && a.Title == b.Title &&
		a.Favorite == b.Favorite && a.DateAdded == b.DateAdded &&
		slices.Equal(a.Categories, b.Categories)
}

func v191SameChapter(a, b mihon.Chapter) bool {
	return a.URL == b.URL && a.Name == b.Name &&
		a.Read == b.Read && a.Bookmark == b.Bookmark && a.LastPageRead == b.LastPageRead
}

func v191SameHistory(a, b mihon.History) bool {
	return a.URL == b.URL && a.LastRead == b.LastRead && a.ReadDuration == b.ReadDuration
}

func v191SameCategory(a, b mihon.Category) bool {
	return a.Name == b.Name && a.Order == b.Order && a.Flags == b.Flags
}

func v191MangaKey(source int64, url string) string {
	return strconv.FormatInt(source, 10) + "|" + url
}

func v191ChildKey(source int64, mangaURL, chapterURL string) string {
	return v191MangaKey(source, mangaURL) + "\x1f" + chapterURL
}

type v191ReturnSet struct {
	manga      map[string]bool
	chapters   map[string]bool
	history    map[string]bool
	categories map[string]bool
}

func newV191ReturnSet() *v191ReturnSet {
	return &v191ReturnSet{
		manga:      map[string]bool{},
		chapters:   map[string]bool{},
		history:    map[string]bool{},
		categories: map[string]bool{},
	}
}

func (srv *syncYomiV191Server) applyDeletionsLocked(items []mihon.Deletion, device string) int {
	now := srv.now()
	newSeq := srv.cursor + 1
	applied := 0
	for _, d := range items {
		at := v191NormalizeTimestamp(d.At)
		switch d.Kind {
		case "manga":
			cur, ok := srv.manga[d.Key]
			if !ok || cur.deleted {
				continue
			}
			tombAt := v191TombstoneTime(at, now)
			if at != 0 && cur.mod > tombAt {
				continue
			}
			cur.deleted = true
			cur.mod = tombAt
			cur.seq = newSeq
			cur.originDevice = device
			srv.manga[d.Key] = cur
			applied++
		case "chapter":
			cur, ok := srv.chapters[d.Key]
			if !ok || cur.deleted {
				continue
			}
			tombAt := v191TombstoneTime(at, now)
			if at != 0 && cur.mod > tombAt {
				continue
			}
			cur.deleted = true
			cur.mod = tombAt
			cur.seq = newSeq
			cur.originDevice = device
			srv.chapters[d.Key] = cur
			applied++
		case "history":
			cur, ok := srv.history[d.Key]
			if !ok || cur.deleted {
				continue
			}
			tombAt := v191TombstoneTime(at, now)
			if at != 0 && cur.mod > tombAt {
				continue
			}
			cur.deleted = true
			cur.mod = tombAt
			cur.seq = newSeq
			cur.originDevice = device
			srv.history[d.Key] = cur
			applied++
		case "category":
			key := d.Key
			cur, ok := srv.categories[key]
			if !ok {
				if name, cut := strings.CutPrefix(key, "name:"); cut {
					for ck, sc := range srv.categories {
						if sc.data.Name == name {
							key, cur, ok = ck, sc, true
							break
						}
					}
				}
			}
			if !ok || cur.deleted {
				continue
			}
			tombAt := v191TombstoneTime(at, now)
			if at != 0 && cur.mod > tombAt {
				continue
			}
			cur.deleted = true
			cur.mod = tombAt
			cur.seq = newSeq
			cur.originDevice = device
			srv.categories[key] = cur
			applied++
		}
	}
	if applied > 0 {
		srv.cursor = newSeq
	}
	return applied
}

func (srv *syncYomiV191Server) mergeBackupLocked(b *mihon.SyncBackup, device string) *v191ReturnSet {
	ret := newV191ReturnSet()
	newSeq := srv.cursor + 1
	wrote := false

	for _, c := range b.Categories {
		v, mod, uid := mihon.SyncVersion(c.Unknown, "category")
		mod = v191NormalizeTimestamp(mod)
		key := "name:" + c.Name
		if uid != "" {
			key = "uid:" + uid
		}
		cur, ok := srv.categories[key]
		if !ok && c.Name != "" {
			for ck, sc := range srv.categories {
				if sc.data.Name == c.Name {
					key, cur, ok = ck, sc, true
					break
				}
			}
		}
		switch v191MergeByVersion(v, mod, ok, cur.ver, cur.mod, cur.deleted, ok && v191SameCategory(c, cur.data), false) {
		case v191Write:
			srv.categories[key] = v191Category{data: c, ver: v, mod: mod, seq: newSeq, originDevice: device}
			wrote = true
		case v191Return:
			ret.categories[key] = true
		}
	}
	for _, m := range b.Manga {
		mk := v191MangaKey(m.Source, m.URL)
		mv, mmod, _ := mihon.SyncVersion(m.Unknown, "manga")
		mmod = v191NormalizeTimestamp(mmod)
		mCopy := m
		mCopy.Chapters = nil
		mCopy.History = nil
		curM, okM := srv.manga[mk]
		switch v191MergeVersioned(mv, mmod, okM, curM.ver, curM.mod, curM.deleted, okM && v191SameManga(mCopy, curM.data)) {
		case v191Write:
			srv.manga[mk] = v191Manga{data: mCopy, ver: mv, mod: mmod, seq: newSeq, originDevice: device}
			wrote = true
		case v191Return:
			ret.manga[mk] = true
		}
		for _, ch := range m.Chapters {
			ck := v191ChildKey(m.Source, m.URL, ch.URL)
			cv, cmod, _ := mihon.SyncVersion(ch.Unknown, "chapter")
			cmod = v191NormalizeTimestamp(cmod)
			curC, okC := srv.chapters[ck]
			switch v191MergeVersioned(cv, cmod, okC, curC.ver, curC.mod, curC.deleted, okC && v191SameChapter(ch, curC.data)) {
			case v191Write:
				srv.chapters[ck] = v191Chapter{mangaKey: mk, data: ch, ver: cv, mod: cmod, seq: newSeq, originDevice: device}
				wrote = true
			case v191Return:
				ret.chapters[ck] = true
			}
		}
		for _, h := range m.History {
			hk := v191ChildKey(m.Source, m.URL, h.URL)
			hmod := v191NormalizeTimestamp(h.LastRead)
			curH, okH := srv.history[hk]
			switch v191MergeVersioned(0, hmod, okH, 0, curH.mod, curH.deleted, okH && v191SameHistory(h, curH.data)) {
			case v191Write:
				srv.history[hk] = v191History{mangaKey: mk, data: h, mod: hmod, seq: newSeq, originDevice: device}
				wrote = true
			case v191Return:
				ret.history[hk] = true
			}
		}
	}
	if wrote {
		srv.cursor = newSeq
	}
	return ret
}

func (srv *syncYomiV191Server) handleDeletions(t *testing.T, w http.ResponseWriter, r *http.Request) {
	var body struct {
		Items []mihon.Deletion `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("decode deletions: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	device := r.Header.Get("X-Device-ID")
	srv.mu.Lock()
	applied := srv.applyDeletionsLocked(body.Items, device)
	srv.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Acknowledged int `json:"acknowledged"`
		Applied      int `json:"applied"`
	}{Acknowledged: len(body.Items), Applied: applied})
}

func (srv *syncYomiV191Server) handleMerge(t *testing.T, w http.ResponseWriter, r *http.Request) {
	reqCursor, err := strconv.ParseInt(r.Header.Get("X-Sync-Cursor"), 10, 64)
	if err != nil {
		t.Errorf("bad X-Sync-Cursor %q: %v", r.Header.Get("X-Sync-Cursor"), err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	full := r.Header.Get("X-Sync-Full") == "true" || reqCursor == 0
	device := r.Header.Get("X-Device-ID")
	b, err := mihon.DecodeSync(r.Body, 4<<20)
	if err != nil {
		t.Errorf("decode merge body: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()

	srv.merges = append(srv.merges, v191MergeRecord{Full: full, Cursor: reqCursor, Backup: b})
	ret := srv.mergeBackupLocked(b, device)

	resp := &mihon.SyncBackup{}
	var dels []mihon.Deletion
	if full {
		// SyncYomi v1.9.1 internal/sync/merge.go:341-346: full sync renders all
		// live items and includes ONLY returnedTombstones(applied) in Deletions.
		mangaByKey := map[string]*mihon.Manga{}
		for mk, sm := range srv.manga {
			if !sm.deleted {
				cp := sm.data
				mangaByKey[mk] = &cp
			}
		}
		for _, sc := range srv.chapters {
			if !sc.deleted {
				if m, ok := mangaByKey[sc.mangaKey]; ok {
					m.Chapters = append(m.Chapters, sc.data)
				}
			}
		}
		for _, sh := range srv.history {
			if !sh.deleted {
				if m, ok := mangaByKey[sh.mangaKey]; ok {
					m.History = append(m.History, sh.data)
				}
			}
		}
		mangaKeys := make([]string, 0, len(mangaByKey))
		for mk := range mangaByKey {
			mangaKeys = append(mangaKeys, mk)
		}
		slices.Sort(mangaKeys)
		for _, mk := range mangaKeys {
			resp.Manga = append(resp.Manga, *mangaByKey[mk])
		}
		catKeys := make([]string, 0, len(srv.categories))
		for ck, sc := range srv.categories {
			if !sc.deleted {
				catKeys = append(catKeys, ck)
			}
		}
		slices.Sort(catKeys)
		for _, ck := range catKeys {
			resp.Categories = append(resp.Categories, srv.categories[ck].data)
		}
		for mk := range ret.manga {
			if sm, ok := srv.manga[mk]; ok && sm.deleted {
				dels = append(dels, mihon.Deletion{Kind: "manga", Key: mk, At: sm.mod})
			}
		}
		for ck := range ret.chapters {
			if sc, ok := srv.chapters[ck]; ok && sc.deleted {
				dels = append(dels, mihon.Deletion{Kind: "chapter", Key: ck, At: sc.mod})
			}
		}
		for hk := range ret.history {
			if sh, ok := srv.history[hk]; ok && sh.deleted {
				dels = append(dels, mihon.Deletion{Kind: "history", Key: hk, At: sh.mod})
			}
		}
		for ck := range ret.categories {
			if sc, ok := srv.categories[ck]; ok && sc.deleted {
				dels = append(dels, mihon.Deletion{Kind: "category", Key: ck, At: sc.mod})
			}
		}
	} else {
		// SyncYomi v1.9.1 internal/sync/merge.go:920-952 & itemset.go:64-107:
		// delta includes items with seq > reqCursor (origin_device != device,
		// except categories) plus ReturnKeys, then completes manga families.
		wantManga := map[string]bool{}
		wantChapters := map[string]bool{}
		wantHistory := map[string]bool{}
		wantCategories := map[string]bool{}
		for mk, sm := range srv.manga {
			if (sm.seq > reqCursor && sm.originDevice != device) || ret.manga[mk] {
				wantManga[mk] = true
			}
		}
		for ck, sc := range srv.chapters {
			if (sc.seq > reqCursor && sc.originDevice != device) || ret.chapters[ck] {
				wantChapters[ck] = true
				wantManga[sc.mangaKey] = true
			}
		}
		for hk, sh := range srv.history {
			if (sh.seq > reqCursor && sh.originDevice != device) || ret.history[hk] {
				wantHistory[hk] = true
				wantManga[sh.mangaKey] = true
			}
		}
		for ck, sc := range srv.categories {
			if sc.seq > reqCursor || ret.categories[ck] {
				wantCategories[ck] = true
			}
		}
		for ck, sc := range srv.chapters {
			if wantManga[sc.mangaKey] {
				wantChapters[ck] = true
			}
		}
		for hk, sh := range srv.history {
			if wantManga[sh.mangaKey] {
				wantHistory[hk] = true
			}
		}

		mangaByKey := map[string]*mihon.Manga{}
		for mk := range wantManga {
			sm, ok := srv.manga[mk]
			if !ok {
				continue
			}
			if sm.deleted {
				dels = append(dels, mihon.Deletion{Kind: "manga", Key: mk, At: sm.mod})
				continue
			}
			cp := sm.data
			mangaByKey[mk] = &cp
		}
		for ck := range wantChapters {
			sc, ok := srv.chapters[ck]
			if !ok {
				continue
			}
			if sc.deleted {
				dels = append(dels, mihon.Deletion{Kind: "chapter", Key: ck, At: sc.mod})
				continue
			}
			if m, ok := mangaByKey[sc.mangaKey]; ok {
				m.Chapters = append(m.Chapters, sc.data)
			}
		}
		for hk := range wantHistory {
			sh, ok := srv.history[hk]
			if !ok {
				continue
			}
			if sh.deleted {
				dels = append(dels, mihon.Deletion{Kind: "history", Key: hk, At: sh.mod})
				continue
			}
			if m, ok := mangaByKey[sh.mangaKey]; ok {
				m.History = append(m.History, sh.data)
			}
		}
		mangaKeys := make([]string, 0, len(mangaByKey))
		for mk := range mangaByKey {
			mangaKeys = append(mangaKeys, mk)
		}
		slices.Sort(mangaKeys)
		for _, mk := range mangaKeys {
			resp.Manga = append(resp.Manga, *mangaByKey[mk])
		}
		catKeys := make([]string, 0, len(wantCategories))
		for ck := range wantCategories {
			sc, ok := srv.categories[ck]
			if !ok {
				continue
			}
			if sc.deleted {
				dels = append(dels, mihon.Deletion{Kind: "category", Key: ck, At: sc.mod})
				continue
			}
			catKeys = append(catKeys, ck)
		}
		slices.Sort(catKeys)
		for _, ck := range catKeys {
			resp.Categories = append(resp.Categories, srv.categories[ck].data)
		}
	}
	slices.SortFunc(dels, func(a, b mihon.Deletion) int {
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(a.Key, b.Key)
	})
	resp.Deletions = dels

	w.Header().Set("X-Sync-Cursor", strconv.FormatInt(srv.cursor, 10))
	if err := mihon.EncodeSync(w, resp); err != nil {
		t.Errorf("encode merge response: %v", err)
	}
}

func (srv *syncYomiV191Server) seedRemoteManga(m mihon.Manga) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.mergeBackupLocked(&mihon.SyncBackup{Backup: mihon.Backup{Manga: []mihon.Manga{m}}}, "remote-seed")
}

func (srv *syncYomiV191Server) seedRemoteCategory(c mihon.Category) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.mergeBackupLocked(&mihon.SyncBackup{Backup: mihon.Backup{Categories: []mihon.Category{c}}}, "remote-seed")
}

func (srv *syncYomiV191Server) seedRemoteDeletion(d mihon.Deletion) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.applyDeletionsLocked([]mihon.Deletion{d}, "remote-seed")
}

func (srv *syncYomiV191Server) categoryRecord(key string) (v191Category, bool) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	c, ok := srv.categories[key]
	return c, ok
}

func (srv *syncYomiV191Server) chapter(key string) (v191Chapter, bool) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	c, ok := srv.chapters[key]
	return c, ok && !c.deleted
}

func (srv *syncYomiV191Server) chapterRecord(key string) (v191Chapter, bool) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	c, ok := srv.chapters[key]
	return c, ok
}

func (srv *syncYomiV191Server) historyRecord(key string) (v191History, bool) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	h, ok := srv.history[key]
	return h, ok
}

func (srv *syncYomiV191Server) mangaState(key string) (v191Manga, bool) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	m, ok := srv.manga[key]
	return m, ok && !m.deleted
}

func (srv *syncYomiV191Server) mergeRecords() []v191MergeRecord {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return slices.Clone(srv.merges)
}

func TestSyncYomiV191InFlightRemapMergeSemantics(t *testing.T) {
	setupRemapFixture := func(t *testing.T, pluginID, mangaURL string, initRead bool, initPage int) (*Server, model.UserID, model.MangaID, model.ChapterID, int64) {
		t.Helper()
		ctx := t.Context()
		s := syncServer(t, t.TempDir())
		uid := s.syncHost.user
		if _, err := s.db.InstallPlugin(ctx, store.PluginRecord{ID: pluginID, Version: "1.0.0"}, []store.PluginSource{{
			Key:      "site-" + pluginID,
			Name:     "Fictional Site " + pluginID,
			MihonIDs: []int64{100},
		}}); err != nil {
			t.Fatal(err)
		}
		foreignSrc, err := s.db.ResolveMihonSource(ctx, 200, "Fictional Foreign 200")
		if err != nil {
			t.Fatal(err)
		}
		manga, err := s.db.AddBrowsedManga(ctx, foreignSrc, []model.MangaInfo{{URL: mangaURL, Title: "Fictional Title"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.db.AddToLibrary(ctx, uid, manga[0].ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.SyncChapters(ctx, manga[0].ID, []model.ChapterInfo{{URL: "/ch/1", Name: "Chapter 1", Number: 1}}); err != nil {
			t.Fatal(err)
		}
		chs, err := s.db.Chapters(ctx, manga[0].ID)
		if err != nil || len(chs) != 1 {
			t.Fatalf("Chapters = %v, %v", chs, err)
		}
		unbookmarked := false
		if err := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{chs[0].ID}, store.StatePatch{
			Read:       &initRead,
			Bookmarked: &unbookmarked,
			LastPage:   &initPage,
		}); err != nil {
			t.Fatal(err)
		}
		return s, uid, manga[0].ID, chs[0].ID, time.Now().Unix()
	}

	t.Run("UnmodifiedLocalDoesNotOverwriteWinningRemoteHigherVersionEarlierTimestamp", func(t *testing.T) {
		ctx := t.Context()
		srv := newSyncYomiV191Server(t)
		s, uid, mangaID, chID, baseSec := setupRemapFixture(t, "p-v191-hv", "/fiction/starlight", false, 0)
		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-hv", Confirm: true}

		// Round 1 establishes baseline under 200|/fiction/starlight (Version=1, Modified=baseSec).
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		// Another fictional device advances canonical 100|/fiction/starlight ch /ch/1
		// to Version=2 with an EARLIER timestamp (baseSec-60) to verify remap does NOT
		// spuriously bump local Version 1->2 and win the timestamp tie-breaker.
		remoteMod := baseSec - 60
		srv.seedRemoteManga(mihon.Manga{
			Source:   100,
			URL:      "/fiction/starlight",
			Title:    "Fictional Title",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, remoteMod, ""),
			Chapters: []mihon.Chapter{{
				URL:          "/ch/1",
				Name:         "Chapter 1",
				Read:         true,
				Bookmark:     true,
				LastPageRead: 25,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, remoteMod, ""),
			}},
			History: []mihon.History{{
				URL:      "/ch/1",
				LastRead: remoteMod * 1000,
			}},
		})

		// Round 2: in-flight plugin upgrade claims 200 under 100 -> ErrSyncConflict -> Full retry.
		var upgraded bool
		if err := s.SyncYomi(ctx, cfg, func(phase string) {
			if phase == "apply" && !upgraded {
				upgraded = true
				if _, e := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-hv", Version: "2.0.0"}, []store.PluginSource{{
					Key:      "site-p-v191-hv",
					Name:     "Fictional Site p-v191-hv",
					MihonIDs: []int64{100, 200},
				}}); e != nil {
					t.Fatal(e)
				}
			}
		}); err != nil {
			t.Fatalf("Round 2 SyncYomi failed: %v", err)
		}

		// Verify server state was NOT overwritten by unmodified local unread progress.
		srvCh, ok := srv.chapter(v191ChildKey(100, "/fiction/starlight", "/ch/1"))
		if !ok || !srvCh.data.Read || !srvCh.data.Bookmark || srvCh.data.LastPageRead != 25 || srvCh.ver != 2 {
			t.Fatalf("server chapter after remap retry = %+v (ok=%v), want Read=true Bookmark=true LastPageRead=25 ver=2", srvCh, ok)
		}
		// Verify local SQLite converged to the winning remote progress.
		states, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[chID]; !st.Read || !st.Bookmarked || st.LastPage != 25 || st.LastReadAt.UnixMilli() != remoteMod*1000 {
			t.Fatalf("local chapter after remap retry = %+v, want Read=true Bookmarked=true LastPage=25 LastReadAt=%d", st, remoteMod*1000)
		}

		// Round 3 must NOT push back stale local progress.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		merges := srv.mergeRecords()
		if len(merges) != 4 {
			t.Fatalf("merge calls = %d, want 4", len(merges))
		}
		if !merges[2].Full || merges[2].Cursor != 0 {
			t.Fatalf("retry merge Full=%v Cursor=%d, want true, 0", merges[2].Full, merges[2].Cursor)
		}
		for _, m := range merges[2].Backup.Manga {
			if m.Source == 100 && m.URL == "/fiction/starlight" {
				if mv, _, _ := mihon.SyncVersion(m.Unknown, "manga"); mv != 1 {
					t.Fatalf("retry merge manga version = %d, want 1", mv)
				}
				for _, c := range m.Chapters {
					if c.URL == "/ch/1" {
						if cv, _, _ := mihon.SyncVersion(c.Unknown, "chapter"); cv != 1 {
							t.Fatalf("retry merge chapter version = %d, want 1", cv)
						}
					}
				}
			}
		}
		for _, m := range merges[3].Backup.Manga {
			if len(m.Chapters) > 0 || len(m.History) > 0 {
				t.Fatalf("Round 3 unexpectedly re-emitted progress: %+v", m)
			}
		}
		srvChAfter, _ := srv.chapter(v191ChildKey(100, "/fiction/starlight", "/ch/1"))
		if !srvChAfter.data.Read || !srvChAfter.data.Bookmark || srvChAfter.data.LastPageRead != 25 || srvChAfter.ver != 2 {
			t.Fatalf("server chapter after Round 3 = %+v, want Read=true Bookmark=true LastPageRead=25 ver=2", srvChAfter)
		}
	})

	t.Run("UnmodifiedLocalDoesNotOverwriteWinningRemoteSameVersionNewerTimestamp", func(t *testing.T) {
		ctx := t.Context()
		srv := newSyncYomiV191Server(t)
		s, uid, mangaID, chID, baseSec := setupRemapFixture(t, "p-v191-ts", "/fiction/comet", false, 0)
		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-ts", Confirm: true}

		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		// Remote has the SAME Version=1, but a strictly NEWER timestamp (baseSec+120).
		// Remap must keep local at Version=1 so remote wins the timestamp tie-breaker.
		remoteMod := baseSec + 120
		srv.seedRemoteManga(mihon.Manga{
			Source:   100,
			URL:      "/fiction/comet",
			Title:    "Fictional Title",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, remoteMod, ""),
			Chapters: []mihon.Chapter{{
				URL:          "/ch/1",
				Name:         "Chapter 1",
				Read:         true,
				Bookmark:     true,
				LastPageRead: 30,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 1, remoteMod, ""),
			}},
		})

		var upgraded bool
		if err := s.SyncYomi(ctx, cfg, func(phase string) {
			if phase == "apply" && !upgraded {
				upgraded = true
				if _, e := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-ts", Version: "2.0.0"}, []store.PluginSource{{
					Key:      "site-p-v191-ts",
					Name:     "Fictional Site p-v191-ts",
					MihonIDs: []int64{100, 200},
				}}); e != nil {
					t.Fatal(e)
				}
			}
		}); err != nil {
			t.Fatalf("Round 2 SyncYomi failed: %v", err)
		}

		srvCh, ok := srv.chapter(v191ChildKey(100, "/fiction/comet", "/ch/1"))
		if !ok || !srvCh.data.Read || !srvCh.data.Bookmark || srvCh.data.LastPageRead != 30 || srvCh.ver != 1 {
			t.Fatalf("server chapter after remap retry = %+v (ok=%v), want Read=true Bookmark=true LastPageRead=30 ver=1", srvCh, ok)
		}
		states, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[chID]; !st.Read || !st.Bookmarked || st.LastPage != 30 {
			t.Fatalf("local chapter after remap retry = %+v, want Read=true Bookmarked=true LastPage=30", st)
		}

		// Round 3 must be an idempotent no-op.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		merges := srv.mergeRecords()
		for _, m := range merges[len(merges)-1].Backup.Manga {
			if len(m.Chapters) > 0 {
				t.Fatalf("Round 3 unexpectedly re-emitted chapters: %+v", m.Chapters)
			}
		}
	})

	t.Run("RealInFlightLocalReadBeforeRetryWinsByVersionRule", func(t *testing.T) {
		ctx := t.Context()
		srv := newSyncYomiV191Server(t)
		s, uid, mangaID, chID, baseSec := setupRemapFixture(t, "p-v191-edit1", "/fiction/nebula", false, 0)
		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-edit1", Confirm: true}

		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		// Remote has Version=1, Modified=baseSec+60.
		srv.seedRemoteManga(mihon.Manga{
			Source:   100,
			URL:      "/fiction/nebula",
			Title:    "Fictional Title",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, baseSec+60, ""),
			Chapters: []mihon.Chapter{{
				URL:          "/ch/1",
				Name:         "Chapter 1",
				Read:         true,
				Bookmark:     false,
				LastPageRead: 25,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 1, baseSec+60, ""),
			}},
		})

		// During Round 2 apply: user makes a REAL local reading change AND plugin v2 remaps 200 -> 100.
		// Because local value genuinely changed, Full retry bumps Version 1 -> 2 and wins over remote Version 1.
		var triggered bool
		if err := s.SyncYomi(ctx, cfg, func(phase string) {
			if phase == "apply" && !triggered {
				triggered = true
				page14, bookmarked := 14, true
				if e := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{chID}, store.StatePatch{
					LastPage:   &page14,
					Bookmarked: &bookmarked,
				}); e != nil {
					t.Fatal(e)
				}
				if _, e := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-edit1", Version: "2.0.0"}, []store.PluginSource{{
					Key:      "site-p-v191-edit1",
					Name:     "Fictional Site p-v191-edit1",
					MihonIDs: []int64{100, 200},
				}}); e != nil {
					t.Fatal(e)
				}
			}
		}); err != nil {
			t.Fatalf("Round 2 SyncYomi failed: %v", err)
		}

		srvCh, ok := srv.chapter(v191ChildKey(100, "/fiction/nebula", "/ch/1"))
		if !ok || srvCh.data.Read || !srvCh.data.Bookmark || srvCh.data.LastPageRead != 14 || srvCh.ver != 2 {
			t.Fatalf("server chapter after real local edit = %+v (ok=%v), want Read=false Bookmark=true LastPageRead=14 ver=2", srvCh, ok)
		}
		states, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[chID]; st.Read || !st.Bookmarked || st.LastPage != 14 {
			t.Fatalf("local chapter after real local edit = %+v, want Read=false Bookmarked=true LastPage=14", st)
		}

		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		merges := srv.mergeRecords()
		for _, m := range merges[len(merges)-1].Backup.Manga {
			if len(m.Chapters) > 0 {
				t.Fatalf("Round 3 unexpectedly re-emitted chapters: %+v", m.Chapters)
			}
		}
	})

	t.Run("RealInFlightLocalReadDuringRetrySurvivesAndAdvancesNextRound", func(t *testing.T) {
		ctx := t.Context()
		srv := newSyncYomiV191Server(t)
		s, uid, mangaID, chID, baseSec := setupRemapFixture(t, "p-v191-edit2", "/fiction/pulsar", false, 0)
		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-edit2", Confirm: true}

		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		srv.seedRemoteManga(mihon.Manga{
			Source:   100,
			URL:      "/fiction/pulsar",
			Title:    "Fictional Title",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, baseSec+60, ""),
			Chapters: []mihon.Chapter{{
				URL:          "/ch/1",
				Name:         "Chapter 1",
				Read:         true,
				Bookmark:     false,
				LastPageRead: 25,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, baseSec+60, ""),
			}},
		})

		// Attempt 0 apply: plugin v2 remaps 200 -> 100 (triggers ErrSyncConflict and Full retry).
		// Attempt 1 apply (during the retry): user makes a real in-flight local read (LastPage=18).
		var applyCount int
		if err := s.SyncYomi(ctx, cfg, func(phase string) {
			if phase != "apply" {
				return
			}
			applyCount++
			switch applyCount {
			case 1:
				if _, e := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-edit2", Version: "2.0.0"}, []store.PluginSource{{
					Key:      "site-p-v191-edit2",
					Name:     "Fictional Site p-v191-edit2",
					MihonIDs: []int64{100, 200},
				}}); e != nil {
					t.Fatal(e)
				}
			case 2:
				page18 := 18
				if e := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{chID}, store.StatePatch{LastPage: &page18}); e != nil {
					t.Fatal(e)
				}
			}
		}); err != nil {
			t.Fatalf("Round 2 SyncYomi failed: %v", err)
		}

		// Local kept its in-flight edit (LastPage=18), while server still has Version=2 (retry did not overwrite).
		states, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[chID]; st.Read || st.LastPage != 18 {
			t.Fatalf("local chapter after in-flight edit during retry = %+v, want Read=false LastPage=18", st)
		}
		srvCh, ok := srv.chapter(v191ChildKey(100, "/fiction/pulsar", "/ch/1"))
		if !ok || !srvCh.data.Read || srvCh.data.LastPageRead != 25 || srvCh.ver != 2 {
			t.Fatalf("server chapter right after retry = %+v (ok=%v), want Read=true LastPageRead=25 ver=2", srvCh, ok)
		}

		// Round 3 pushes local concurrent edit at Version=3 -> wins on SyncYomi v1.9.1 server.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		srvCh, ok = srv.chapter(v191ChildKey(100, "/fiction/pulsar", "/ch/1"))
		if !ok || srvCh.data.Read || srvCh.data.LastPageRead != 18 || srvCh.ver != 3 {
			t.Fatalf("server chapter after Round 3 = %+v (ok=%v), want Read=false LastPageRead=18 ver=3", srvCh, ok)
		}

		// Round 4 is an idempotent no-op.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 4 SyncYomi failed: %v", err)
		}
		merges := srv.mergeRecords()
		for _, m := range merges[len(merges)-1].Backup.Manga {
			if len(m.Chapters) > 0 {
				t.Fatalf("Round 4 unexpectedly re-emitted chapters: %+v", m.Chapters)
			}
		}
	})

	t.Run("AliasUnfavoriteAndRemoteDeletionTombstonePreserved", func(t *testing.T) {
		ctx := t.Context()
		srv := newSyncYomiV191Server(t)
		baseSec := time.Now().Unix()
		s := syncServer(t, t.TempDir())
		uid := s.syncHost.user
		if _, err := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-del", Version: "1.0.0"}, []store.PluginSource{{
			Key:      "site-p-v191-del",
			Name:     "Fictional Site p-v191-del",
			MihonIDs: []int64{100},
		}}); err != nil {
			t.Fatal(err)
		}

		// Seed foreign alias 200 baseline at baseSec-90 (plus /fiction/orbit for #212 dual-alias unfavorite check).
		srv.seedRemoteManga(mihon.Manga{
			Source:   200,
			URL:      "/fiction/eclipse",
			Title:    "Fictional Eclipse",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, baseSec-90, ""),
			Chapters: []mihon.Chapter{{
				URL:          "/ch/1",
				Name:         "Chapter 1",
				Read:         true,
				Bookmark:     false,
				LastPageRead: 15,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 1, baseSec-90, ""),
			}},
		})
		srv.seedRemoteManga(mihon.Manga{
			Source:   200,
			URL:      "/fiction/orbit",
			Title:    "Fictional Orbit",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, baseSec-90, ""),
		})

		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-del", Confirm: true}
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		lib, err := s.db.Library(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		var eclipseID, orbitID model.MangaID
		for _, entry := range lib {
			m, err := s.db.Manga(ctx, entry.MangaID)
			if err != nil {
				t.Fatal(err)
			}
			switch m.URL {
			case "/fiction/eclipse":
				eclipseID = m.ID
			case "/fiction/orbit":
				orbitID = m.ID
			}
		}
		if eclipseID == 0 || orbitID == 0 {
			t.Fatalf("expected /fiction/eclipse and /fiction/orbit in library, got %+v", lib)
		}
		chs, err := s.db.Chapters(ctx, eclipseID)
		if err != nil || len(chs) != 1 {
			t.Fatalf("Chapters = %v, %v", chs, err)
		}
		chID := chs[0].ID

		// First create the canonical entity 100|/fiction/eclipse\x1f/ch/1 at Version=2, Modified=baseSec-60,
		// then delete it at At=baseSec-30. Per SyncYomi v1.9.1 syncstore.go:325-343, deletion sets
		// deleted=true and ModifiedAt=baseSec-30 without incrementing Version (stays 2).
		srv.seedRemoteManga(mihon.Manga{
			Source:   100,
			URL:      "/fiction/eclipse",
			Title:    "Fictional Eclipse",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, baseSec-60, ""),
			Chapters: []mihon.Chapter{{
				URL:          "/ch/1",
				Name:         "Chapter 1",
				Read:         true,
				Bookmark:     true,
				LastPageRead: 20,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, baseSec-60, ""),
			}},
		})
		srv.seedRemoteDeletion(mihon.Deletion{
			Kind: "chapter",
			Key:  v191ChildKey(100, "/fiction/eclipse", "/ch/1"),
			At:   baseSec - 30,
		})
		tombBefore, ok := srv.chapterRecord(v191ChildKey(100, "/fiction/eclipse", "/ch/1"))
		if !ok || !tombBefore.deleted || tombBefore.ver != 2 || tombBefore.mod != baseSec-30 {
			t.Fatalf("tombstone before remap = %+v (ok=%v), want deleted=true ver=2 mod=%d", tombBefore, ok, baseSec-30)
		}

		// Round 2: in-flight remap with NO real local edit must NOT resurrect the tombstoned chapter.
		var upgraded bool
		if err := s.SyncYomi(ctx, cfg, func(phase string) {
			if phase == "apply" && !upgraded {
				upgraded = true
				if _, e := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-del", Version: "2.0.0"}, []store.PluginSource{{
					Key:      "site-p-v191-del",
					Name:     "Fictional Site p-v191-del",
					MihonIDs: []int64{100, 200},
				}}); e != nil {
					t.Fatal(e)
				}
			}
		}); err != nil {
			t.Fatalf("Round 2 SyncYomi failed: %v", err)
		}

		if ch, exists := srv.chapter(v191ChildKey(100, "/fiction/eclipse", "/ch/1")); exists {
			t.Fatalf("server chapter unexpectedly resurrected over deletion tombstone: %+v", ch)
		}
		tombAfter, _ := srv.chapterRecord(v191ChildKey(100, "/fiction/eclipse", "/ch/1"))
		if !tombAfter.deleted || tombAfter.ver != 2 || tombAfter.mod != baseSec-30 {
			t.Fatalf("tombstone metadata mutated = %+v, want deleted=true ver=2 mod=%d", tombAfter, baseSec-30)
		}
		states, err := s.db.ChapterStates(ctx, uid, eclipseID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[chID]; st.Read || st.Bookmarked || st.LastPage != 0 {
			t.Fatalf("local chapter after remote deletion tombstone = %+v, want cleared", st)
		}

		// Round 3 incremental sync must not resurrect the deleted chapter.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		if ch, exists := srv.chapter(v191ChildKey(100, "/fiction/eclipse", "/ch/1")); exists {
			t.Fatalf("Round 3 resurrected deleted chapter on server: %+v", ch)
		}

		// Unfavorite /fiction/orbit after remap and verify #212 propagates Favorite=false to BOTH 100| and 200| on server.
		if err := s.db.RemoveFromLibrary(ctx, uid, orbitID); err != nil {
			t.Fatal(err)
		}
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 4 SyncYomi failed: %v", err)
		}
		for _, srcID := range []int64{100, 200} {
			m, ok := srv.mangaState(v191MangaKey(srcID, "/fiction/orbit"))
			if !ok || m.data.Favorite {
				t.Fatalf("server manga %d|/fiction/orbit = %+v (ok=%v), want Favorite=false", srcID, m, ok)
			}
		}
	})

	t.Run("TombstoneCrossVersionAndTimeOrderings", func(t *testing.T) {
		ctx := t.Context()
		baseSec := time.Now().Unix()
		srv := newSyncYomiV191Server(t)
		// Advance server clock slightly past baseSec so deletions at baseSec+30 are not
		// clamped by tombstoneTime(at, now) while Shiki's local edits occur at ~baseSec.
		srv.now = func() int64 { return baseSec + 60 }
		s := syncServer(t, t.TempDir())
		uid := s.syncHost.user
		if _, err := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-tomb-edit", Version: "1.0.0"}, []store.PluginSource{{
			Key:      "site-p-v191-tomb-edit",
			Name:     "Fictional Site p-v191-tomb-edit",
			MihonIDs: []int64{100},
		}}); err != nil {
			t.Fatal(err)
		}

		// Seed foreign alias 200 baseline with three chapters at Version=1, Modified=baseSec-90.
		srv.seedRemoteManga(mihon.Manga{
			Source:   200,
			URL:      "/fiction/solstice",
			Title:    "Fictional Solstice",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, baseSec-90, ""),
			Chapters: []mihon.Chapter{
				{
					URL:          "/ch/1",
					Name:         "Chapter 1",
					Read:         true,
					Bookmark:     false,
					LastPageRead: 10,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 1, baseSec-90, ""),
				},
				{
					URL:          "/ch/2",
					Name:         "Chapter 2",
					Read:         true,
					Bookmark:     false,
					LastPageRead: 12,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 1, baseSec-90, ""),
				},
				{
					URL:          "/ch/3",
					Name:         "Chapter 3",
					Read:         true,
					Bookmark:     false,
					LastPageRead: 14,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 1, baseSec-90, ""),
				},
			},
		})

		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-tomb-edit", Confirm: true}
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		lib, err := s.db.Library(ctx, uid)
		if err != nil || len(lib) != 1 {
			t.Fatalf("Library = %+v, %v", lib, err)
		}
		mangaID := lib[0].MangaID
		chs, err := s.db.Chapters(ctx, mangaID)
		if err != nil || len(chs) != 3 {
			t.Fatalf("Chapters = %+v, %v", chs, err)
		}
		var ch1ID, ch2ID, ch3ID model.ChapterID
		for _, c := range chs {
			switch c.URL {
			case "/ch/1":
				ch1ID = c.ID
			case "/ch/2":
				ch2ID = c.ID
			case "/ch/3":
				ch3ID = c.ID
			}
		}

		// Create canonical chapters first, then delete all three (per SyncYomi v1.9.1
		// merge.go:127-152 & syncstore.go:325-343, chapter deletion sets ModifiedAt=At
		// without incrementing Version, and a deleted chapter allows writing if
		// it.Version > cur.Version || it.ModifiedAt > cur.ModifiedAt):
		// - /ch/1 (Cross A: lower version, newer ModifiedAt):
		//     tombstone ver=3, mod=baseSec-30; local edit bumps 1->2 with mod>=baseSec > baseSec-30
		//     -> ModifiedAt is newer -> MUST resurrect on server and converge locally.
		// - /ch/2 (Cross B: higher version, older ModifiedAt):
		//     tombstone ver=1, mod=baseSec+30; local edit bumps 1->2 with mod~baseSec < baseSec+30
		//     -> Version is higher -> MUST resurrect on server and converge locally.
		// - /ch/3 (Neither newer: inVer <= cur.ver && inMod <= cur.mod):
		//     tombstone ver=2, mod=baseSec+30; local edit bumps 1->2 with mod~baseSec < baseSec+30
		//     -> neither Version nor ModifiedAt is newer -> MUST stay deleted on server and clear locally.
		srv.seedRemoteManga(mihon.Manga{
			Source:   100,
			URL:      "/fiction/solstice",
			Title:    "Fictional Solstice",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, baseSec-60, ""),
			Chapters: []mihon.Chapter{
				{
					URL:          "/ch/1",
					Name:         "Chapter 1",
					Read:         true,
					LastPageRead: 11,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 3, baseSec-60, ""),
				},
				{
					URL:          "/ch/2",
					Name:         "Chapter 2",
					Read:         true,
					LastPageRead: 13,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 1, baseSec-60, ""),
				},
				{
					URL:          "/ch/3",
					Name:         "Chapter 3",
					Read:         true,
					LastPageRead: 15,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, baseSec-60, ""),
				},
			},
		})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "chapter", Key: v191ChildKey(100, "/fiction/solstice", "/ch/1"), At: baseSec - 30})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "chapter", Key: v191ChildKey(100, "/fiction/solstice", "/ch/2"), At: baseSec + 30})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "chapter", Key: v191ChildKey(100, "/fiction/solstice", "/ch/3"), At: baseSec + 30})

		// Round 2: user makes real local reading edits to all three chapters during in-flight remap 200 -> 100.
		var triggered bool
		if err := s.SyncYomi(ctx, cfg, func(phase string) {
			if phase == "apply" && !triggered {
				triggered = true
				unread, bookmarked, page19 := false, true, 19
				if e := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{ch1ID, ch2ID, ch3ID}, store.StatePatch{
					Read:       &unread,
					Bookmarked: &bookmarked,
					LastPage:   &page19,
				}); e != nil {
					t.Fatal(e)
				}
				if _, e := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-tomb-edit", Version: "2.0.0"}, []store.PluginSource{{
					Key:      "site-p-v191-tomb-edit",
					Name:     "Fictional Site p-v191-tomb-edit",
					MihonIDs: []int64{100, 200},
				}}); e != nil {
					t.Fatal(e)
				}
			}
		}); err != nil {
			t.Fatalf("Round 2 SyncYomi failed: %v", err)
		}

		// Cross A: /ch/1 (ver=2 < 3, mod>=baseSec > baseSec-30) must resurrect on server and converge locally.
		srvCh1, ok := srv.chapter(v191ChildKey(100, "/fiction/solstice", "/ch/1"))
		if !ok || srvCh1.data.Read || !srvCh1.data.Bookmark || srvCh1.data.LastPageRead != 19 || srvCh1.ver != 2 {
			t.Fatalf("server /ch/1 (Cross A) = %+v (ok=%v), want resurrected Read=false Bookmark=true LastPageRead=19 ver=2", srvCh1, ok)
		}
		// Cross B: /ch/2 (ver=2 > 1, mod~baseSec < baseSec+30) must resurrect on server and converge locally.
		srvCh2, ok := srv.chapter(v191ChildKey(100, "/fiction/solstice", "/ch/2"))
		if !ok || srvCh2.data.Read || !srvCh2.data.Bookmark || srvCh2.data.LastPageRead != 19 || srvCh2.ver != 2 {
			t.Fatalf("server /ch/2 (Cross B) = %+v (ok=%v), want resurrected Read=false Bookmark=true LastPageRead=19 ver=2", srvCh2, ok)
		}
		// Neither newer: /ch/3 (ver=2 <= 2, mod~baseSec < baseSec+30) must stay tombstoned on server and be cleared locally.
		if ch3, exists := srv.chapter(v191ChildKey(100, "/fiction/solstice", "/ch/3")); exists {
			t.Fatalf("server /ch/3 unexpectedly resurrected over ver=2 mod=%d tombstone: %+v", baseSec+30, ch3)
		}
		tombCh3, _ := srv.chapterRecord(v191ChildKey(100, "/fiction/solstice", "/ch/3"))
		if !tombCh3.deleted || tombCh3.ver != 2 || tombCh3.mod != baseSec+30 {
			t.Fatalf("server /ch/3 tombstone = %+v, want deleted=true ver=2 mod=%d", tombCh3, baseSec+30)
		}

		states, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[ch1ID]; st.Read || !st.Bookmarked || st.LastPage != 19 {
			t.Fatalf("local /ch/1 (Cross A) = %+v, want Read=false Bookmarked=true LastPage=19", st)
		}
		if st := states[ch2ID]; st.Read || !st.Bookmarked || st.LastPage != 19 {
			t.Fatalf("local /ch/2 (Cross B) = %+v, want Read=false Bookmarked=true LastPage=19", st)
		}
		if st := states[ch3ID]; st.Read || st.Bookmarked || st.LastPage != 0 {
			t.Fatalf("local /ch/3 (neither newer) = %+v, want cleared by tombstone", st)
		}

		// Round 3 incremental sync must be a clean no-op and must not resurrect /ch/3.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		merges := srv.mergeRecords()
		for _, m := range merges[len(merges)-1].Backup.Manga {
			if len(m.Chapters) > 0 {
				t.Fatalf("Round 3 unexpectedly re-emitted chapters: %+v", m.Chapters)
			}
		}
		if ch3, exists := srv.chapter(v191ChildKey(100, "/fiction/solstice", "/ch/3")); exists {
			t.Fatalf("Round 3 resurrected /ch/3 on server: %+v", ch3)
		}
		srvCh1After, ok := srv.chapter(v191ChildKey(100, "/fiction/solstice", "/ch/1"))
		if !ok || srvCh1After.data.Read || !srvCh1After.data.Bookmark || srvCh1After.data.LastPageRead != 19 || srvCh1After.ver != 2 {
			t.Fatalf("server /ch/1 after Round 3 = %+v (ok=%v)", srvCh1After, ok)
		}
		srvCh2After, ok := srv.chapter(v191ChildKey(100, "/fiction/solstice", "/ch/2"))
		if !ok || srvCh2After.data.Read || !srvCh2After.data.Bookmark || srvCh2After.data.LastPageRead != 19 || srvCh2After.ver != 2 {
			t.Fatalf("server /ch/2 after Round 3 = %+v (ok=%v)", srvCh2After, ok)
		}
	})

	t.Run("CategoryByVersionVsChapterVersionedTombstoneRule", func(t *testing.T) {
		baseSec := time.Now().Unix()
		srv := newSyncYomiV191Server(t)
		srv.now = func() int64 { return baseSec + 60 }

		// Seed and delete a category (ver=3, deleted at baseSec-30).
		// Per SyncYomi v1.9.1 merge.go:81-118, category uses byVersion(), so a lower-version
		// upload with a newer ModifiedAt MUST NOT resurrect it (only inVer > cur.ver does).
		srv.seedRemoteCategory(mihon.Category{
			Name:    "Fictional Shelf",
			Order:   1,
			Unknown: mihon.SetSyncVersion(nil, "category", 3, baseSec-60, "901"),
		})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "category", Key: "uid:901", At: baseSec - 30})

		srv.mu.Lock()
		ret := srv.mergeBackupLocked(&mihon.SyncBackup{Backup: mihon.Backup{
			Categories: []mihon.Category{{
				Name:    "Fictional Shelf",
				Order:   1,
				Unknown: mihon.SetSyncVersion(nil, "category", 2, baseSec, "901"),
			}},
		}}, "client-dev")
		srv.mu.Unlock()
		if !ret.categories["uid:901"] {
			t.Fatalf("expected deleted category uid:901 to reject ver=2 mod=%d and enter ReturnKeys", baseSec)
		}
		catRec, ok := srv.categoryRecord("uid:901")
		if !ok || !catRec.deleted || catRec.ver != 3 || catRec.mod != baseSec-30 {
			t.Fatalf("category tombstone after lower-ver newer-mod = %+v, want deleted=true ver=3 mod=%d", catRec, baseSec-30)
		}

		// Higher version (ver=4) even with older ModifiedAt resurrects the deleted category.
		srv.mu.Lock()
		ret = srv.mergeBackupLocked(&mihon.SyncBackup{Backup: mihon.Backup{
			Categories: []mihon.Category{{
				Name:    "Fictional Shelf",
				Order:   1,
				Unknown: mihon.SetSyncVersion(nil, "category", 4, baseSec-40, "901"),
			}},
		}}, "client-dev")
		srv.mu.Unlock()
		if ret.categories["uid:901"] {
			t.Fatalf("expected ver=4 to resurrect deleted category uid:901")
		}
		catRec, ok = srv.categoryRecord("uid:901")
		if !ok || catRec.deleted || catRec.ver != 4 || catRec.mod != baseSec-40 {
			t.Fatalf("category after ver=4 = %+v, want deleted=false ver=4 mod=%d", catRec, baseSec-40)
		}
	})

	t.Run("ReverseChapterEditDuringRemapNotOverwrittenByStaleAlias", func(t *testing.T) {
		ctx := t.Context()
		srv := newSyncYomiV191Server(t)
		baseSec := time.Now().Unix()
		s := syncServer(t, t.TempDir())
		uid := s.syncHost.user
		if _, err := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-rev", Version: "1.0.0"}, []store.PluginSource{{
			Key:      "site-p-v191-rev",
			Name:     "Fictional Site p-v191-rev",
			MihonIDs: []int64{100},
		}}); err != nil {
			t.Fatal(err)
		}

		// Seed foreign alias 200 with a read, bookmarked chapter at page 20 (Modified=baseSec-60).
		srv.seedRemoteManga(mihon.Manga{
			Source:   200,
			URL:      "/fiction/aurora",
			Title:    "Fictional Aurora",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, baseSec-60, ""),
			Chapters: []mihon.Chapter{{
				URL:          "/ch/1",
				Name:         "Chapter 1",
				Read:         true,
				Bookmark:     true,
				LastPageRead: 20,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 1, baseSec-60, ""),
			}},
		})

		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-rev", Confirm: true}
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		lib, err := s.db.Library(ctx, uid)
		if err != nil || len(lib) != 1 {
			t.Fatalf("Library = %+v, %v", lib, err)
		}
		mangaID := lib[0].MangaID
		chs, err := s.db.Chapters(ctx, mangaID)
		if err != nil || len(chs) != 1 {
			t.Fatalf("Chapters = %+v, %v", chs, err)
		}
		chID := chs[0].ID

		// During Round 2 in-flight remap: user explicitly marks the read chapter back to
		// unread, removes the bookmark, and rewinds LastPage to 3.
		// Full retry merges canonical 100| on server, while the Full response ALSO returns
		// the stale 200| alias copy (Read=true, Bookmark=true, LastPageRead=20, mod=baseSec-60).
		var triggered bool
		if err := s.SyncYomi(ctx, cfg, func(phase string) {
			if phase == "apply" && !triggered {
				triggered = true
				unread, unbookmarked, page3 := false, false, 3
				if e := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{chID}, store.StatePatch{
					Read:       &unread,
					Bookmarked: &unbookmarked,
					LastPage:   &page3,
				}); e != nil {
					t.Fatal(e)
				}
				if _, e := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-rev", Version: "2.0.0"}, []store.PluginSource{{
					Key:      "site-p-v191-rev",
					Name:     "Fictional Site p-v191-rev",
					MihonIDs: []int64{100, 200},
				}}); e != nil {
					t.Fatal(e)
				}
			}
		}); err != nil {
			t.Fatalf("Round 2 SyncYomi failed: %v", err)
		}

		// Confirm the stale 200| alias copy still exists on server (so Full response really carried it),
		// while canonical 100| holds the user's explicit reverse edit.
		aliasCh, ok := srv.chapter(v191ChildKey(200, "/fiction/aurora", "/ch/1"))
		if !ok || !aliasCh.data.Read || !aliasCh.data.Bookmark || aliasCh.data.LastPageRead != 20 {
			t.Fatalf("stale alias 200| chapter = %+v (ok=%v), want Read=true Bookmark=true LastPageRead=20", aliasCh, ok)
		}
		canonCh, ok := srv.chapter(v191ChildKey(100, "/fiction/aurora", "/ch/1"))
		if !ok || canonCh.data.Read || canonCh.data.Bookmark || canonCh.data.LastPageRead != 3 || canonCh.ver != 2 {
			t.Fatalf("canonical 100| chapter = %+v (ok=%v), want Read=false Bookmark=false LastPageRead=3 ver=2", canonCh, ok)
		}

		// Local SQLite must NOT be overwritten by the stale 200| alias copy.
		states, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[chID]; st.Read || st.Bookmarked || st.LastPage != 3 {
			t.Fatalf("local chapter after reverse edit remap = %+v, want Read=false Bookmarked=false LastPage=3", st)
		}

		// Round 3 incremental sync must be a clean no-op with both sides converged.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		merges := srv.mergeRecords()
		for _, m := range merges[len(merges)-1].Backup.Manga {
			if len(m.Chapters) > 0 {
				t.Fatalf("Round 3 unexpectedly re-emitted chapters: %+v", m.Chapters)
			}
		}
		canonChAfter, _ := srv.chapter(v191ChildKey(100, "/fiction/aurora", "/ch/1"))
		if canonChAfter.data.Read || canonChAfter.data.Bookmark || canonChAfter.data.LastPageRead != 3 || canonChAfter.ver != 2 {
			t.Fatalf("canonical 100| chapter after Round 3 = %+v, want Read=false Bookmark=false LastPageRead=3 ver=2", canonChAfter)
		}
		statesAfter, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := statesAfter[chID]; st.Read || st.Bookmarked || st.LastPage != 3 {
			t.Fatalf("local chapter after Round 3 = %+v, want Read=false Bookmarked=false LastPage=3", st)
		}
	})

	t.Run("DeltaLiveCanonicalHighVerWithNewerAliasTombstoneAndDirtyLocalEdit", func(t *testing.T) {
		ctx := t.Context()
		srv := newSyncYomiV191Server(t)
		baseSec := time.Now().Unix()
		srv.now = func() int64 { return baseSec + 60 }

		s := syncServer(t, t.TempDir())
		uid := s.syncHost.user
		if _, err := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-delta-dirty", Version: "1.0.0"}, []store.PluginSource{{
			Key:      "site-p-v191-delta-dirty",
			Name:     "Fictional Site Delta Dirty",
			MihonIDs: []int64{100, 200},
		}}); err != nil {
			t.Fatal(err)
		}
		src100, err := s.db.ResolveMihonSource(ctx, 100, "")
		if err != nil {
			t.Fatal(err)
		}
		manga, err := s.db.AddBrowsedManga(ctx, src100, []model.MangaInfo{{URL: "/fiction/cobalt", Title: "Fictional Cobalt"}})
		if err != nil {
			t.Fatal(err)
		}
		mangaID := manga[0].ID
		if err := s.db.AddToLibrary(ctx, uid, mangaID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.SyncChapters(ctx, mangaID, []model.ChapterInfo{
			{URL: "/ch/dirty", Name: "Dirty Chapter", Number: 1},
			{URL: "/ch/clean", Name: "Clean Chapter", Number: 2},
		}); err != nil {
			t.Fatal(err)
		}
		chs, err := s.db.Chapters(ctx, mangaID)
		if err != nil || len(chs) != 2 {
			t.Fatalf("Chapters = %v, %v", chs, err)
		}
		var dirtyChID, cleanChID model.ChapterID
		for _, c := range chs {
			switch c.URL {
			case "/ch/dirty":
				dirtyChID = c.ID
			case "/ch/clean":
				cleanChID = c.ID
			}
		}

		readFalse, readTrue, page3, page9 := false, true, 3, 9
		baseReadAt := time.Unix(baseSec-120, 0)
		if err := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{dirtyChID}, store.StatePatch{
			Read:     &readFalse,
			LastPage: &page3,
			ReadAt:   baseReadAt,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{cleanChID}, store.StatePatch{
			Read:     &readTrue,
			LastPage: &page9,
			ReadAt:   baseReadAt,
		}); err != nil {
			t.Fatal(err)
		}

		// Round 1: establish baseline at Version=1 for canonical 100| chapters & histories.
		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-delta-dirty", Confirm: true}
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		// Remote changes between Round 1 and Round 2:
		// 1) Canonical 100| chapters advance to older timestamp (baseSec-60) with HIGH version (ver=5 for /ch/dirty).
		// 2) Legacy alias 200| chapters & histories are deleted at NEWER timestamp (baseSec-30).
		// Round 2 delta response carries BOTH live canonical 100| (older mod, high ver) and newer alias 200| tombstones.
		remoteModSec := baseSec - 60
		aliasTombSec := baseSec - 30
		srv.seedRemoteManga(mihon.Manga{
			Source:   100,
			URL:      "/fiction/cobalt",
			Title:    "Fictional Cobalt",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, remoteModSec, ""),
			Chapters: []mihon.Chapter{
				{
					URL:          "/ch/dirty",
					Name:         "Dirty Chapter",
					Read:         false,
					Bookmark:     false,
					LastPageRead: 10,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 5, remoteModSec, ""),
				},
				{
					URL:          "/ch/clean",
					Name:         "Clean Chapter",
					Read:         true,
					Bookmark:     true,
					LastPageRead: 14,
					Unknown:      mihon.SetSyncVersion(nil, "chapter", 4, remoteModSec, ""),
				},
			},
			History: []mihon.History{
				{URL: "/ch/dirty", LastRead: remoteModSec * 1000, ReadDuration: 200},
				{URL: "/ch/clean", LastRead: remoteModSec * 1000, ReadDuration: 200},
			},
		})
		srv.seedRemoteManga(mihon.Manga{
			Source:   200,
			URL:      "/fiction/cobalt",
			Title:    "Fictional Cobalt Alias",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, remoteModSec, ""),
			Chapters: []mihon.Chapter{
				{URL: "/ch/dirty", Name: "Dirty Chapter", Read: false, LastPageRead: 1, Unknown: mihon.SetSyncVersion(nil, "chapter", 1, remoteModSec, "")},
				{URL: "/ch/clean", Name: "Clean Chapter", Read: true, LastPageRead: 9, Unknown: mihon.SetSyncVersion(nil, "chapter", 1, remoteModSec, "")},
			},
			History: []mihon.History{
				{URL: "/ch/dirty", LastRead: remoteModSec * 1000, ReadDuration: 100},
				{URL: "/ch/clean", LastRead: remoteModSec * 1000, ReadDuration: 100},
			},
		})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "chapter", Key: v191ChildKey(200, "/fiction/cobalt", "/ch/dirty"), At: aliasTombSec})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "history", Key: v191ChildKey(200, "/fiction/cobalt", "/ch/dirty"), At: aliasTombSec})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "chapter", Key: v191ChildKey(200, "/fiction/cobalt", "/ch/clean"), At: aliasTombSec})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "history", Key: v191ChildKey(200, "/fiction/cobalt", "/ch/clean"), At: aliasTombSec})

		// Round 2: after PrepareSync and before CommitSync ("apply"), user edits local /ch/dirty page & history.
		bmTrue, page22 := true, 22
		concurrentReadAt := time.Unix(baseSec, 0)
		var edited bool
		if err := s.SyncYomi(ctx, cfg, func(phase string) {
			if phase == "apply" && !edited {
				edited = true
				if e := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{dirtyChID}, store.StatePatch{
					Read:       &readTrue,
					Bookmarked: &bmTrue,
					LastPage:   &page22,
					ReadAt:     concurrentReadAt,
				}); e != nil {
					t.Fatal(e)
				}
			}
		}); err != nil {
			t.Fatalf("Round 2 SyncYomi failed: %v", err)
		}

		// After Round 2: local /ch/dirty keeps concurrent edit, while non-dirty /ch/clean is cleared by tombstone.
		states2, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states2[dirtyChID]; !st.Read || !st.Bookmarked || st.LastPage != 22 || st.LastReadAt.UnixMilli() != concurrentReadAt.UnixMilli() {
			t.Fatalf("Round 2 local /ch/dirty = %+v, want Read=true Bookmarked=true LastPage=22 LastReadAt=%d", st, concurrentReadAt.UnixMilli())
		}
		if st := states2[cleanChID]; st.Read || st.Bookmarked || st.LastPage != 0 || !st.LastReadAt.IsZero() {
			t.Fatalf("Round 2 local /ch/clean = %+v, want cleared by tombstone", st)
		}

		// Round 3 incremental delta: must emit /ch/dirty at Version=6 (> canonical ver=5) & LastRead=concurrentReadAt
		// so both client and server converge, while NOT re-emitting /ch/clean or restoring alias 200|.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		merges := srv.mergeRecords()
		r3Req := merges[len(merges)-1]
		if r3Req.Full {
			t.Fatalf("Round 3 expected incremental delta (Full=false), got Full=true")
		}
		if len(r3Req.Backup.Manga) != 1 || len(r3Req.Backup.Manga[0].Chapters) != 1 || r3Req.Backup.Manga[0].Chapters[0].URL != "/ch/dirty" {
			t.Fatalf("Round 3 request manga = %+v, want only /ch/dirty chapter", r3Req.Backup.Manga)
		}
		if v3, _, _ := mihon.SyncVersion(r3Req.Backup.Manga[0].Chapters[0].Unknown, "chapter"); v3 != 6 {
			t.Fatalf("Round 3 /ch/dirty chapter version = %d, want 6 (> canonical remote floor 5)", v3)
		}
		if len(r3Req.Backup.Manga[0].History) != 1 || r3Req.Backup.Manga[0].History[0].URL != "/ch/dirty" || r3Req.Backup.Manga[0].History[0].LastRead != concurrentReadAt.UnixMilli() {
			t.Fatalf("Round 3 request history = %+v, want only /ch/dirty at %d", r3Req.Backup.Manga[0].History, concurrentReadAt.UnixMilli())
		}

		// Server canonical 100| must converge to local concurrent edit; stale alias 200| must remain deleted.
		srvCanonCh, ok := srv.chapter(v191ChildKey(100, "/fiction/cobalt", "/ch/dirty"))
		if !ok || srvCanonCh.ver != 6 || !srvCanonCh.data.Read || !srvCanonCh.data.Bookmark || srvCanonCh.data.LastPageRead != 22 {
			t.Fatalf("server canonical /ch/dirty = %+v (ok=%v), want ver=6 Read=true Bookmark=true LastPageRead=22", srvCanonCh, ok)
		}
		srvCanonHist, ok := srv.historyRecord(v191ChildKey(100, "/fiction/cobalt", "/ch/dirty"))
		if !ok || srvCanonHist.deleted || srvCanonHist.data.LastRead != concurrentReadAt.UnixMilli() {
			t.Fatalf("server canonical /ch/dirty history = %+v (ok=%v), want live LastRead=%d", srvCanonHist, ok, concurrentReadAt.UnixMilli())
		}
		if srvAliasCh, ok := srv.chapterRecord(v191ChildKey(200, "/fiction/cobalt", "/ch/dirty")); !ok || !srvAliasCh.deleted {
			t.Fatalf("stale alias 200| /ch/dirty = %+v (ok=%v), must remain deleted", srvAliasCh, ok)
		}
		if srvAliasHist, ok := srv.historyRecord(v191ChildKey(200, "/fiction/cobalt", "/ch/dirty")); !ok || !srvAliasHist.deleted {
			t.Fatalf("stale alias 200| /ch/dirty history = %+v (ok=%v), must remain deleted", srvAliasHist, ok)
		}

		// Local DB must still hold the converged state.
		states3, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states3[dirtyChID]; !st.Read || !st.Bookmarked || st.LastPage != 22 || st.LastReadAt.UnixMilli() != concurrentReadAt.UnixMilli() {
			t.Fatalf("Round 3 local /ch/dirty = %+v, want Read=true Bookmarked=true LastPage=22 LastReadAt=%d", st, concurrentReadAt.UnixMilli())
		}

		// Round 4 incremental delta must be a clean no-op on both sides.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 4 SyncYomi failed: %v", err)
		}
		merges4 := srv.mergeRecords()
		for _, m := range merges4[len(merges4)-1].Backup.Manga {
			if len(m.Chapters) > 0 || len(m.History) > 0 {
				t.Fatalf("Round 4 unexpectedly re-emitted chapters/history: %+v", m)
			}
		}
	})

	t.Run("DeltaStaleAliasLiveWithCanonicalTombstoneAndDirtyLocalEdit", func(t *testing.T) {
		ctx := t.Context()
		srv := newSyncYomiV191Server(t)
		baseSec := time.Now().Unix()
		srv.now = func() int64 { return baseSec + 60 }

		s := syncServer(t, t.TempDir())
		uid := s.syncHost.user
		if _, err := s.db.InstallPlugin(ctx, store.PluginRecord{ID: "p-v191-alias-tomb", Version: "1.0.0"}, []store.PluginSource{{
			Key:      "site-p-v191-alias-tomb",
			Name:     "Fictional Site Alias Tombstone",
			MihonIDs: []int64{100, 200},
		}}); err != nil {
			t.Fatal(err)
		}
		src100, err := s.db.ResolveMihonSource(ctx, 100, "")
		if err != nil {
			t.Fatal(err)
		}
		manga, err := s.db.AddBrowsedManga(ctx, src100, []model.MangaInfo{{URL: "/fiction/amber", Title: "Fictional Amber"}})
		if err != nil {
			t.Fatal(err)
		}
		mangaID := manga[0].ID
		if err := s.db.AddToLibrary(ctx, uid, mangaID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.SyncChapters(ctx, mangaID, []model.ChapterInfo{
			{URL: "/ch/dirty", Name: "Dirty Chapter", Number: 1},
		}); err != nil {
			t.Fatal(err)
		}
		chs, err := s.db.Chapters(ctx, mangaID)
		if err != nil || len(chs) != 1 {
			t.Fatalf("Chapters = %v, %v", chs, err)
		}
		dirtyChID := chs[0].ID

		readFalse, readTrue, page3 := false, true, 3
		baseReadAt := time.Unix(baseSec-120, 0)
		if err := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{dirtyChID}, store.StatePatch{
			Read:     &readFalse,
			LastPage: &page3,
			ReadAt:   baseReadAt,
		}); err != nil {
			t.Fatal(err)
		}

		// Round 1: baseline at Version=1 for canonical 100|.
		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-alias-tomb", Confirm: true}
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		// Between Round 1 and Round 2:
		// 1) Canonical 100| is deleted at baseSec-30 (ver=2 tombstone).
		// 2) Stale alias 200| is LIVE at ver=9, mod=baseSec-60 with Read=true, LastPageRead=22
		//    (deliberately matching the concurrent local edit below).
		remoteModSec := baseSec - 60
		canonTombSec := baseSec - 30
		srv.seedRemoteManga(mihon.Manga{
			Source:   100,
			URL:      "/fiction/amber",
			Title:    "Fictional Amber",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, remoteModSec, ""),
			Chapters: []mihon.Chapter{{
				URL:          "/ch/dirty",
				Name:         "Dirty Chapter",
				Read:         false,
				LastPageRead: 5,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 2, remoteModSec, ""),
			}},
			History: []mihon.History{{URL: "/ch/dirty", LastRead: remoteModSec * 1000, ReadDuration: 100}},
		})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "chapter", Key: v191ChildKey(100, "/fiction/amber", "/ch/dirty"), At: canonTombSec})
		srv.seedRemoteDeletion(mihon.Deletion{Kind: "history", Key: v191ChildKey(100, "/fiction/amber", "/ch/dirty"), At: canonTombSec})
		srv.seedRemoteManga(mihon.Manga{
			Source:   200,
			URL:      "/fiction/amber",
			Title:    "Fictional Amber Alias",
			Favorite: true,
			Unknown:  mihon.SetSyncVersion(nil, "manga", 1, remoteModSec, ""),
			Chapters: []mihon.Chapter{{
				URL:          "/ch/dirty",
				Name:         "Dirty Chapter",
				Read:         true,
				Bookmark:     false,
				LastPageRead: 22,
				Unknown:      mihon.SetSyncVersion(nil, "chapter", 9, remoteModSec, ""),
			}},
			History: []mihon.History{{URL: "/ch/dirty", LastRead: remoteModSec * 1000, ReadDuration: 100}},
		})

		// Round 2: in-flight concurrent local edit sets Read=true, LastPage=22 (same value as stale alias 200|)
		// and ReadAt=baseSec (> canonTombSec).
		page22 := 22
		concurrentReadAt := time.Unix(baseSec, 0)
		var edited bool
		if err := s.SyncYomi(ctx, cfg, func(phase string) {
			if phase == "apply" && !edited {
				edited = true
				if e := s.db.PatchChapterStates(ctx, uid, []model.ChapterID{dirtyChID}, store.StatePatch{
					Read:     &readTrue,
					LastPage: &page22,
					ReadAt:   concurrentReadAt,
				}); e != nil {
					t.Fatal(e)
				}
			}
		}); err != nil {
			t.Fatalf("Round 2 SyncYomi failed: %v", err)
		}

		// Round 3 incremental delta: because stale alias 200| was pruned (not spared), r.sent
		// kept canonical Version=1 and old Value, so Round 3 emits Version=2 (NOT 10 from alias 200|)
		// with Modified >= baseSec > canonTombSec, cleanly resurrecting canonical 100| on SyncYomi v1.9.1.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		merges := srv.mergeRecords()
		r3Req := merges[len(merges)-1]
		if r3Req.Full {
			t.Fatalf("Round 3 expected incremental delta (Full=false), got Full=true")
		}
		if len(r3Req.Backup.Manga) != 1 || len(r3Req.Backup.Manga[0].Chapters) != 1 {
			t.Fatalf("Round 3 request manga = %+v, want /ch/dirty emitted (not suppressed by stale alias value)", r3Req.Backup.Manga)
		}
		if v3, _, _ := mihon.SyncVersion(r3Req.Backup.Manga[0].Chapters[0].Unknown, "chapter"); v3 != 2 {
			t.Fatalf("Round 3 /ch/dirty chapter version = %d, want 2 (must not mix alias 200| ver=9)", v3)
		}

		srvCanonCh, ok := srv.chapter(v191ChildKey(100, "/fiction/amber", "/ch/dirty"))
		if !ok || srvCanonCh.ver != 2 || !srvCanonCh.data.Read || srvCanonCh.data.LastPageRead != 22 {
			t.Fatalf("server canonical /ch/dirty = %+v (ok=%v), want live ver=2 Read=true LastPageRead=22", srvCanonCh, ok)
		}
		srvCanonHist, ok := srv.historyRecord(v191ChildKey(100, "/fiction/amber", "/ch/dirty"))
		if !ok || srvCanonHist.deleted || srvCanonHist.data.LastRead != concurrentReadAt.UnixMilli() {
			t.Fatalf("server canonical /ch/dirty history = %+v (ok=%v), want live LastRead=%d", srvCanonHist, ok, concurrentReadAt.UnixMilli())
		}

		// Round 4 incremental delta must be a clean no-op.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 4 SyncYomi failed: %v", err)
		}
		merges4 := srv.mergeRecords()
		for _, m := range merges4[len(merges4)-1].Backup.Manga {
			if len(m.Chapters) > 0 || len(m.History) > 0 {
				t.Fatalf("Round 4 unexpectedly re-emitted chapters/history: %+v", m)
			}
		}
	})
}
