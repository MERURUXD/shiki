package backup

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/tracking"
)

// startedMs is not a midnight anywhere, so only a verbatim entry keeps it.
const startedMs = 1709370000123

var (
	forkField = protowire.AppendVarint(protowire.AppendTag(nil, 200, protowire.VarintType), 7)
	viewer    = protowire.AppendVarint(protowire.AppendTag(nil, 105, protowire.VarintType), 3)

	alEntry = mihon.AppendTracking(nil, mihon.Tracking{SyncID: 2, LibraryID: 555, MediaID: 1001,
		URL: "https://anilist.invalid/manga/1001", Title: "Fictional Moon", LastChapterRead: 12, TotalChapters: 40,
		Score: 85, Status: 1, StartedAt: startedMs, Unknown: forkField})
	bgmEntry = mihon.AppendTracking(nil, mihon.Tracking{SyncID: 5, MediaID: 2001, Title: "虚构之月",
		LastChapterRead: 3, Score: 8, Status: 3, FinishedAt: 1712000000000, Private: true})
	malEntry = mihon.AppendTracking(nil, mihon.Tracking{SyncID: 1, MediaID: 3001, Title: "Fictional Moon", Score: 9, Status: 7})
	// kitsuEntry is of a tracker Shiki does not support.
	kitsuEntry = mihon.AppendTracking(nil, mihon.Tracking{SyncID: 3, MediaID: 4001, Title: "Fictional Moon", Status: 1})
)

func trackedBackup(unknown ...[]byte) *mihon.Backup {
	return &mihon.Backup{
		Sources: []mihon.Source{{Name: "拷贝漫画", SourceID: copyID}},
		Manga: []mihon.Manga{{Source: copyID, URL: "/comic/moon", Title: "Fictional Moon", Favorite: true,
			Unknown: slices.Concat(unknown...)}},
	}
}

// entries returns a manga's tracker entries as encoded, and its other
// unknown fields.
func entries(t *testing.T, m mihon.Manga) (map[int32][]byte, []byte) {
	t.Helper()
	out := map[int32][]byte{}
	all, rest, err := mihon.SplitTracking(m.Unknown, func(mihon.Tracking) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		if out[e.SyncID] != nil {
			t.Fatalf("two entries of tracker %d", e.SyncID)
		}
		out[e.SyncID] = mihon.AppendTracking(nil, e)
	}
	return out, rest
}

func entry(t *testing.T, raw []byte) mihon.Tracking {
	t.Helper()
	all, _, err := mihon.SplitTracking(raw, func(mihon.Tracking) bool { return true })
	if err != nil || len(all) != 1 {
		t.Fatalf("entry %x: %v", raw, err)
	}
	return all[0]
}

func (e env) tracks(t *testing.T, uid model.UserID) map[model.TrackerID]model.Track {
	t.Helper()
	ts, err := e.db.Tracks(e.ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	out := map[model.TrackerID]model.Track{}
	for _, tr := range ts {
		out[tr.Tracker] = tr
	}
	return out
}

func TestTrackingEntriesRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, trackedBackup(malEntry, kitsuEntry, viewer, alEntry, bgmEntry))

	got := e.tracks(t, e.alice)
	al, bgm := got[model.TrackerAniList], got[model.TrackerBangumi]
	if mal := got[model.TrackerMyAnimeList]; mal.RemoteID != 3001 || mal.Score != 9 || mal.Status != 7 {
		t.Fatalf("myanimelist = %+v", mal)
	}
	if len(got) != 3 || al.RemoteID != 1001 || al.LibraryID != 555 || al.Score != 85 || al.Status != 1 ||
		al.LastChapterRead != 12 || al.TotalChapters != 40 || al.Title != "Fictional Moon" ||
		!al.StartedAt.Equal(tracking.Day(time.UnixMilli(startedMs))) || !al.FinishedAt.IsZero() {
		t.Fatalf("tracks = %+v", got)
	}
	if bgm.RemoteID != 2001 || !bgm.Private || bgm.Score != 8 || bgm.Status != 3 {
		t.Fatalf("bangumi = %+v", bgm)
	}
	if other := e.tracks(t, e.bob); len(other) != 0 {
		t.Fatalf("bob has %+v", other)
	}

	check := func() {
		t.Helper()
		b := e.mustExport(t, e.alice)
		es, rest := entries(t, b.Manga[0])
		want := map[int32][]byte{1: malEntry, 2: alEntry, 3: kitsuEntry, 5: bgmEntry}
		if len(es) != len(want) {
			t.Fatalf("exported %d entries", len(es))
		}
		for id, raw := range want {
			if !bytes.Equal(es[id], raw) {
				t.Errorf("tracker %d: exported %x, imported %x", id, es[id], raw)
			}
		}
		if !bytes.Equal(rest, viewer) {
			t.Errorf("other fields = %x", rest)
		}
	}
	check()
	e.mustImport(t, e.alice, trackedBackup(malEntry, kitsuEntry, viewer, alEntry, bgmEntry))
	if again := e.tracks(t, e.alice); again[model.TrackerAniList] != al || again[model.TrackerBangumi] != bgm {
		t.Fatalf("import twice changed the tracks: %+v", again)
	}
	check()
}

