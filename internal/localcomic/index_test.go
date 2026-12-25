package localcomic

import (
	"database/sql"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func bookChapter(t *testing.T, db *store.DB, m *Manager, title string) (model.MangaID, model.ChapterID) {
	t.Helper()
	books, _, err := m.Browse(t.Context(), title, 1)
	if err != nil || len(books) != 1 {
		t.Fatalf("browse %s: %+v %v", title, books, err)
	}
	chapters, err := db.Chapters(t.Context(), books[0].ID)
	if err != nil || len(chapters) != 1 {
		t.Fatalf("chapters of %s: %+v %v", title, chapters, err)
	}
	return books[0].ID, chapters[0].ID
}

func missing(t *testing.T, db *store.DB, id model.ChapterID) bool {
	t.Helper()
	c, err := db.Chapter(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return !c.MissingSince.IsZero()
}

func addAndScan(t *testing.T, m *Manager, path string, books int) Root {
	t.Helper()
	root, err := m.Add(path)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := m.Rescan(t.Context(), root.ID, nil); err != nil || res.Books != books || res.Failed != 0 {
		t.Fatalf("scan: %+v %v", res, err)
	}
	return root
}

func TestDamagedIndexKeepsBooksAndProgress(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, dir := managerDB(t)
	user, err := db.EnsureLocalUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pathA, pathB := t.TempDir(), t.TempDir()
	png := fixturePNG(t)
	putFixture(t, pathA, "StoryA/1.png", png)
	putFixture(t, pathA, "Dropped/1.png", png)
	putFixture(t, pathB, "StoryB/1.png", png)
	m := mustOpen(t, db, dir, true)
	addAndScan(t, m, pathA, 2)
	rootB := addAndScan(t, m, pathB, 1)
	source := m.SourceID()
	midA, cidA := bookChapter(t, db, m, "StoryA")
	_, cidDropped := bookChapter(t, db, m, "Dropped")
	midB, cidB := bookChapter(t, db, m, "StoryB")
	if err := db.AddToLibrary(ctx, user.ID, midB); err != nil {
		t.Fatal(err)
	}
	yes := true
	if err := db.PatchChapterStates(ctx, user.ID, []model.ChapterID{cidB}, store.StatePatch{Read: &yes, Bookmarked: &yes}); err != nil {
		t.Fatal(err)
	}

	index := filepath.Join(dir, "localcomic.json")
	damaged := []byte(`{"local:broken`)
	if err := os.WriteFile(index, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	m = mustOpen(t, db, dir, true)
	if m.Problem() == nil || len(m.Roots()) != 0 {
		t.Fatalf("problem = %v, roots = %+v", m.Problem(), m.Roots())
	}
	// The source stays known, as it is what hides local books from others.
	if m.SourceID() != source {
		t.Fatalf("source = %d, want %d", m.SourceID(), source)
	}
	if kept, err := os.ReadFile(index + damagedSuffix); err != nil || string(kept) != string(damaged) {
		t.Fatalf("kept file = %q, %v", kept, err)
	}
	if _, err := m.PageCount(ctx, cidB); err == nil {
		t.Fatal("page readable without a grant")
	}
	if missing(t, db, cidA) || missing(t, db, cidB) {
		t.Fatal("starting without the index marked books missing")
	}

	// Also after a restart, a full scan of one directory says nothing about
	// the books of another that has not been added back.
	m = mustOpen(t, db, dir, true)
	if m.Problem() != nil {
		t.Fatalf("problem reported again: %v", m.Problem())
	}
	rootA := addAndScan(t, m, pathA, 2)
	if missing(t, db, cidB) {
		t.Fatal("scanning A marked the books of B missing")
	}
	// What a known directory loses is still noticed.
	if err := os.RemoveAll(filepath.Join(pathA, "Dropped")); err != nil {
		t.Fatal(err)
	}
	addAndScan(t, m, pathA, 1)
	if !missing(t, db, cidDropped) || missing(t, db, cidA) {
		t.Fatal("want only the deleted book of A missing")
	}
	if err := m.Remove(rootA.ID); err != nil {
		t.Fatal(err)
	}
	if !missing(t, db, cidA) || missing(t, db, cidB) {
		t.Fatal("want removing A to mark only the books of A")
	}

	if again := addAndScan(t, m, pathB, 1); again.ID != rootB.ID {
		t.Fatalf("root id changed: %s, want %s", again.ID, rootB.ID)
	}
	if mid, cid := bookChapter(t, db, m, "StoryB"); mid != midB || cid != cidB {
		t.Fatalf("ids changed: %d/%d, want %d/%d", mid, cid, midB, cidB)
	}
	if im, err := m.PageImage(ctx, cidB, 0); err != nil || im.Size != int64(len(png)) {
		t.Fatalf("page after adding B again: %+v %v", im, err)
	}
	v, err := db.MangaView(ctx, user.ID, midB)
	if err != nil || !v.InLibrary || !v.States[cidB].Read || !v.States[cidB].Bookmarked {
		t.Fatalf("lost library or reading state: %+v %v", v, err)
	}
	if midA == midB {
		t.Fatal("fixture books share an id")
	}
}

func TestDamagedIndexGrantsNothing(t *testing.T) {
	t.Parallel()
	db, dir := managerDB(t)
	parent := t.TempDir()
	path := filepath.Join(parent, "disk")
	putFixture(t, path, "Story/1.png", fixturePNG(t))
	m := mustOpen(t, db, dir, false, path)
	addAndScan(t, m, path, 1)
	index := filepath.Join(dir, "localcomic.json")
	good, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(good, &entries); err != nil {
		t.Fatal(err)
	}
	entries["local:other"] = json.RawMessage("null")
	oneBad, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	// With the disk unmounted, only a saved grant could authorize the path.
	if err := os.Rename(path, filepath.Join(parent, "unmounted")); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"empty": {}, "null": []byte("null"), "truncated": good[:len(good)-1], "wrong type": []byte("[]"), "one bad entry": oneBad,
	}
	want := []string{}
	for i, name := range slices.Sorted(maps.Keys(cases)) {
		if err := os.WriteFile(index, cases[name], 0o600); err != nil {
			t.Fatal(err)
		}
		m := mustOpen(t, db, dir, false, path)
		if m.Problem() == nil || len(m.roots) != 0 || m.allowed[path] != "" {
			t.Errorf("%s: problem = %v, roots = %v, allowed = %v", name, m.Problem(), m.roots, m.allowed)
		}
		want = append(want, string(cases[name]))
		files, err := filepath.Glob(index + damagedSuffix + "*")
		if err != nil || len(files) != i+1 {
			t.Fatalf("%s: kept files = %v, %v", name, files, err)
		}
	}
	files, _ := filepath.Glob(index + damagedSuffix + "*")
	got := []string{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(data))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("kept contents = %q, want %q", got, want)
	}
}

func TestUnreadableIndexIsNotReplaced(t *testing.T) {
	t.Parallel()
	db, dir := managerDB(t)
	path := t.TempDir()
	index := filepath.Join(dir, "localcomic.json")
	// A directory in its place fails to read on every platform, also as root.
	if err := os.Mkdir(index, 0o700); err != nil {
		t.Fatal(err)
	}
	m := mustOpen(t, db, dir, true)
	if m.Problem() == nil {
		t.Fatal("no problem reported")
	}
	if _, err := m.Add(path); err == nil {
		t.Fatal("added a directory over an index that was not read")
	}
	if st, err := os.Stat(index); err != nil || !st.IsDir() {
		t.Fatalf("index replaced: %v %v", st, err)
	}
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	m = mustOpen(t, db, dir, true)
	if _, err := m.Add(path); err != nil || m.Problem() != nil {
		t.Fatalf("after the fix: %v, problem %v", err, m.Problem())
	}
}

// Once a book has left the index, no later scan can tell whose it was, so a
// failure to mark it missing must leave it there to be retried.
func TestLostIndexRetriesMarkingMissing(t *testing.T) {
	t.Parallel()
	db, dir := managerDB(t)
	path := t.TempDir()
	png := fixturePNG(t)
	putFixture(t, path, "Keep/1.png", png)
	putFixture(t, path, "Gone/1.png", png)
	if err := os.WriteFile(filepath.Join(dir, "localcomic.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := mustOpen(t, db, dir, true)
	root := addAndScan(t, m, path, 2)
	_, keep := bookChapter(t, db, m, "Keep")
	_, gone := bookChapter(t, db, m, "Gone")
	if err := os.RemoveAll(filepath.Join(path, "Gone")); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", filepath.Join(dir, "fiction.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := raw.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	const block = `CREATE TRIGGER block_missing BEFORE UPDATE OF missing_since ON chapter
		WHEN NEW.missing_since IS NOT NULL BEGIN SELECT RAISE(FAIL, 'blocked'); END`
	exec(block)
	if _, err := m.Rescan(t.Context(), root.ID, nil); err == nil {
		t.Fatal("scan hid the database failure")
	}
	exec("DROP TRIGGER block_missing")
	m = mustOpen(t, db, dir, true)
	addAndScan(t, m, path, 1)
	if !missing(t, db, gone) || missing(t, db, keep) {
		t.Fatal("want only the deleted book missing after the retry")
	}

	exec(block)
	if err := m.Remove(root.ID); err == nil {
		t.Fatal("removal hid the database failure")
	}
	exec("DROP TRIGGER block_missing")
	if err := m.Remove(root.ID); err != nil {
		t.Fatal(err)
	}
	if !missing(t, db, keep) {
		t.Fatal("removed directory still has active books")
	}
}
