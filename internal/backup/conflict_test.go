package backup

import (
	"maps"
	"strconv"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// conflictBackup is an old backup of one manga, exported by a server that
// knew it as id.
func conflictBackup(id string) *mihon.Backup {
	return &mihon.Backup{
		Categories: []mihon.Category{{Name: "Reading", Order: 1, Meta: map[string]string{"note": "old", "only.backup": "old"}}},
		Meta: map[string]string{
			"sukimi.tags." + id:     `{"add":["old"],"hide":[]}`,
			"sukimi.nsfw.m." + id:   "0",
			"sukimi.favorite." + id: "100",
			"sukimi.later." + id:    "100",
			"sukimi.setting":        "old",
			"only.backup":           "old",
		},
		Manga: []mihon.Manga{{
			Source: copyID, URL: "/comic", Title: "Fiction", Favorite: true, Categories: []int64{1},
			Meta: map[string]string{"sukimi.reader.mode": "old", "only.backup": "old"},
			Chapters: []mihon.Chapter{{URL: "/one", Name: "One", Read: true, LastPageRead: 3, Meta: map[string]string{
				"note": "old", "only.backup": "old", "sukimi.pageBookmarks.1": "1,4",
			}}},
		}},
	}
}

// userMeta reads every meta entry a backup can write, by scope and key.
func (e env) userMeta(t *testing.T, uid model.UserID) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, scope := range []model.MetaScope{model.MetaGlobal, model.MetaCategory, model.MetaManga, model.MetaChapter} {
		kv, err := e.db.ListMeta(e.ctx, uid, store.MetaFilter{Scope: scope})
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range kv {
			out[string(scope)+" "+k.Key] = v
		}
	}
	delete(out, "category sukimi.shelf")
	return out
}

// TestImportConflicts: importing an old backup keeps the values the user has
// changed since and fills in the missing ones, unless the backup is
// preferred. Reading progress and page bookmarks add up either way.
func TestImportConflicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		prefer bool
		want   string
		tags   string
		nsfw   string
		at     string
	}{
		{"keep", false, "new", `{"add":["new"],"hide":[]}`, "1", "200"},
		{"prefer backup", true, "old", `{"add":["old"],"hide":[]}`, "0", "100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.mustImport(t, e.alice, &mihon.Backup{Manga: conflictBackup("1").Manga})
			data, err := e.db.ExportUser(e.ctx, e.alice)
			if err != nil {
				t.Fatal(err)
			}
			mid, cid := data.Manga[0].ID, data.Manga[0].Chapters[0].ID
			id := strconv.FormatInt(int64(mid), 10)
			old := conflictBackup(id)
			e.mustImport(t, e.alice, old)

			cats, err := e.db.Categories(e.ctx, e.alice)
			if err != nil {
				t.Fatal(err)
			}
			var reading int64
			for _, c := range cats {
				if c.Name == "Reading" {
					reading = int64(c.ID)
				}
			}
			global := func(key string) model.MetaKey { return model.MetaKey{Scope: model.MetaGlobal, Key: key} }
			if err := e.db.SetMeta(e.ctx, e.alice, map[model.MetaKey]string{
				global("sukimi.tags." + id):                                                     `{"add":["new"],"hide":[]}`,
				global("sukimi.nsfw.m." + id):                                                   "1",
				global("sukimi.favorite." + id):                                                 "200",
				global("sukimi.later." + id):                                                    "200",
				global("sukimi.setting"):                                                        "new",
				{Scope: model.MetaCategory, TargetID: reading, Key: "note"}:                     "new",
				{Scope: model.MetaManga, TargetID: int64(mid), Key: "sukimi.reader.mode"}:       "new",
				{Scope: model.MetaChapter, TargetID: int64(cid), Key: "note"}:                   "new",
				{Scope: model.MetaChapter, TargetID: int64(cid), Key: "sukimi.pageBookmarks"}:   "2,4",
				{Scope: model.MetaChapter, TargetID: int64(cid), Key: "sukimi.pageBookmarks.1"}: "2,4",
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.db.DeleteMeta(e.ctx, e.alice, global("only.backup"),
				model.MetaKey{Scope: model.MetaCategory, TargetID: reading, Key: "only.backup"},
				model.MetaKey{Scope: model.MetaManga, TargetID: int64(mid), Key: "only.backup"},
				model.MetaKey{Scope: model.MetaChapter, TargetID: int64(cid), Key: "only.backup"}); err != nil {
				t.Fatal(err)
			}

			want := map[string]string{
				"global sukimi.tags." + id:       tc.tags,
				"global sukimi.nsfw.m." + id:     tc.nsfw,
				"global sukimi.favorite." + id:   tc.at,
				"global sukimi.later." + id:      tc.at,
				"global sukimi.setting":          tc.want,
				"global only.backup":             "old",
				"category note":                  tc.want,
				"category only.backup":           "old",
				"manga sukimi.reader.mode":       tc.want,
				"manga only.backup":              "old",
				"chapter note":                   tc.want,
				"chapter only.backup":            "old",
				"chapter sukimi.pageBookmarks":   "1,2,4",
				"chapter sukimi.pageBookmarks.1": "1,2,4",
			}
			// The second round is a retry, which must change nothing more.
			for range 2 {
				rep, err := Import(e.ctx, e.db, e.alice, old, Options{PreferBackup: tc.prefer}, nil)
				if err != nil || len(rep.Failed) != 0 {
					t.Fatalf("import = %+v, %v", rep, err)
				}
				got := e.userMeta(t, e.alice)
				for k := range maps.Keys(got) {
					if got[k] != want[k] {
						t.Errorf("%s = %q, want %q", k, got[k], want[k])
					}
				}
				if len(got) != len(want) {
					t.Errorf("meta = %v, want %v", got, want)
				}
			}
		})
	}
}

