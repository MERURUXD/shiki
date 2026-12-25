package backup

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
	"github.com/MERURUXD/shiki/internal/syncyomi"
)

const (
	copyID     = 6696312508930833206 // 拷贝漫画 in copy20
	zaiID      = 524579092615598717  // 再漫画
	unnamedSrc = 42                  // not listed in backupSources
)

var (
	unboundEntry = []byte{0x92, 0x01, 0x04, 0x08, 0x02, 0x10, 0x07} // field 18: an AniList entry bound to nothing
	prefs        = []byte{0xc2, 0x06, 0x02, 0x0a, 0x00}             // field 104
)

// fictionalBackup is a made-up backup touching every mapped field.
func fictionalBackup() *mihon.Backup {
	return &mihon.Backup{
		Categories: []mihon.Category{
			{Name: "Later", Order: 5, Flags: 4},
			{Name: "Reading", Order: 1, Meta: map[string]string{"sukimi.shelf": "1"}, Unknown: []byte{0x18, 0x2a}},
		},
		Sources: []mihon.Source{{Name: "拷贝漫画", SourceID: copyID}, {Name: "再漫画", SourceID: zaiID}},
		Meta:    map[string]string{"sukimi.later.1.7": "1700000000"},
		Unknown: prefs,
		Manga: []mihon.Manga{
			{
				Source: copyID, URL: "/comic/fiction", Title: "Fiction", Author: "A. Author", Artist: "B. Artist",
				Description: "Made up.", Genres: []string{"热血", "冒险"}, Status: 1, ThumbnailURL: "https://img.invalid/f.jpg",
				DateAdded: 1690000000000, Categories: []int64{1, 5}, Favorite: true, Initialized: true,
				Meta:    map[string]string{"sukimi.reader.mode": "webtoon"},
				Unknown: unboundEntry,
				Chapters: []mihon.Chapter{
					{URL: "fiction/chapter/a", Name: "第1话", Read: true, LastPageRead: 17, DateFetch: 1690000001000,
						DateUpload: 1680000000000, ChapterNumber: 1, SourceOrder: 1, Meta: map[string]string{"sukimi.pageBookmarks.1": "3"}},
					{URL: "fiction/chapter/b", Name: "第2话", Scanlator: "汉化组", Bookmark: true, LastPageRead: 4,
						DateFetch: 1690000001000, ChapterNumber: 2.5, Unknown: []byte{0x6a, 0x02, '{', '}'}},
					{URL: "fiction/chapter/c", Name: "第3话", DateFetch: 1690000001000, ChapterNumber: 3},
				},
				History: []mihon.History{
					{URL: "fiction/chapter/a", LastRead: 1700000000000, ReadDuration: 90000},
					{URL: "fiction/chapter/b", LastRead: 1700000500000, ReadDuration: 30000},
					{URL: "fiction/chapter/gone", LastRead: 1600000000000},
				},
			},
			{
				Source: zaiID, URL: "12345", Title: "Not in library", Favorite: false,
				Chapters: []mihon.Chapter{{URL: "12345/1", Name: "1", Read: true, DateFetch: 1690000002000}},
				History:  []mihon.History{{URL: "12345/1", LastRead: 1700000900000}},
			},
			{Source: unnamedSrc, URL: "/x", Title: "Unnamed source", Favorite: true, DateAdded: 1690000003000,
				Chapters: []mihon.Chapter{{URL: "/x/1", Name: "1", DateFetch: 1690000003000}}},
		},
	}
}

type env struct {
	ctx   context.Context
	db    *store.DB
	alice model.UserID
	bob   model.UserID
	path  string
}