// Backups hold chapter numbers in single precision. What they name must be
// stored, not the nearest float32, or it never equals the source's number.
func TestImportRestoresDecimalNumbers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	raw := mihon.AppendTracking(nil, mihon.Tracking{SyncID: 5, MediaID: 2001, Title: "虚构之月",
		LastChapterRead: 63.2, Score: 7.3, Status: 3, StartedAt: startedMs})
	b := trackedBackup(raw)
	b.Manga[0].Chapters = []mihon.Chapter{
		{URL: "moon/1", Name: "第63.2话", Read: true, ChapterNumber: 63.2, SourceOrder: 1},
		{URL: "moon/2", Name: "第63.3话", ChapterNumber: 63.3},
	}
	e.mustImport(t, e.alice, b)

	tr := e.tracks(t, e.alice)[model.TrackerBangumi]
	if tr.LastChapterRead != 63.2 || tr.Score != 7.3 {
		t.Fatalf("track progress = %v, score = %v", tr.LastChapterRead, tr.Score)
	}
	read, err := e.db.ReadProgress(e.ctx, e.alice, tr.MangaID)
	if err != nil || read.Highest != 63.2 {
		t.Fatalf("highest read chapter = %v, %v", read.Highest, err)
	}

	// Earlier imports stored the widened value. Such a record is still the
	// entry it came from, so its exact reading time must survive.
	tr.LastChapterRead, tr.Score = float64(float32(63.2)), float64(float32(7.3))
	if _, err := e.db.SaveTrack(e.ctx, tr); err != nil {
		t.Fatal(err)
	}
	es, _ := entries(t, e.mustExport(t, e.alice).Manga[0])
	if !bytes.Equal(es[5], raw) {
		t.Fatalf("exported %x, imported %x", es[5], raw)
	}
}

func TestChangedTrackKeepsUnknownFields(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, trackedBackup(alEntry, bgmEntry))
	al := e.tracks(t, e.alice)[model.TrackerAniList]
	al.LastChapterRead = 13
	if _, err := e.db.SaveTrack(e.ctx, al); err != nil {
		t.Fatal(err)
	}

	es, _ := entries(t, e.mustExport(t, e.alice).Manga[0])
	if !bytes.Equal(es[5], bgmEntry) {
		t.Errorf("untouched bangumi entry = %x", es[5])
	}
	got := entry(t, es[2])
	day := tracking.Day(time.UnixMilli(startedMs))
	if got.LastChapterRead != 13 || got.MediaID != 1001 || got.LibraryID != 555 || got.Score != 85 ||
		!bytes.Equal(got.Unknown, forkField) || got.StartedAt != dayMillis(day) || !dayOf(got.StartedAt).Equal(day) {
		t.Fatalf("changed entry = %+v", got)
	}

	// Bound to another entry, the old entry's fields go.
	al.RemoteID = 1005
	if _, err := e.db.SaveTrack(e.ctx, al); err != nil {
		t.Fatal(err)
	}
	es, _ = entries(t, e.mustExport(t, e.alice).Manga[0])
	if got := entry(t, es[2]); got.MediaID != 1005 || got.Unknown != nil {
		t.Fatalf("rebound entry = %+v", got)
	}
}

func TestDeprecatedMediaID(t *testing.T) {
	t.Parallel()
	var old []byte
	old = protowire.AppendVarint(protowire.AppendTag(old, 1, protowire.VarintType), 2)
	old = protowire.AppendVarint(protowire.AppendTag(old, 2, protowire.VarintType), 0)
	old = protowire.AppendVarint(protowire.AppendTag(old, 3, protowire.VarintType), 1002)
	old = protowire.AppendVarint(protowire.AppendTag(old, 100, protowire.VarintType), 9)
	raw := protowire.AppendBytes(protowire.AppendTag(nil, 18, protowire.BytesType), old)

	e := newEnv(t)
	e.mustImport(t, e.alice, trackedBackup(raw))
	al := e.tracks(t, e.alice)[model.TrackerAniList]
	if al.RemoteID != 1002 {
		t.Fatalf("remote id = %d, want the 32-bit field's", al.RemoteID)
	}
	al.Status = 2
	if _, err := e.db.SaveTrack(e.ctx, al); err != nil {
		t.Fatal(err)
	}
	es, _ := entries(t, e.mustExport(t, e.alice).Manga[0])
	got := entry(t, es[2])
	for b := got.Raw; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if num == 3 {
			t.Fatal("re-encoded entry kept the deprecated id")
		}
		b = b[n+protowire.ConsumeFieldValue(num, typ, b[n:]):]
	}
	if got.MediaID != 1002 || got.Status != 2 {
		t.Fatalf("entry = %+v", got)
	}
}

