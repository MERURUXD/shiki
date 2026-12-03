package backup

import (
	"maps"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
)

// TestImportMakesSukimiAccountMetaOwn: Sukimi's page bookmarks from a
// single-account Suwayomi backup become the user's own key and keep the
// numbered one; with several accounts nothing is guessed.
func TestImportMakesSukimiAccountMetaOwn(t *testing.T) {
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
}
