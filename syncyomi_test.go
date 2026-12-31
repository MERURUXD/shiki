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
	data mihon.Manga
	ver  int64
	mod  int64
	seq  int64
}

type v191Chapter struct {
	mangaKey string
	data     mihon.Chapter
	ver      int64
	mod      int64
	seq      int64
}

type v191History struct {
	mangaKey string
	data     mihon.History
	seq      int64
}

type v191Category struct {
	data mihon.Category
	ver  int64
	mod  int64
	seq  int64
}

type v191Deletion struct {
	data mihon.Deletion
	seq  int64
}

type v191MergeRecord struct {
	Full   bool
	Cursor int64
	Backup *mihon.SyncBackup
}

// syncYomiV191Server is an in-memory SyncYomi v1.9.1-equivalent server for tests.
// It resolves conflicts using (Version, Modified) ordering, merges history by
// max LastRead, and enforces deletion tombstones by timestamp.
type syncYomiV191Server struct {
	mu         sync.Mutex
	cursor     int64
	manga      map[string]v191Manga
	chapters   map[string]v191Chapter
	history    map[string]v191History
	categories map[string]v191Category
	deletions  map[string]v191Deletion
	merges     []v191MergeRecord
	httpServer *httptest.Server
}

func newSyncYomiV191Server(t *testing.T) *syncYomiV191Server {
	t.Helper()
	srv := &syncYomiV191Server{
		manga:      map[string]v191Manga{},
		chapters:   map[string]v191Chapter{},
		history:    map[string]v191History{},
		categories: map[string]v191Category{},
		deletions:  map[string]v191Deletion{},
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

func v191ShouldReplace(inVer, inMod, curVer, curMod int64) bool {
	if inVer != curVer {
		return inVer > curVer
	}
	return inMod > curMod
}

func v191MangaKey(source int64, url string) string {
	return strconv.FormatInt(source, 10) + "|" + url
}

func v191ChildKey(source int64, mangaURL, chapterURL string) string {
	return v191MangaKey(source, mangaURL) + "\x1f" + chapterURL
}

func (srv *syncYomiV191Server) applyDeletionLocked(d mihon.Deletion) {
	dk := d.Kind + ":" + d.Key
	if cur, ok := srv.deletions[dk]; ok && cur.data.At >= d.At {
		return
	}
	srv.cursor++
	srv.deletions[dk] = v191Deletion{data: d, seq: srv.cursor}
	switch d.Kind {
	case "manga":
		if cur, ok := srv.manga[d.Key]; ok && d.At >= cur.mod {
			delete(srv.manga, d.Key)
		}
	case "chapter":
		if cur, ok := srv.chapters[d.Key]; ok && d.At >= cur.mod {
			delete(srv.chapters, d.Key)
		}
	case "history":
		if cur, ok := srv.history[d.Key]; ok && d.At >= cur.data.LastRead/1000 {
			delete(srv.history, d.Key)
		}
	case "category":
		if cur, ok := srv.categories[d.Key]; ok && d.At >= cur.mod {
			delete(srv.categories, d.Key)
		}
	}
}

func (srv *syncYomiV191Server) mergeBackupLocked(b *mihon.SyncBackup) {
	for _, c := range b.Categories {
		v, mod, uid := mihon.SyncVersion(c.Unknown, "category")
		key := "name:" + c.Name
		if uid != "" {
			key = "uid:" + uid
		}
		if del, ok := srv.deletions["category:"+key]; ok && del.data.At >= mod {
			continue
		}
		if cur, ok := srv.categories[key]; !ok || v191ShouldReplace(v, mod, cur.ver, cur.mod) {
			srv.cursor++
			srv.categories[key] = v191Category{data: c, ver: v, mod: mod, seq: srv.cursor}
		}
	}
	for _, m := range b.Manga {
		mk := v191MangaKey(m.Source, m.URL)
		mv, mmod, _ := mihon.SyncVersion(m.Unknown, "manga")
		mCopy := m
		mCopy.Chapters = nil
		mCopy.History = nil
		if del, ok := srv.deletions["manga:"+mk]; !ok || mmod > del.data.At {
			if cur, ok := srv.manga[mk]; !ok || v191ShouldReplace(mv, mmod, cur.ver, cur.mod) {
				srv.cursor++
				srv.manga[mk] = v191Manga{data: mCopy, ver: mv, mod: mmod, seq: srv.cursor}
			}
		}
		for _, ch := range m.Chapters {
			ck := v191ChildKey(m.Source, m.URL, ch.URL)
			cv, cmod, _ := mihon.SyncVersion(ch.Unknown, "chapter")
			if del, ok := srv.deletions["chapter:"+ck]; ok && del.data.At >= cmod {
				continue
			}
			if cur, ok := srv.chapters[ck]; !ok || v191ShouldReplace(cv, cmod, cur.ver, cur.mod) {
				srv.cursor++
				srv.chapters[ck] = v191Chapter{mangaKey: mk, data: ch, ver: cv, mod: cmod, seq: srv.cursor}
			}
		}
		for _, h := range m.History {
			hk := v191ChildKey(m.Source, m.URL, h.URL)
			if del, ok := srv.deletions["history:"+hk]; ok && del.data.At >= h.LastRead/1000 {
				continue
			}
			cur, ok := srv.history[hk]
			if !ok || h.LastRead > cur.data.LastRead || h.ReadDuration > cur.data.ReadDuration {
				merged := h
				if ok {
					merged.LastRead = max(cur.data.LastRead, h.LastRead)
					merged.ReadDuration = max(cur.data.ReadDuration, h.ReadDuration)
				}
				srv.cursor++
				srv.history[hk] = v191History{mangaKey: mk, data: merged, seq: srv.cursor}
			}
		}
	}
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
	srv.mu.Lock()
	for _, d := range body.Items {
		srv.applyDeletionLocked(d)
	}
	srv.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Acknowledged int `json:"acknowledged"`
	}{Acknowledged: len(body.Items)})
}