// TestImportMergesTracksLikeMihon: a record the user has wins; the backup
// only raises its last chapter read.
func TestImportMergesTracksLikeMihon(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		remote       int64
		read         float64
		wantRead     float64
		wantUnknowns bool
	}{
		{"further along", 1001, 20, 20, true},
		{"behind", 1001, 5, 12, true},
		{"other entry", 1009, 5, 12, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.mustImport(t, e.alice, trackedBackup(bgmEntry))
			manga := e.tracks(t, e.alice)[model.TrackerBangumi].MangaID
			mine := model.Track{UserID: e.alice, MangaID: manga, Tracker: model.TrackerAniList, RemoteID: tc.remote,
				Status: 2, LastChapterRead: tc.read, Title: "Mine"}
			if _, err := e.db.SaveTrack(e.ctx, mine); err != nil {
				t.Fatal(err)
			}
			e.mustImport(t, e.alice, trackedBackup(alEntry, bgmEntry))

			al := e.tracks(t, e.alice)[model.TrackerAniList]
			if al.RemoteID != tc.remote || al.Status != 2 || al.Title != "Mine" || al.LastChapterRead != tc.wantRead {
				t.Fatalf("merged = %+v", al)
			}
			es, _ := entries(t, e.mustExport(t, e.alice).Manga[0])
			got := entry(t, es[2])
			if got.MediaID != tc.remote || float64(got.LastChapterRead) != tc.wantRead ||
				bytes.Equal(got.Unknown, forkField) != tc.wantUnknowns {
				t.Fatalf("exported = %+v", got)
			}
		})
	}
}

// TestResidueEntriesFromEarlierImports: imports from before track records
// left every entry in the residue. They go back out as they were, and a
// record of the same tracker replaces them.
func TestResidueEntriesFromEarlierImports(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, trackedBackup(bgmEntry))
	manga := e.tracks(t, e.alice)[model.TrackerBangumi].MangaID
	src, err := e.db.ResolveMihonSource(e.ctx, copyID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.ImportManga(e.ctx, e.alice, src, store.ImportManga{Info: model.MangaInfo{URL: "/comic/moon"},
		Residue: slices.Concat(malEntry, alEntry)}); err != nil {
		t.Fatal(err)
	}
	es, _ := entries(t, e.mustExport(t, e.alice).Manga[0])
	if len(es) != 3 || !bytes.Equal(es[2], alEntry) || !bytes.Equal(es[1], malEntry) {
		t.Fatalf("exported %x", es)
	}

	if _, err := e.db.SaveTrack(e.ctx, model.Track{UserID: e.alice, MangaID: manga, Tracker: model.TrackerAniList,
		RemoteID: 1001, Status: 1, LastChapterRead: 30}); err != nil {
		t.Fatal(err)
	}
	es, _ = entries(t, e.mustExport(t, e.alice).Manga[0])
	if got := entry(t, es[2]); len(es) != 3 || got.LastChapterRead != 30 || !bytes.Equal(es[1], malEntry) {
		t.Fatalf("exported %x", es)
	}
}

// TestTrackedMangaIsExported: a manga the user only tracks, out of the
// library and unread, still goes into the backup with its entry.
func TestTrackedMangaIsExported(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	b := trackedBackup(alEntry)
	b.Manga[0].Favorite = false
	e.mustImport(t, e.alice, b)
	out := e.mustExport(t, e.alice)
	if len(out.Manga) != 1 || out.Manga[0].Favorite {
		t.Fatalf("exported %+v", out.Manga)
	}
	if es, _ := entries(t, out.Manga[0]); !bytes.Equal(es[2], alEntry) {
		t.Fatalf("entry = %x", es[2])
	}
}

// TestUndecodableEntryStaysAsIs: an entry Shiki cannot read stays in the
// residue byte for byte.
func TestUndecodableEntryStaysAsIs(t *testing.T) {
	t.Parallel()
	var bad []byte
	bad = protowire.AppendVarint(protowire.AppendTag(bad, 1, protowire.VarintType), 2)
	bad = protowire.AppendVarint(protowire.AppendTag(bad, 6, protowire.VarintType), 12) // a float as a varint
	bad = protowire.AppendVarint(protowire.AppendTag(bad, 100, protowire.VarintType), 1001)
	raw := protowire.AppendBytes(protowire.AppendTag(nil, 18, protowire.BytesType), bad)

	e := newEnv(t)
	e.mustImport(t, e.alice, trackedBackup(raw))
	if got := e.tracks(t, e.alice); len(got) != 0 {
		t.Fatalf("tracks = %+v", got)
	}
	if out := e.mustExport(t, e.alice); !bytes.Equal(out.Manga[0].Unknown, raw) {
		t.Fatalf("exported %x", out.Manga[0].Unknown)
	}
}