func newEnv(t *testing.T) env {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shiki.db")
	db := storetest.OpenAt(t, path)
	a, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.CreateUser(ctx, "bob", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	return env{ctx, db, a.ID, b.ID, path}
}

func (e env) mustImport(t *testing.T, uid model.UserID, b *mihon.Backup) Report {
	t.Helper()
	rep, err := Import(e.ctx, e.db, uid, b, Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Failed) > 0 {
		t.Fatalf("import failures: %+v", rep.Failed)
	}
	return rep
}

func (e env) mustExport(t *testing.T, uid model.UserID) *mihon.Backup {
	t.Helper()
	b, rep, err := Export(e.ctx, e.db, uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.NoMihonSource) > 0 {
		t.Fatalf("export skipped %v", rep.NoMihonSource)
	}
	return b
}

func TestMihonSnapshotsAndLocalReadingRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	b := &mihon.Backup{Manga: []mihon.Manga{{
		Source: copyID, URL: "/comic", Title: "Fiction", Favorite: true,
		Chapters: []mihon.Chapter{{URL: "/one", Name: "One", Read: true}},
		History:  []mihon.History{{URL: "/one", LastRead: 4000, ReadDuration: 100}},
	}}}
	e.mustImport(t, e.alice, b)
	b.Manga[0].History[0].LastRead = 3000
	b.Manga[0].History[0].ReadDuration = 80
	e.mustImport(t, e.alice, b)
	exported, err := e.db.ExportUser(t.Context(), e.alice)
	if err != nil {
		t.Fatal(err)
	}
	id := exported.Manga[0].Chapters[0].ID
	if _, err := e.db.RecordReading(t.Context(), e.alice, []store.ReadSession{
		{Chapter: id, StartedAt: time.UnixMilli(3000), Duration: 10 * time.Millisecond},
		{Chapter: id, StartedAt: time.UnixMilli(5000), Duration: 20 * time.Millisecond},
	}); err != nil {
		t.Fatal(err)
	}
	first := e.mustExport(t, e.alice)
	if got := first.Manga[0].History[0]; got.ReadDuration != 120 || got.LastRead != 5000 {
		t.Fatalf("exported history = %+v", got)
	}
	e.mustImport(t, e.alice, first)
	if got := e.mustExport(t, e.alice).Manga[0].History[0]; got.ReadDuration != 120 || got.LastRead != 5000 {
		t.Fatalf("history after re-import = %+v", got)
	}
}

func TestImportContinuesAfterSourceResolutionFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	conn, err := sql.Open("sqlite", e.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(e.ctx, `CREATE TRIGGER refuse_source BEFORE INSERT ON source_alias
		WHEN NEW.mihon_id = 42 BEGIN SELECT RAISE(ABORT, 'source is unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	b := &mihon.Backup{Manga: []mihon.Manga{
		{Source: 42, URL: "/first", Title: "First"},
		{Source: 42, URL: "/second", Title: "Second"},
		{Source: 43, URL: "/third", Title: "Third", Favorite: true},
	}}
	var progress []int
	rep, err := Import(e.ctx, e.db, e.alice, b, Options{}, func(done, _ int) { progress = append(progress, done) })
	if err != nil || rep.Manga != 1 || len(rep.Failed) != 2 || !slices.Equal(progress, []int{1, 2, 3}) {
		t.Fatalf("import report = %+v, progress = %v, %v", rep, progress, err)
	}
	if exported := e.mustExport(t, e.alice); len(exported.Manga) != 1 || exported.Manga[0].URL != "/third" {
		t.Fatalf("exported manga after partial import = %+v", exported.Manga)
	}
}

func defaultCategories() []mihon.Category {
	return []mihon.Category{
		{Name: "特别关心", Order: 0, Meta: map[string]string{"shiki.preset": "favorite"}},
		{Name: "稍后再看", Order: 1, Meta: map[string]string{"shiki.preset": "later"}},
		{Name: "弃置", Order: 2, Meta: map[string]string{"shiki.preset": "discarded", "sukimi.shelf": "1"}},
	}
}

// expected is what a lossless round trip must give back: the input with
// categories renumbered the way Shiki stores them (0, 1, ... in order) and
// history reduced to one entry per listed chapter.
func expected() *mihon.Backup {
	b := fictionalBackup()
	// The legacy marker maps Reading onto the account's discarded shelf.
	cats := defaultCategories()
	cats[2].Meta["sukimi.shelf"] = "1"
	cats[2].Unknown = b.Categories[1].Unknown
	b.Categories[0].Order = 3
	b.Categories = append(cats, b.Categories[0])
	b.Manga[0].Categories = []int64{2, 3}
	b.Manga[0].History = b.Manga[0].History[:2]
	// The backup's only Suwayomi account becomes the user's own.
	b.Manga[0].Chapters[0].Meta = map[string]string{"sukimi.pageBookmarks.1": "3", "sukimi.pageBookmarks": "3"}
	return b
}

// byKey indexes manga by (source, URL) in canonical form: chapters and
// history sorted by URL, empty collections as nil.
func byKey(b *mihon.Backup) map[[2]any]mihon.Manga {
	out := map[[2]any]mihon.Manga{}
	for _, m := range b.Manga {
		m.Chapters = slices.Clone(m.Chapters)
		for i := range m.Chapters {
			c := &m.Chapters[i]
			c.Meta, c.Unknown = nilMap(c.Meta), emptyNil(c.Unknown)
		}
		slices.SortFunc(m.Chapters, func(a, b mihon.Chapter) int { return strings.Compare(a.URL, b.URL) })
		m.History = slices.Clone(m.History)
		for i := range m.History {
			m.History[i].Unknown = emptyNil(m.History[i].Unknown)
		}
		slices.SortFunc(m.History, func(a, b mihon.History) int { return strings.Compare(a.URL, b.URL) })
		m.Genres, m.Categories, m.Meta, m.Unknown = emptyNil(m.Genres), emptyNil(m.Categories), nilMap(m.Meta), emptyNil(m.Unknown)
		m.Chapters, m.History = emptyNil(m.Chapters), emptyNil(m.History)
		out[[2]any{m.Source, m.URL}] = m
	}
	return out
}

func emptyNil[S ~[]E, E any](v S) S {
	if len(v) == 0 {
		return nil
	}
	return v
}

func nilMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return m
}

func chapter(m mihon.Manga, url string) mihon.Chapter {
	for _, c := range m.Chapters {
		if c.URL == url {
			return c
		}
	}
	return mihon.Chapter{}
}

func TestRoundTripKeepsEverything(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rep := e.mustImport(t, e.alice, fictionalBackup())
	if rep.Manga != 3 || rep.Chapters != 5 || rep.OrphanHistory != 1 || rep.UnknownCategory != 0 {
		t.Fatalf("report = %+v", rep)
	}
	got, want := e.mustExport(t, e.alice), expected()

	if !reflect.DeepEqual(got.Categories, want.Categories) {
		t.Errorf("categories:\n got %+v\nwant %+v", got.Categories, want.Categories)
	}
	if !reflect.DeepEqual(got.Meta, want.Meta) || !bytes.Equal(got.Unknown, want.Unknown) {
		t.Errorf("backup meta/unknown: got %v %x", got.Meta, got.Unknown)
	}
	gm, wm := byKey(got), byKey(want)
	if len(gm) != len(wm) {
		t.Fatalf("exported %d manga, want %d", len(gm), len(wm))
	}
	for k, w := range wm {
		g := gm[k]
		if !reflect.DeepEqual(g, w) {
			t.Errorf("manga %v:\n got %+v\nwant %+v", k, g, w)
		}
	}
	names := map[int64]string{}
	for _, s := range got.Sources {
		names[s.SourceID] = s.Name
	}
	if names[copyID] != "拷贝漫画" || names[unnamedSrc] != "Mihon 42" {
		t.Errorf("sources = %v", got.Sources)
	}
}

// TestImportCapsSourceNames: a backup names the foreign sources every user
// sees, so the name is cut short and stripped of control characters.
func TestImportCapsSourceNames(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	b := fictionalBackup()
	b.Sources[1].Name = " 再\x00漫画" + strings.Repeat("长", 1<<20)
	e.mustImport(t, e.alice, b)
	for _, s := range e.mustExport(t, e.alice).Sources {
		if s.SourceID != zaiID {
			continue
		}
		if n := utf8.RuneCountInString(s.Name); n != maxSourceName || !strings.HasPrefix(s.Name, "再漫画长") {
			t.Fatalf("stored name of %d runes starting %q", n, s.Name[:min(len(s.Name), 16)])
		}
	}
}

func TestImportDropsUnknownStatuses(t *testing.T) {
	t.Parallel()
	for _, status := range []int32{-1, 7, 1 << 30} {
		e := newEnv(t)
		b := fictionalBackup()
		b.Manga[0].Status = status
		e.mustImport(t, e.alice, b)
		if got := e.mustExport(t, e.alice).Manga[0].Status; got != 0 {
			t.Fatalf("status %d stored as %d", status, got)
		}
	}
}

func TestImportTwiceChangesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, fictionalBackup())
	once := e.mustExport(t, e.alice)
	e.mustImport(t, e.alice, fictionalBackup())
	twice := e.mustExport(t, e.alice)
	if !reflect.DeepEqual(once, twice) {
		t.Fatal("second import changed the data (history durations doubled, categories duplicated, ...)")
	}
}

func TestImportNeverLosesProgress(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, fictionalBackup())

	// An older backup: chapter a unread at page 2, chapter c read.
	older := fictionalBackup()
	m := &older.Manga[0]
	m.Chapters[0].Read, m.Chapters[0].LastPageRead = false, 2
	m.Chapters[2].Read = true
	m.History = []mihon.History{{URL: "fiction/chapter/a", LastRead: 1500000000000}}
	e.mustImport(t, e.alice, older)

	got := byKey(e.mustExport(t, e.alice))[[2]any{int64(copyID), "/comic/fiction"}]
	a, c := chapter(got, "fiction/chapter/a"), chapter(got, "fiction/chapter/c")
	if !a.Read || a.LastPageRead != 17 {
		t.Errorf("chapter a = %+v, want still read at page 17", a)
	}
	if !c.Read {
		t.Error("chapter c not marked read by the second backup")
	}
	if got.History[0].LastRead != 1700000000000 {
		t.Errorf("last read went back to %d", got.History[0].LastRead)
	}
}

func TestUsersImportIndependently(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, fictionalBackup())

	other := &mihon.Backup{Manga: []mihon.Manga{{
		Source: copyID, URL: "/comic/fiction", Title: "Different title", Favorite: true,
		Chapters: []mihon.Chapter{{URL: "fiction/chapter/a", Name: "renamed"}},
	}}}
	e.mustImport(t, e.bob, other)

	bob := e.mustExport(t, e.bob)
	if len(bob.Manga) != 1 || !reflect.DeepEqual(bob.Categories, defaultCategories()) || bob.Meta != nil || bob.Unknown != nil {
		t.Fatalf("bob sees alice's data: %+v", bob)
	}
	m := byKey(bob)[[2]any{int64(copyID), "/comic/fiction"}]
	if m.Title != "Fiction" || m.Unknown != nil || m.Meta != nil {
		t.Errorf("bob's manga = %+v; want shared title kept, no residue or meta of alice", m)
	}
	if c := chapter(m, "fiction/chapter/a"); c.Read || c.Name != "第1话" {
		t.Errorf("bob's chapter = %+v", c)
	}
	alice := byKey(e.mustExport(t, e.alice))[[2]any{int64(copyID), "/comic/fiction"}]
	if !bytes.Equal(alice.Unknown, unboundEntry) {
		t.Error("alice's residue changed by bob's import")
	}
}

func TestValidateListsSourcesWithoutPlugin(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	missing, err := Validate(e.ctx, e.db, fictionalBackup())
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 3 {
		t.Fatalf("missing = %+v", missing)
	}
	got := map[int64]MissingSource{}
	for _, m := range missing {
		got[m.MihonID] = m
	}
	if got[copyID].Name != "拷贝漫画" || got[copyID].MangaCount != 1 {
		t.Errorf("copy source = %+v", got[copyID])
	}

	// A plugin source answering to the Mihon id is not missing.
	e.mustImport(t, e.alice, fictionalBackup())
	if _, err := e.db.InstallPlugin(e.ctx, store.PluginRecord{ID: "zai", Version: "1.0.0"},
		[]store.PluginSource{{Key: "zai", Name: "再漫画", Lang: "zh", MihonIDs: []int64{zaiID}}}); err != nil {
		t.Fatal(err)
	}
	missing, _ = Validate(e.ctx, e.db, fictionalBackup())
	for _, m := range missing {
		if m.MihonID == zaiID {
			t.Error("source served by a plugin still reported missing")
		}
	}
}

// BenchmarkImport imports a made-up library of 500 manga with 100 read
// chapters each.
func BenchmarkImport(b *testing.B) {
	big := &mihon.Backup{}
	for i := range 500 {
		m := mihon.Manga{Source: copyID, URL: "/comic/" + strconv.Itoa(i), Title: "M" + strconv.Itoa(i), Favorite: true}
		for j := range 100 {
			url := m.URL + "/" + strconv.Itoa(j)
			m.Chapters = append(m.Chapters, mihon.Chapter{URL: url, Name: strconv.Itoa(j), Read: true, ChapterNumber: float32(j)})
			m.History = append(m.History, mihon.History{URL: url, LastRead: 1700000000000 + int64(j), ReadDuration: 1000})
		}
		big.Manga = append(big.Manga, m)
	}
	b.StopTimer()
	for range b.N {
		ctx := context.Background()
		db, err := store.Open(ctx, filepath.Join(b.TempDir(), "shiki.db"))
		if err != nil {
			b.Fatal(err)
		}
		u, _ := db.CreateUser(ctx, "alice", model.RoleUser, "")
		b.StartTimer()
		if _, err := Import(ctx, db, u.ID, big, Options{}, nil); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		db.Close()
	}
}

// TestExportKeepsMetaOnlyManga: a manga the user keeps nothing on but meta,
// on itself or on one of its chapters, is still in their backup.
func TestExportKeepsMetaOnlyManga(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, &mihon.Backup{Manga: []mihon.Manga{
		{Source: copyID, URL: "/comic/meta", Title: "Meta", Meta: map[string]string{"sukimi.reader.mode": "webtoon"}},
		{Source: copyID, URL: "/comic/chapter-meta", Title: "Chapter meta", Chapters: []mihon.Chapter{
			{URL: "chapter-meta/1", Name: "1", Meta: map[string]string{"sukimi.pageBookmarks.1": "3"}},
		}},
	}})
	got := byKey(e.mustExport(t, e.alice))
	if m, ok := got[[2]any{int64(copyID), "/comic/meta"}]; !ok || m.Meta["sukimi.reader.mode"] != "webtoon" {
		t.Errorf("manga with meta = %+v, %v", m, ok)
	}
	m, ok := got[[2]any{int64(copyID), "/comic/chapter-meta"}]
	if !ok || chapter(m, "chapter-meta/1").Meta["sukimi.pageBookmarks.1"] != "3" {
		t.Errorf("manga with chapter meta = %+v, %v", m, ok)
	}
}

// TestImportSharedCategoryOrder: a manga filed under an order two
// categories share goes into the first of them, as in Mihon, leaving out
// a nameless one, which is not imported.
func TestImportSharedCategoryOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, &mihon.Backup{
		Categories: []mihon.Category{{Name: "", Order: 1}, {Name: "First", Order: 1}, {Name: "Second", Order: 1}},
		Manga:      []mihon.Manga{{Source: copyID, URL: "/comic/x", Title: "X", Favorite: true, Categories: []int64{1}}},
	})
	b := e.mustExport(t, e.alice)
	m := byKey(b)[[2]any{int64(copyID), "/comic/x"}]
	var names []string
	for _, c := range b.Categories {
		if slices.Contains(m.Categories, c.Order) {
			names = append(names, c.Name)
		}
	}
	if !slices.Equal(names, []string{"First"}) {
		t.Fatalf("manga in %v, want First", names)
	}
}

// TestImportKeepsOnlyLegacyMarksOfItsManga: a legacy personal mark names a
// manga by the exporting server's ID. Imported, it is kept only when that ID
// is, here, the manga of one of the backup's entries.
func TestImportKeepsOnlyLegacyMarksOfItsManga(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, &mihon.Backup{Manga: []mihon.Manga{
		{Source: copyID, URL: "/x", Title: "X", Favorite: true},
		{Source: copyID, URL: "/y", Title: "Y", Favorite: true},
	}})
	ids := map[string]model.MangaID{}
	exported, err := e.db.ExportUser(e.ctx, e.alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range exported.Manga {
		ids[m.URL] = m.ID
	}
	x, y := strconv.FormatInt(int64(ids["/x"]), 10), strconv.FormatInt(int64(ids["/y"]), 10)
	e.mustImport(t, e.bob, &mihon.Backup{
		Manga: []mihon.Manga{{Source: copyID, URL: "/x", Title: "X", Favorite: true}},
		Meta: map[string]string{
			"sukimi.favorite." + x: "100", // the entry's own manga
			"sukimi.nsfw.m." + y:   "1",   // another manga on this server
			"sukimi.later.999999":  "200", // no manga on this server
			"sukimi.later.1.7":     "300", // not a legacy manga key
			"sukimi.other":         "v",
		},
	})
	got, err := e.db.ListMeta(e.ctx, e.bob, store.MetaFilter{Scope: model.MetaGlobal, Prefix: "sukimi."})
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for k, v := range got {
		keys[k.Key] = v
	}
	want := map[string]string{"sukimi.favorite." + x: "100", "sukimi.later.1.7": "300", "sukimi.other": "v"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("imported global meta = %v, want %v", keys, want)
	}
}

func TestMarkedOrdinaryShelfSurvivesPresetRestoreAndBackup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cats, err := e.db.Categories(e.ctx, e.alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, cat := range cats {
		if cat.Preset == "discarded" {
			if err := e.db.DeleteCategory(e.ctx, e.alice, cat.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	e.mustImport(t, e.alice, &mihon.Backup{
		Categories: []mihon.Category{{Name: "Paused", Order: 1, Meta: map[string]string{"sukimi.shelf": "1"}}},
		Manga:      []mihon.Manga{{Source: copyID, URL: "/fiction", Title: "Fiction", Favorite: true, Categories: []int64{1}}},
	})
	if _, err := e.db.RestorePresets(e.ctx, e.alice); err != nil {
		t.Fatal(err)
	}
	file := throughMihonWire(t, e.mustExport(t, e.alice))
	e.mustImport(t, e.bob, file)
	out := e.mustExport(t, e.bob)
	if len(out.Categories) != 4 || len(out.Manga) != 1 || len(out.Manga[0].Categories) != 1 {
		t.Fatalf("restored backup = %+v", out)
	}
	for _, cat := range out.Categories {
		if cat.Order == out.Manga[0].Categories[0] && cat.Name == "Paused" && cat.Meta["sukimi.shelf"] == "1" && cat.Meta["shiki.preset"] == "" {
			return
		}
	}
	t.Fatalf("ordinary shelf membership lost: %+v", out)
}

func assertMangaCategories(t *testing.T, b *mihon.Backup, want map[[2]any][]string) {
	t.Helper()
	byOrder := make(map[int64]string, len(b.Categories))
	for i, c := range b.Categories {
		if prev, dup := byOrder[c.Order]; dup {
			t.Fatalf("duplicate exported category order %d shared by %q and %q: %+v", c.Order, prev, c.Name, b.Categories)
		}
		if c.Order != int64(i) {
			t.Fatalf("exported category[%d] %q has order=%d, want %d: %+v", i, c.Name, c.Order, i, b.Categories)
		}
		byOrder[c.Order] = c.Name
	}
	got := byKey(b)
	for key, wantNames := range want {
		m, ok := got[key]
		if !ok {
			t.Fatalf("missing manga %v in backup", key)
		}
		var gotNames []string
		for _, ord := range m.Categories {
			gotNames = append(gotNames, byOrder[ord])
		}
		if !slices.Equal(gotNames, wantNames) {
			t.Fatalf("manga %q categories = %v, want %v", m.Title, gotNames, wantNames)
		}
	}
}

func TestSyncExportImportCategoryRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	scope := []byte("fiction-sync")
	if _, err := e.db.SyncDevice(e.ctx, e.alice, scope, true); err != nil {
		t.Fatal(err)
	}
	r, err := e.db.PrepareSync(e.ctx, e.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	reply := &mihon.SyncBackup{}
	reply.Categories = []mihon.Category{
		{Name: "Action", Order: 0, Unknown: mihon.SetSyncVersion(nil, "category", 1, 1700000100, "920001")},
		{Name: "Romance", Order: 1, Unknown: mihon.SetSyncVersion(nil, "category", 1, 1700000100, "920002")},
	}
	reply.Sources = []mihon.Source{{Name: "Fiction Source", SourceID: copyID}}
	reply.Manga = []mihon.Manga{
		{Source: copyID, URL: "/comic/action-hero", Title: "Action Hero", Favorite: true, Categories: []int64{0}},
		{Source: copyID, URL: "/comic/love-story", Title: "Love Story", Favorite: true, Categories: []int64{1}},
	}
	if err := e.db.CommitSync(e.ctx, r, syncyomi.Response{Cursor: 5, Backup: reply}); err != nil {
		t.Fatal(err)
	}

	want := map[[2]any][]string{
		{int64(copyID), "/comic/action-hero"}: {"Action"},
		{int64(copyID), "/comic/love-story"}:  {"Romance"},
	}
	exported := throughMihonWire(t, e.mustExport(t, e.alice))
	assertMangaCategories(t, exported, want)

	rep := e.mustImport(t, e.bob, exported)
	if rep.UnknownCategory != 0 {
		t.Fatalf("UnknownCategory = %d, want 0", rep.UnknownCategory)
	}
	reexported := throughMihonWire(t, e.mustExport(t, e.bob))
	assertMangaCategories(t, reexported, want)
}

func TestExportImportDuplicateLegacySortRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	action, err := e.db.CreateCategory(e.ctx, e.alice, "Action")
	if err != nil {
		t.Fatal(err)
	}
	romance, err := e.db.CreateCategory(e.ctx, e.alice, "Romance")
	if err != nil {
		t.Fatal(err)
	}
	e.mustImport(t, e.alice, &mihon.Backup{
		Categories: []mihon.Category{
			{Name: "Action", Order: 10},
			{Name: "Romance", Order: 11},
		},
		Sources: []mihon.Source{{Name: "Fiction Source", SourceID: copyID}},
		Manga: []mihon.Manga{
			{Source: copyID, URL: "/comic/action-hero", Title: "Action Hero", Favorite: true, Categories: []int64{10}},
			{Source: copyID, URL: "/comic/love-story", Title: "Love Story", Favorite: true, Categories: []int64{11}},
		},
	})

	// Simulate legacy database state where Action/Romance collide with preset sort=0/1.
	conn, err := sql.Open("sqlite", e.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(e.ctx, `UPDATE category SET sort = 0 WHERE user_id = ? AND id = ?`, e.alice, action.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(e.ctx, `UPDATE category SET sort = 1 WHERE user_id = ? AND id = ?`, e.alice, romance.ID); err != nil {
		t.Fatal(err)
	}

	want := map[[2]any][]string{
		{int64(copyID), "/comic/action-hero"}: {"Action"},
		{int64(copyID), "/comic/love-story"}:  {"Romance"},
	}
	exported := throughMihonWire(t, e.mustExport(t, e.alice))
	assertMangaCategories(t, exported, want)

	rep := e.mustImport(t, e.bob, exported)
	if rep.UnknownCategory != 0 {
		t.Fatalf("UnknownCategory = %d, want 0", rep.UnknownCategory)
	}
	reexported := throughMihonWire(t, e.mustExport(t, e.bob))
	assertMangaCategories(t, reexported, want)
}

func TestSyncDeletedHistoryNotResurrectedByExportImport(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	scope := []byte("fiction-history-tombstone")
	if _, err := e.db.SyncDevice(e.ctx, e.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	const (
		mangaURL   = "/comic/fictional-history"
		deletedCh  = "fictional-history/ch/1"
		retainedCh = "fictional-history/ch/2"
	)

	// Round 1: pull initial manga, chapters, and reading history from SyncYomi.
	r1, err := e.db.PrepareSync(e.ctx, e.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	initReply := &mihon.SyncBackup{}
	initReply.Sources = []mihon.Source{{Name: "Fiction Source", SourceID: copyID}}
	initReply.Manga = []mihon.Manga{{
		Source:   copyID,
		URL:      mangaURL,
		Title:    "Fictional History",
		Favorite: true,
		Chapters: []mihon.Chapter{
			{URL: deletedCh, Name: "Chapter 1", ChapterNumber: 1, SourceOrder: 1, DateFetch: 1690000001000},
			{URL: retainedCh, Name: "Chapter 2", ChapterNumber: 2, SourceOrder: 2, DateFetch: 1690000002000},
		},
		History: []mihon.History{
			{URL: deletedCh, LastRead: 1700000100000, ReadDuration: 45000},
			{URL: retainedCh, LastRead: 1700000200000, ReadDuration: 60000},
		},
	}}
	if err := e.db.CommitSync(e.ctx, r1, syncyomi.Response{Cursor: 1, Backup: initReply}); err != nil {
		t.Fatal(err)
	}

	hist, _, err := e.db.History(e.ctx, e.alice, store.HistoryQuery{Limit: 10, PerChapter: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 {
		t.Fatalf("initial history count = %d, want 2", len(hist))
	}

	// Round 2: apply a SyncYomi history deletion tombstone for chapter 1.
	r2, err := e.db.PrepareSync(e.ctx, e.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	delKey := fmt.Sprintf("%d|%s\x1f%s", copyID, mangaURL, deletedCh)
	delReply := &mihon.SyncBackup{
		Deletions: []mihon.Deletion{{Kind: "history", Key: delKey}},
	}
	if err := e.db.CommitSync(e.ctx, r2, syncyomi.Response{Cursor: 2, Backup: delReply}); err != nil {
		t.Fatal(err)
	}

	// After tombstone: db.History excludes deletedCh, while read_event rows stay for local stats.
	hist, _, err = e.db.History(e.ctx, e.alice, store.HistoryQuery{Limit: 10, PerChapter: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 1 || hist[0].Chapter.URL != retainedCh {
		t.Fatalf("history after tombstone = %+v, want only %q", hist, retainedCh)
	}

	countReadEvents := func() int {
		t.Helper()
		conn, err := sql.Open("sqlite", e.path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var n int
		if err := conn.QueryRowContext(e.ctx, `SELECT count(*) FROM read_event WHERE user_id = ?`, e.alice).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countReadEvents(); n != 2 {
		t.Fatalf("read_event count after tombstone = %d, want 2 (local stats preserved)", n)
	}

	countSyncHistory := func(b *mihon.SyncBackup) []mihon.History {
		var out []mihon.History
		for _, m := range b.Manga {
			out = append(out, m.History...)
		}
		return out
	}

	// Pre-export PrepareSync must not include deletedCh.
	r3, err := e.db.PrepareSync(e.ctx, e.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if got := countSyncHistory(r3.Request.Backup); len(got) != 0 {
		t.Fatalf("pre-export PrepareSync delta history = %+v, want empty", got)
	}
	if err := e.db.CommitSync(e.ctx, r3, syncyomi.Response{Cursor: 3, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}

	// Export .tachibk and verify deletedCh is omitted while retainedCh keeps timestamp and duration.
	exported := throughMihonWire(t, e.mustExport(t, e.alice))
	m, ok := byKey(exported)[[2]any{int64(copyID), mangaURL}]
	if !ok {
		t.Fatalf("exported backup missing manga %q", mangaURL)
	}
	wantHistory := []mihon.History{{URL: retainedCh, LastRead: 1700000200000, ReadDuration: 60000}}
	if !reflect.DeepEqual(m.History, wantHistory) {
		t.Fatalf("exported history = %+v, want %+v", m.History, wantHistory)
	}

	// Re-import into the same user and into a fresh user: deletedCh must stay absent.
	e.mustImport(t, e.alice, exported)
	hist, _, err = e.db.History(e.ctx, e.alice, store.HistoryQuery{Limit: 10, PerChapter: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 1 || hist[0].Chapter.URL != retainedCh {
		t.Fatalf("history after re-import = %+v, want only %q", hist, retainedCh)
	}

	e.mustImport(t, e.bob, exported)
	bobHist, _, err := e.db.History(e.ctx, e.bob, store.HistoryQuery{Limit: 10, PerChapter: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(bobHist) != 1 || bobHist[0].Chapter.URL != retainedCh {
		t.Fatalf("bob history after import = %+v, want only %q", bobHist, retainedCh)
	}

	// Subsequent PrepareSync must not re-upload the deleted history.
	r4, err := e.db.PrepareSync(e.ctx, e.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if got := countSyncHistory(r4.Request.Backup); len(got) != 0 {
		t.Fatalf("post-import PrepareSync re-uploaded history = %+v, want empty", got)
	}

	// Local read_event rows for deletedCh remain intact.
	if n := countReadEvents(); n < 2 {
		t.Fatalf("read_event count after round-trip = %d, want >= 2", n)
	}
}

func TestSyncDeletedHistoryPreservesResidueWithoutTimestamp(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	scope := []byte("fiction-history-residue")
	if _, err := e.db.SyncDevice(e.ctx, e.alice, scope, true); err != nil {
		t.Fatal(err)
	}

	const (
		mangaURL = "/comic/fictional-residue"
		chURL    = "fictional-residue/ch/1"
	)
	unknownField := []byte{0x58, 0x02} // field 11 varint 2

	// Import a backup carrying both reading history and unknown history residue.
	e.mustImport(t, e.alice, throughMihonWire(t, &mihon.Backup{
		Sources: []mihon.Source{{Name: "Fiction Source", SourceID: copyID}},
		Manga: []mihon.Manga{{
			Source:   copyID,
			URL:      mangaURL,
			Title:    "Fictional Residue",
			Favorite: true,
			Chapters: []mihon.Chapter{{URL: chURL, Name: "Chapter 1", ChapterNumber: 1, SourceOrder: 1, DateFetch: 1690000001000}},
			History:  []mihon.History{{URL: chURL, LastRead: 1700000300000, ReadDuration: 30000, Unknown: unknownField}},
		}},
	}))

	// Sync once, then apply a SyncYomi history deletion tombstone.
	r1, err := e.db.PrepareSync(e.ctx, e.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.CommitSync(e.ctx, r1, syncyomi.Response{Cursor: 1, Backup: &mihon.SyncBackup{}}); err != nil {
		t.Fatal(err)
	}
	r2, err := e.db.PrepareSync(e.ctx, e.alice, scope)
	if err != nil {
		t.Fatal(err)
	}
	delKey := fmt.Sprintf("%d|%s\x1f%s", copyID, mangaURL, chURL)
	if err := e.db.CommitSync(e.ctx, r2, syncyomi.Response{
		Cursor: 2,
		Backup: &mihon.SyncBackup{Deletions: []mihon.Deletion{{Kind: "history", Key: delKey}}},
	}); err != nil {
		t.Fatal(err)
	}

	// Export must keep the unknown history residue bytes, but with zero LastRead and ReadDuration.
	exported := throughMihonWire(t, e.mustExport(t, e.alice))
	m, ok := byKey(exported)[[2]any{int64(copyID), mangaURL}]
	if !ok {
		t.Fatalf("exported backup missing manga %q", mangaURL)
	}
	wantHistory := []mihon.History{{URL: chURL, LastRead: 0, ReadDuration: 0, Unknown: unknownField}}
	if !reflect.DeepEqual(m.History, wantHistory) {
		t.Fatalf("exported history with residue = %+v, want %+v", m.History, wantHistory)
	}

	// Re-importing the exported backup must not resurrect db.History.
	e.mustImport(t, e.alice, exported)
	hist, _, err := e.db.History(e.ctx, e.alice, store.HistoryQuery{Limit: 10, PerChapter: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 0 {
		t.Fatalf("history after re-importing residue-only entry = %+v, want empty", hist)
	}
}
