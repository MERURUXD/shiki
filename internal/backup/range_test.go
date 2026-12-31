package backup

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
)

// A backup can carry NaN or an infinity in any float field and any time
// at all. SQLite would store NaN as NULL, failing the manga, and JSON has
// neither infinities nor years past 9999, so every response carrying one
// would fail: the library listing with it.
func TestImportOutOfRangeValues(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	nan, inf := float32(math.NaN()), float32(math.Inf(1))
	entry := mihon.AppendTracking(nil, mihon.Tracking{SyncID: 2, MediaID: 1001, Title: "Fictional Moon",
		LastChapterRead: inf, Score: nan, Status: 1, StartedAt: math.MaxInt64, FinishedAt: maxMillis})
	b := trackedBackup(entry)
	b.Manga[0].DateAdded = math.MaxInt64
	b.Manga[0].Chapters = []mihon.Chapter{
		{URL: "/comic/moon/nan", Name: "NaN", ChapterNumber: nan},
		{URL: "/comic/moon/inf", Name: "Inf", ChapterNumber: inf, Read: true},
		{URL: "/comic/moon/neg", Name: "-Inf", ChapterNumber: float32(math.Inf(-1))},
		{URL: "/comic/moon/2", Name: "2", ChapterNumber: 2, DateUpload: math.MaxInt64, DateFetch: maxMillis},
	}
	b.Manga[0].History = []mihon.History{{URL: "/comic/moon/2", LastRead: math.MaxInt64}}
	before := time.Now().Truncate(time.Millisecond)
	rep := e.mustImport(t, e.alice, b)
	after := time.Now()
	if rep.Manga != 1 || rep.Chapters != 4 {
		t.Fatalf("import report = %+v", rep)
	}
	lib, err := e.db.Library(e.ctx, e.alice)
	if err != nil || len(lib) != 1 {
		t.Fatalf("library = %v, %v", lib, err)
	}
	chapters, err := e.db.Chapters(e.ctx, lib[0].MangaID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range chapters {
		want := -1.0
		if c.URL == "/comic/moon/2" {
			want = 2
		}
		if c.Number != want {
			t.Errorf("chapter %s numbered %v, want %v", c.URL, c.Number, want)
		}
	}
	tracks, err := e.db.Tracks(e.ctx, e.alice, lib[0].MangaID)
	if err != nil || len(tracks) != 1 {
		t.Fatalf("tracks = %+v, %v", tracks, err)
	}
	if tr := tracks[0]; tr.LastChapterRead != 0 || tr.Score != 0 || !tr.StartedAt.IsZero() || !tr.FinishedAt.IsZero() {
		t.Errorf("track = %+v, want progress, score and dates unset", tr)
	}
	if added := lib[0].AddedAt; added.Before(before) || added.After(after) {
		t.Errorf("added at %v, want the import's time", added)
	}
	_, states, err := e.db.ChaptersOf(e.ctx, e.alice, []model.MangaID{lib[0].MangaID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal([]any{lib, chapters, states, tracks}); err != nil {
		t.Fatal(err)
	}
	// The untouched tracker entry still goes back as it was.
	out := e.mustExport(t, e.alice)
	if got, _ := entries(t, out.Manga[0]); !bytes.Equal(got[2], entry) {
		t.Errorf("exported entry = %x, want %x", got[2], entry)
	}
}