func (srv *syncYomiV191Server) handleMerge(t *testing.T, w http.ResponseWriter, r *http.Request) {
	reqCursor, err := strconv.ParseInt(r.Header.Get("X-Sync-Cursor"), 10, 64)
	if err != nil {
		t.Errorf("bad X-Sync-Cursor %q: %v", r.Header.Get("X-Sync-Cursor"), err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	full := r.Header.Get("X-Sync-Full") == "true" || reqCursor == 0
	b, err := mihon.DecodeSync(r.Body, 4<<20)
	if err != nil {
		t.Errorf("decode merge body: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()

	srv.merges = append(srv.merges, v191MergeRecord{Full: full, Cursor: reqCursor, Backup: b})
	srv.mergeBackupLocked(b)

	resp := &mihon.SyncBackup{}
	mangaByKey := map[string]*mihon.Manga{}
	ensureManga := func(mk string) *mihon.Manga {
		if m, ok := mangaByKey[mk]; ok {
			return m
		}
		if sm, ok := srv.manga[mk]; ok {
			cp := sm.data
			mangaByKey[mk] = &cp
			return &cp
		}
		return nil
	}

	for mk, sm := range srv.manga {
		if full || sm.seq > reqCursor {
			ensureManga(mk)
		}
	}
	for _, sc := range srv.chapters {
		if full || sc.seq > reqCursor {
			if m := ensureManga(sc.mangaKey); m != nil {
				m.Chapters = append(m.Chapters, sc.data)
			}
		}
	}
	for _, sh := range srv.history {
		if full || sh.seq > reqCursor {
			if m := ensureManga(sh.mangaKey); m != nil {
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
		if full || sc.seq > reqCursor || len(resp.Manga) > 0 {
			catKeys = append(catKeys, ck)
		}
	}
	slices.Sort(catKeys)
	for _, ck := range catKeys {
		resp.Categories = append(resp.Categories, srv.categories[ck].data)
	}
	delKeys := make([]string, 0, len(srv.deletions))
	for dk, sd := range srv.deletions {
		if full || sd.seq > reqCursor {
			delKeys = append(delKeys, dk)
		}
	}
	slices.Sort(delKeys)
	for _, dk := range delKeys {
		resp.Deletions = append(resp.Deletions, srv.deletions[dk].data)
	}

	w.Header().Set("X-Sync-Cursor", strconv.FormatInt(srv.cursor, 10))
	if err := mihon.EncodeSync(w, resp); err != nil {
		t.Errorf("encode merge response: %v", err)
	}
}

func (srv *syncYomiV191Server) seedRemoteManga(m mihon.Manga) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.mergeBackupLocked(&mihon.SyncBackup{Backup: mihon.Backup{Manga: []mihon.Manga{m}}})
}

func (srv *syncYomiV191Server) seedRemoteDeletion(d mihon.Deletion) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.applyDeletionLocked(d)
}

func (srv *syncYomiV191Server) chapter(key string) (v191Chapter, bool) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	c, ok := srv.chapters[key]
	return c, ok
}

func (srv *syncYomiV191Server) mangaState(key string) (v191Manga, bool) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	m, ok := srv.manga[key]
	return m, ok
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
		s, uid, mangaID, chID, baseSec := setupRemapFixture(t, "p-v191-del", "/fiction/eclipse", true, 15)

		// Add a second fictional manga under foreign source 200 to verify #212 dual-alias unfavorite propagation.
		foreignSrc, err := s.db.ResolveMihonSource(ctx, 200, "Fictional Foreign 200")
		if err != nil {
			t.Fatal(err)
		}
		orbitManga, err := s.db.AddBrowsedManga(ctx, foreignSrc, []model.MangaInfo{{URL: "/fiction/orbit", Title: "Fictional Orbit"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.db.AddToLibrary(ctx, uid, orbitManga[0].ID); err != nil {
			t.Fatal(err)
		}

		cfg := SyncYomiConfig{URL: srv.httpServer.URL, Token: "fictional-v191-del", Confirm: true}
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 1 SyncYomi failed: %v", err)
		}
		cfg.Confirm = false

		// Remote records a chapter deletion tombstone on canonical 100|/fiction/eclipse\x1f/ch/1 at baseSec+120.
		srv.seedRemoteDeletion(mihon.Deletion{
			Kind: "chapter",
			Key:  v191ChildKey(100, "/fiction/eclipse", "/ch/1"),
			At:   baseSec + 120,
		})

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

		// Remote deletion tombstone must survive retry (not resurrected by unmodified local chapter) and clear local progress.
		if ch, exists := srv.chapter(v191ChildKey(100, "/fiction/eclipse", "/ch/1")); exists {
			t.Fatalf("server chapter unexpectedly resurrected over deletion tombstone: %+v", ch)
		}
		states, err := s.db.ChapterStates(ctx, uid, mangaID)
		if err != nil {
			t.Fatal(err)
		}
		if st := states[chID]; st.Read || st.Bookmarked || st.LastPage != 0 {
			t.Fatalf("local chapter after remote deletion tombstone = %+v, want cleared", st)
		}

		// Round 3 must not resurrect the deleted chapter.
		if err := s.SyncYomi(ctx, cfg, nil); err != nil {
			t.Fatalf("Round 3 SyncYomi failed: %v", err)
		}
		if ch, exists := srv.chapter(v191ChildKey(100, "/fiction/eclipse", "/ch/1")); exists {
			t.Fatalf("Round 3 resurrected deleted chapter on server: %+v", ch)
		}

		// Unfavorite /fiction/orbit after remap and verify #212 propagates Favorite=false to BOTH 100| and 200| on server.
		if err := s.db.RemoveFromLibrary(ctx, uid, orbitManga[0].ID); err != nil {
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
}