// TestImportKeepsAliasedTags: older clients spelled the manga id of a tag
// edit in several ways. An edit stored under one spelling is the user's
// value for the manga, so the backup's canonical key does not add to it.
func TestImportKeepsAliasedTags(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustImport(t, e.alice, &mihon.Backup{Manga: conflictBackup("1").Manga})
	alias := model.MetaKey{Scope: model.MetaGlobal, Key: "sukimi.tags.01"}
	if err := e.db.SetMeta(e.ctx, e.alice, map[model.MetaKey]string{alias: `{"add":["new"],"hide":[]}`}); err != nil {
		t.Fatal(err)
	}
	e.mustImport(t, e.alice, conflictBackup("1"))
	_, meta, err := e.db.WorkMarks(e.ctx, e.alice)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := meta["sukimi.tags.1"], `{"add":["new"],"hide":[]}`; got != want {
		t.Fatalf("tags = %s, want %s", got, want)
	}
}

// TestImportKeepsWorkMarks: a work's marks live in its own record, which a
// backup cannot hold. An old mark of a member must not hide the member's
// cover against what the user chose for the work.
func TestImportKeepsWorkMarks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	old := conflictBackup("1")
	old.Meta["sukimi.nsfw.m.1"] = "1"
	other := mihon.Manga{Source: copyID, URL: "/other", Title: "Other", Favorite: true}
	e.mustImport(t, e.alice, &mihon.Backup{Manga: append(conflictBackup("1").Manga, other)})
	work, _, err := e.db.SaveWork(e.ctx, e.alice, 0, 0, 1, []model.MangaID{1, 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.SetWorkMarks(e.ctx, e.alice, []store.WorkMarkEdit{{MangaID: 1, WorkID: work.ID, Feature: "nsfw", Value: "0"}}); err != nil {
		t.Fatal(err)
	}
	e.mustImport(t, e.alice, old)
	groups, _, err := e.db.WorkMarks(e.ctx, e.alice)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Values["nsfw"] != "0" || len(groups[0].HiddenCoverMangaIDs) != 0 {
		t.Fatalf("work marks after import = %+v", groups)
	}
}

// TestImportKeepsUnreadableNumberedBookmarks: a numbered bookmark value that
// is not a plain page list cannot be merged without losing pages, so one
// side's value stands whole.
func TestImportKeepsUnreadableNumberedBookmarks(t *testing.T) {
	t.Parallel()
	const key = "sukimi.pageBookmarks.1"
	for _, tc := range []struct{ stored, incoming string }{
		{"[1,4,7]", "[2,5,8]"},
		{"1,4", "[2,5,8]"},
		{"[1,4,7]", "2,5"},
	} {
		for _, prefer := range []bool{false, true} {
			e := newEnv(t)
			b := conflictBackup("1")
			for _, v := range []string{tc.stored, tc.incoming} {
				b.Manga[0].Chapters[0].Meta = map[string]string{key: v}
				if _, err := Import(e.ctx, e.db, e.alice, b, Options{PreferBackup: prefer}, nil); err != nil {
					t.Fatal(err)
				}
			}
			want := tc.stored
			if prefer {
				want = tc.incoming
			}
			if got := e.userMeta(t, e.alice)["chapter "+key]; got != want {
				t.Errorf("%q then %q, prefer backup %v = %q, want %q", tc.stored, tc.incoming, prefer, got, want)
			}
		}
	}
}
