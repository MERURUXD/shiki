package backup

import (
	"maps"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
)

// TestImportMakesSukimiAccountMetaOwn: Sukimi's page bookmarks from a
// single-account Suwayomi backup become the user's own key and keep the
// numbered one; with several accounts nothing is guessed.
func TestImportMakesSukimiAccountMetaOwn(t *testing.T) {
	t.Parallel()
	backupWith := func(metas ...map[string]string) *mihon.Backup {
		m := mihon.Manga{Source: copyID, URL: "/comic", Title: "Fiction", Favorite: true}
		for i, meta := range metas {
			url := "/c" + string(rune('0'+i))
			m.Chapters = append(m.Chapters, mihon.Chapter{URL: url, Name: url, Meta: meta})
		}
		return &mihon.Backup{Manga: []mihon.Manga{m}}
	}
	chapterMeta := func(b *mihon.Backup) []map[string]string {
		var out []map[string]string
		for _, c := range b.Manga[0].Chapters {
			out = append(out, c.Meta)
		}
		return out
	}

	e := newEnv(t)
	single := backupWith(
		map[string]string{"sukimi.pageBookmarks.3": "[1,4]", "reader.mode": "rtl"},
		map[string]string{"sukimi.pageBookmarks.3": "[0]", "sukimi.pageBookmarks.x": "kept", "sukimi.pageBookmarks.03": "kept"},
		nil,
	)
	if rep := e.mustImport(t, e.alice, single); rep.MetaAccounts != nil {
		t.Fatalf("one account reported as ambiguous: %v", rep.MetaAccounts)
	}
	want := []map[string]string{
		{"sukimi.pageBookmarks.3": "[1,4]", "sukimi.pageBookmarks": "[1,4]", "reader.mode": "rtl"},
		{"sukimi.pageBookmarks.3": "[0]", "sukimi.pageBookmarks": "[0]", "sukimi.pageBookmarks.x": "kept", "sukimi.pageBookmarks.03": "kept"},
		nil,
	}
	got := chapterMeta(e.mustExport(t, e.alice))
	if !slices.EqualFunc(got, want, func(a, b map[string]string) bool { return maps.Equal(a, b) }) {
		t.Fatalf("chapter meta = %v, want %v", got, want)
	}
	if single.Manga[0].Chapters[0].Meta["sukimi.pageBookmarks"] != "" {
		t.Fatal("import changed the backup it was given")
	}

	shared := backupWith(
		map[string]string{"sukimi.pageBookmarks.0": "[2]"},
		map[string]string{"sukimi.pageBookmarks.7": "[5]"},
	)
	if rep := e.mustImport(t, e.bob, shared); !slices.Equal(rep.MetaAccounts, []int64{0, 7}) {
		t.Fatalf("accounts = %v", rep.MetaAccounts)
	}
	want = []map[string]string{{"sukimi.pageBookmarks.0": "[2]"}, {"sukimi.pageBookmarks.7": "[5]"}, nil}
	got = chapterMeta(e.mustExport(t, e.bob))
	if !slices.EqualFunc(got, want, func(a, b map[string]string) bool { return maps.Equal(a, b) }) {
		t.Fatalf("several accounts: chapter meta = %v, want %v", got, want)
	}

	// A named account decides instead of the backup: among several accounts
	// only its keys become the user's own, and a single account that is
	// not the named one stays someone else's, which the report warns about.
	importAs := func(t *testing.T, name string, b *mihon.Backup, account int64) (Report, []map[string]string) {
		t.Helper()
		u, err := e.db.CreateUser(e.ctx, name, model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		rep, err := Import(e.ctx, e.db, u.ID, b, Options{MetaAccount: &account}, nil)
		if err != nil || len(rep.Failed) > 0 || rep.MetaAccounts != nil {
			t.Fatalf("import as %d = %+v, %v", account, rep, err)
		}
		return rep, chapterMeta(e.mustExport(t, u.ID))
	}
	rep, got := importAs(t, "carol", shared, 7)
	if rep.MetaAccountWarning != "" {
		t.Fatalf("named account present warned: %q", rep.MetaAccountWarning)
	}
	want = []map[string]string{{"sukimi.pageBookmarks.0": "[2]"}, {"sukimi.pageBookmarks.7": "[5]", "sukimi.pageBookmarks": "[5]"}, nil}
	if !slices.EqualFunc(got, want, func(a, b map[string]string) bool { return maps.Equal(a, b) }) {
		t.Fatalf("named among several: chapter meta = %v, want %v", got, want)
	}
	// The backup numbers bookmarks for account 3 only; naming 5 matches
	// nothing, so the import succeeds with an explicit warning and no key
	// becomes the user's own.
	rep, got = importAs(t, "dave", backupWith(map[string]string{"sukimi.pageBookmarks.3": "[1]"}), 5)
	if rep.MetaAccountWarning == "" {
		t.Fatal("named account absent from numbered keys did not warn")
	}
	// The manga is shared, so its chapters from the imports above come along.
	want = []map[string]string{{"sukimi.pageBookmarks.3": "[1]"}, nil, nil}
	if !slices.EqualFunc(got, want, func(a, b map[string]string) bool { return maps.Equal(a, b) }) {
		t.Fatalf("single account not the named one: chapter meta = %v, want %v", got, want)
	}
	// A backup with no numbered keys implies no account: naming one is not
	// a mismatch and must not read as a failed login.
	rep, got = importAs(t, "erin", backupWith(map[string]string{"reader.mode": "rtl"}), 5)
	if rep.MetaAccountWarning != "" {
		t.Fatalf("no numbered keys warned: %q", rep.MetaAccountWarning)
	}
	want = []map[string]string{{"reader.mode": "rtl"}, nil, nil}
	if !slices.EqualFunc(got, want, func(a, b map[string]string) bool { return maps.Equal(a, b) }) {
		t.Fatalf("no numbered keys: chapter meta = %v, want %v", got, want)
	}
}

// TestMetaAccountsListsNumberedIDs: validate can offer the IDs up front,
// and a backup with none lists none.
func TestMetaAccountsListsNumberedIDs(t *testing.T) {
	t.Parallel()
	if got := MetaAccounts(fictionalBackup()); !slices.Equal(got, []int64{1}) {
		t.Fatalf("accounts = %v", got)
	}
	b := &mihon.Backup{
		Manga: []mihon.Manga{{Chapters: []mihon.Chapter{
			{Meta: map[string]string{"sukimi.pageBookmarks.0": "[]", "sukimi.pageBookmarks.7": "[]"}},
			{Meta: map[string]string{"sukimi.pageBookmarks.03": "[]", "sukimi.pageBookmarks.x": "[]"}},
		}}},
	}
	if got := MetaAccounts(b); !slices.Equal(got, []int64{0, 7}) {
		t.Fatalf("accounts = %v", got)
	}
	if got := MetaAccounts(&mihon.Backup{}); got != nil {
		t.Fatalf("empty backup accounts = %v", got)
	}
}
