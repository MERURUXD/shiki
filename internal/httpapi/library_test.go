package httpapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/localcomic"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/store"
)

// seedManga adds a fictional manga with n chapters and returns its id and
// chapter ids in source order.
func (e *env) seedManga(title string, n int) (int64, []int64) {
	e.t.Helper()
	ctx := context.Background()
	src, err := e.db.UpsertSource(ctx, model.Source{Key: "test:fixture", Kind: model.SourcePlugin, Name: "Fixture", Lang: "zh"})
	if err != nil {
		e.t.Fatal(err)
	}
	ms, err := e.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/comic/" + title, Title: title, Genres: []string{"test"}}})
	if err != nil {
		e.t.Fatal(err)
	}
	mid := ms[0].ID
	var chapters []model.ChapterInfo
	for i := range n {
		chapters = append(chapters, model.ChapterInfo{URL: fmt.Sprintf("/comic/%s/%d", title, i+1), Name: fmt.Sprintf("第%d话", i+1), Number: float64(i + 1), SourceOrder: i})
	}
	sync, err := e.db.SyncChapters(ctx, mid, chapters)
	if err != nil {
		e.t.Fatal(err)
	}
	return int64(mid), ids(sync.IDs)
}

// twoUsers returns an admin token and a regular user's token.
func (e *env) twoUsers() (admin, reader string) {
	e.t.Helper()
	admin = e.setupAdmin().AccessToken
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}, nil)
	return admin, e.login("reader", "reader-pass").AccessToken
}

func ptr[T any](v T) *T { return &v }

func TestSummaryEverRead(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	manga, chapters := e.seedManga("Blue Harbor", 2)
	// The last chapter in source order stays the first unread chapter.
	e.want(200, "PATCH", "/api/v1/chapters/state", reader, api.PatchChapters{ChapterIDs: chapters[:1], LastPage: ptr(5)}, nil)
	e.want(200, "PATCH", "/api/v1/chapters/state", admin, api.PatchChapters{ChapterIDs: chapters[:1], Bookmarked: ptr(true)}, nil)
	check := func(token string, want bool) {
		t.Helper()
		var sums []struct {
			EverRead *bool `json:"everRead"`
		}
		e.want(200, "POST", "/api/v1/manga/summaries", token, api.MangaSummariesRequest{IDs: []int64{manga}}, &sums)
		if len(sums) != 1 || sums[0].EverRead == nil {
			t.Errorf("missing everRead, want %t", want)
		} else if *sums[0].EverRead != want {
			t.Errorf("everRead = %t, want %t", *sums[0].EverRead, want)
		}
	}
	check(reader, true)
	check(admin, false)

	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", manga), reader, nil, nil)
	var lib api.Library
	e.want(200, "GET", "/api/v1/library", reader, nil, &lib)
	if len(lib.Entries) != 1 || !lib.Entries[0].EverRead || lib.Entries[0].LastReadAt != nil || lib.Entries[0].UnreadCount != 2 {
		t.Fatalf("library after undated progress: %+v", lib.Entries)
	}
}

func TestWithdrawnChaptersStayInHistoryAndOutOfBulkListing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	tok := e.setupAdmin().AccessToken
	manga, chapters := e.seedManga("withdrawn", 2)
	earlier := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Hour)
	for i, at := range []time.Time{earlier, later} {
		e.want(200, "PATCH", "/api/v1/chapters/state", tok, api.PatchChapters{
			ChapterIDs: chapters[i : i+1], Read: ptr(true), ReadAt: &at,
		}, nil)
	}
	ctx := context.Background()
	res, err := e.db.SyncChapters(ctx, model.MangaID(manga), []model.ChapterInfo{{
		URL: "/comic/withdrawn/1", Name: "第1话", Number: -1,
	}})
	if err != nil || res.Updated != 0 || res.Missing != 1 {
		t.Fatalf("chapter sync: %+v, %v", res, err)
	}
	var available []api.Chapter
	e.want(200, "POST", "/api/v1/chapters/of", tok, api.MangaIDs{IDs: []int64{manga}}, &available)
	if len(available) != 1 || available[0].ID != chapters[0] || available[0].Number != 1 || !available[0].State.Read {
		t.Fatalf("bulk chapters = %+v", available)
	}
	var summaries []api.MangaSummary
	e.want(200, "POST", "/api/v1/manga/summaries", tok, api.MangaSummariesRequest{IDs: []int64{manga}}, &summaries)
	sum := summaries[0]
	if sum.LastReadChapter == nil || sum.LastReadChapter.ID != chapters[0] || sum.LastReadAt == nil || !sum.LastReadAt.Equal(later) {
		t.Fatalf("summary = %+v", sum)
	}
	var detail api.MangaDetail
	e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", manga), tok, nil, &detail)
	if len(detail.Chapters) != 2 || !detail.Chapters[1].State.Read || !detail.Chapters[1].State.LastReadAt.Equal(later) {
		t.Fatalf("withdrawn chapter history was lost: %+v", detail.Chapters)
	}
	if n, err := e.db.EnqueueDownloads(ctx, typed[model.ChapterID](chapters)); err != nil || n != 1 {
		t.Fatalf("queued %d downloads, %v", n, err)
	}
}

func TestLibraryAndProgress(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	a, ach := e.seedManga("alpha", 3)
	b, _ := e.seedManga("beta", 2)

	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", a), reader, nil, nil)
	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", a), reader, nil, nil) // idempotent
	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", b), reader, nil, nil)
	e.want(404, "PUT", "/api/v1/library/999", reader, nil, nil)

	var fav api.Category
	e.want(201, "POST", "/api/v1/categories", reader, api.CategoryRequest{Name: "追更"}, &fav)
	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", a), reader, api.SetCategories{CategoryIDs: []int64{fav.ID}}, nil)

	readAt := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var patched api.ChaptersPatched
	e.want(200, "PATCH", "/api/v1/chapters/state", reader, api.PatchChapters{ChapterIDs: ach[:1], Read: ptr(true), LastPage: ptr(17), ReadAt: &readAt}, &patched)
	if want := []api.MangaUnread{{ID: a, UnreadCount: 2}}; !slices.Equal(patched.Manga, want) {
		t.Fatalf("patch answered %+v, want %+v", patched.Manga, want)
	}
	e.want(200, "PATCH", "/api/v1/chapters/state", reader, api.PatchChapters{ChapterIDs: ach[2:], Bookmarked: ptr(true)}, nil)

	var lib api.Library
	e.want(200, "GET", "/api/v1/library", reader, nil, &lib)
	if len(lib.Categories) != 4 || len(lib.Entries) != 2 {
		t.Fatalf("library = %+v", lib)
	}
	byID := map[int64]api.LibraryEntry{}
	for _, en := range lib.Entries {
		byID[en.Manga.ID] = en
	}
	ea := byID[a]
	if ea.ChapterCount != 3 || ea.UnreadCount != 2 || ea.LastReadAt == nil || !ea.LastReadAt.Equal(readAt) || len(ea.Categories) != 1 || ea.Categories[0] != fav.ID {
		t.Fatalf("alpha entry = %+v", ea)
	}
	if eb := byID[b]; eb.UnreadCount != 2 || eb.LastReadAt != nil || eb.Categories == nil || len(eb.Categories) != 0 {
		t.Fatalf("beta entry = %+v", eb)
	}
	if c := ea.LastReadChapter; !ea.InLibrary || c == nil || c.ID != ach[0] || c.Name != "第1话" || c.Number != 1 || ea.LatestFetchedAt == nil || ea.DownloadedCount != 0 {
		t.Fatalf("alpha summary fields = %+v", ea.MangaSummary)
	}
	// The fixture numbers chapters in source order, so the unread chapter
	// last in it is where reading goes on.
	if u := ea.FirstUnreadChapter; u == nil || u.ID != ach[2] || u.Name != "第3话" || !u.State.Bookmarked || u.State.Read || u.State.LastReadAt != nil {
		t.Fatalf("alpha first unread = %+v", u)
	}

	// Summaries come in the order asked, unknown ids left out, for any manga.
	var sums []api.MangaSummary
	e.want(200, "POST", "/api/v1/manga/summaries", reader, api.MangaSummariesRequest{IDs: []int64{b, 999, a}}, &sums)
	if len(sums) != 2 || sums[0].Manga.ID != b || sums[1].Manga.ID != a || sums[1].UnreadCount != 2 || sums[1].LastReadChapter == nil {
		t.Fatalf("summaries = %+v", sums)
	}
	e.want(400, "POST", "/api/v1/manga/summaries", reader, api.MangaSummariesRequest{IDs: make([]int64, maxBatch+1)}, nil)

	var d api.MangaDetail
	e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", a), reader, nil, &d)
	if !d.InLibrary || d.Source.Key != "test:fixture" || len(d.Chapters) != 3 {
		t.Fatalf("detail = %+v", d)
	}
	if st := d.Chapters[0].State; !st.Read || st.LastPage != 17 || !st.LastReadAt.Equal(readAt) {
		t.Fatalf("chapter 1 state = %+v", st)
	}
	if st := d.Chapters[2].State; st.Read || !st.Bookmarked {
		t.Fatalf("chapter 3 state = %+v", st)
	}

	// Removing from the library keeps progress for when it comes back.
	e.want(204, "DELETE", fmt.Sprintf("/api/v1/library/%d", a), reader, nil, nil)
	e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", a), reader, nil, &d)
	if d.InLibrary || !d.Chapters[0].State.Read {
		t.Fatalf("after removal: inLibrary=%v state=%+v", d.InLibrary, d.Chapters[0].State)
	}
	e.want(200, "POST", "/api/v1/manga/summaries", reader, api.MangaSummariesRequest{IDs: []int64{a}}, &sums)
	if len(sums) != 1 || sums[0].InLibrary || sums[0].UnreadCount != 2 {
		t.Fatalf("summary after removal = %+v", sums)
	}

	// Another user shares the catalog but none of the personal data.
	e.want(200, "GET", "/api/v1/library", admin, nil, &lib)
	if len(lib.Entries) != 0 || len(lib.Categories) != 3 || slices.ContainsFunc(lib.Categories, func(c api.Category) bool { return c.ID == fav.ID }) {
		t.Fatalf("admin sees reader's library: %+v", lib)
	}
	e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", a), admin, nil, &d)
	if d.InLibrary || d.Chapters[0].State.Read || d.Chapters[2].State.Bookmarked {
		t.Fatalf("admin sees reader's state: %+v", d)
	}
	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", a), admin, nil, nil)
	e.want(200, "GET", "/api/v1/library", admin, nil, &lib)
	if en := lib.Entries[0]; en.UnreadCount != 3 || en.LastReadAt != nil {
		t.Fatalf("admin's counts include reader's progress: %+v", en)
	}
	e.want(404, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", a), admin, api.SetCategories{CategoryIDs: []int64{fav.ID}}, nil)
}

func TestChapterPatchErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	tok := e.setupAdmin().AccessToken
	mid, ch := e.seedManga("gamma", 1)
	var none api.ChaptersPatched
	e.want(200, "PATCH", "/api/v1/chapters/state", tok, api.PatchChapters{Read: ptr(true)}, &none) // nothing to patch
	if none.Manga == nil || len(none.Manga) != 0 {
		t.Fatalf("patching nothing answered %+v", none)
	}
	e.want(404, "PATCH", "/api/v1/chapters/state", tok, api.PatchChapters{ChapterIDs: []int64{ch[0], 999}, Read: ptr(true)}, nil)
	e.want(400, "PATCH", "/api/v1/chapters/state", tok, api.PatchChapters{ChapterIDs: ch, LastPage: ptr(-1)}, nil)
	// RFC 3339 allows a time that is past the year 9999 in UTC, which JSON
	// cannot write back: stored, it would empty every answer carrying it.
	far := fmt.Sprintf(`{"chapterIds":[%d],"read":true,"readAt":"9999-12-31T23:59:59-23:59"}`, ch[0])
	e.want(400, "PATCH", "/api/v1/chapters/state", tok, far, nil)
	e.want(404, "GET", "/api/v1/manga/999", tok, nil, nil)

	// A failed batch changes nothing.
	var d api.MangaDetail
	e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", mid), tok, nil, &d)
	if d.Chapters[0].State.Read {
		t.Fatal("partial batch was applied")
	}
}

func TestCategories(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	_, tok := e.twoUsers()
	var presets []api.Category
	e.want(200, "GET", "/api/v1/categories", tok, nil, &presets)
	var presetIDs []int64
	for _, p := range presets {
		presetIDs = append(presetIDs, p.ID)
	}
	var a, b, c api.Category
	e.want(201, "POST", "/api/v1/categories", tok, api.CategoryRequest{Name: "A"}, &a)
	e.want(201, "POST", "/api/v1/categories", tok, api.CategoryRequest{Name: "B"}, &b)
	e.want(201, "POST", "/api/v1/categories", tok, api.CategoryRequest{Name: "C"}, &c)
	e.want(409, "POST", "/api/v1/categories", tok, api.CategoryRequest{Name: "A"}, nil)
	e.want(400, "POST", "/api/v1/categories", tok, api.CategoryRequest{Name: "  "}, nil)

	var got api.Category
	e.want(200, "PATCH", fmt.Sprintf("/api/v1/categories/%d", a.ID), tok, api.CategoryPatch{Name: ptr("A2")}, &got)
	if got.Name != "A2" || got.Flags != 0 {
		t.Fatalf("renamed = %+v", got)
	}
	e.want(200, "PATCH", fmt.Sprintf("/api/v1/categories/%d", a.ID), tok, api.CategoryPatch{Flags: ptr(int64(5))}, &got)
	if got.Name != "A2" || got.Flags != 5 {
		t.Fatalf("flags = %+v", got)
	}
	e.want(409, "PATCH", fmt.Sprintf("/api/v1/categories/%d", a.ID), tok, api.CategoryPatch{Name: ptr("B")}, nil)
	e.want(404, "PATCH", "/api/v1/categories/999", tok, api.CategoryPatch{Name: ptr("X")}, nil)

	for _, bad := range [][]int64{{c.ID, a.ID}, {c.ID, a.ID, a.ID}, {c.ID, a.ID, 999}} {
		e.want(400, "PUT", "/api/v1/categories/order", tok, api.CategoryOrder{IDs: append(bad, presetIDs...)}, nil)
	}
	e.want(204, "PUT", "/api/v1/categories/order", tok, api.CategoryOrder{IDs: append([]int64{c.ID, a.ID, b.ID}, presetIDs...)}, nil)
	var cats []api.Category
	e.want(200, "GET", "/api/v1/categories", tok, nil, &cats)
	if len(cats) != 6 || cats[0].ID != c.ID || cats[1].ID != a.ID || cats[2].ID != b.ID {
		t.Fatalf("order = %+v", cats)
	}

	e.want(204, "DELETE", fmt.Sprintf("/api/v1/categories/%d", b.ID), tok, nil, nil)
	e.want(404, "DELETE", fmt.Sprintf("/api/v1/categories/%d", b.ID), tok, nil, nil)

	// Another user's categories are out of reach.
	other := e.login("admin", "admin-pass-1").AccessToken
	e.want(404, "PATCH", fmt.Sprintf("/api/v1/categories/%d", a.ID), other, api.CategoryPatch{Name: ptr("mine")}, nil)
	e.want(404, "DELETE", fmt.Sprintf("/api/v1/categories/%d", a.ID), other, nil, nil)
	e.want(400, "PUT", "/api/v1/categories/order", other, api.CategoryOrder{IDs: []int64{c.ID, a.ID}}, nil)
}

func TestHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	read := func(tok string, chapter int64, at time.Time) {
		e.want(200, "PATCH", "/api/v1/chapters/state", tok, api.PatchChapters{ChapterIDs: []int64{chapter}, Read: ptr(true), ReadAt: &at}, nil)
	}
	xID, x := e.seedManga("x", 3)
	yID, y := e.seedManga("y", 1)
	_, z := e.seedManga("z", 1)
	read(reader, x[0], base)
	read(reader, x[2], base.Add(3*time.Hour)) // latest of x
	read(reader, x[1], base.Add(1*time.Hour))
	read(reader, y[0], base.Add(2*time.Hour))
	read(reader, z[0], base.Add(4*time.Hour))
	read(admin, y[0], base.Add(9*time.Hour))

	var page api.HistoryPage
	e.want(200, "GET", "/api/v1/history?limit=2", reader, nil, &page)
	if len(page.Entries) != 2 || page.Entries[0].Chapter.ID != z[0] || page.Entries[1].Chapter.ID != x[2] || page.Next == "" {
		t.Fatalf("page 1 = %+v", page)
	}
	e.want(200, "GET", "/api/v1/history?limit=2&cursor="+page.Next, reader, nil, &page)
	if len(page.Entries) != 1 || page.Entries[0].Chapter.ID != y[0] || page.Next != "" {
		t.Fatalf("page 2 = %+v", page)
	}
	if !page.Entries[0].Chapter.State.LastReadAt.Equal(base.Add(2 * time.Hour)) {
		t.Fatalf("reader sees another user's read time: %+v", page.Entries[0].Chapter.State)
	}

	e.want(200, "GET", "/api/v1/history", admin, nil, &page)
	if len(page.Entries) != 1 {
		t.Fatalf("admin history = %+v", page)
	}
	for _, q := range []string{"limit=0", "limit=x", "limit=501", "cursor=abc", "cursor=1", "cursor=-5.1", "group=day"} {
		e.want(400, "GET", "/api/v1/history?"+q, reader, nil, nil)
	}
	// No read time could make a cursor the feed refuses.
	for _, at := range []time.Time{{}, time.Unix(0, 0), time.Unix(-5, 0)} {
		e.want(400, "PATCH", "/api/v1/chapters/state", reader, api.PatchChapters{ChapterIDs: []int64{x[0]}, ReadAt: &at}, nil)
	}

	// Per chapter, every read chapter is listed, with the caller's meta.
	e.want(204, "PUT", "/api/v1/meta", reader, api.MetaList{Entries: []api.MetaEntry{
		{MetaKey: api.MetaKey{Scope: "chapter", Target: x[2], Key: "note"}, Value: "mine"}}}, nil)
	e.want(204, "PUT", "/api/v1/meta", admin, api.MetaList{Entries: []api.MetaEntry{
		{MetaKey: api.MetaKey{Scope: "chapter", Target: y[0], Key: "note"}, Value: "admin's"}}}, nil)
	ids := func(group string) []int64 {
		t.Helper()
		var out []int64
		for next := "start"; next != ""; {
			q := "/api/v1/history?limit=2&group=" + group
			if next != "start" {
				q += "&cursor=" + next
			}
			var p api.HistoryPage
			e.want(200, "GET", q, reader, nil, &p)
			for _, en := range p.Entries {
				out = append(out, en.Chapter.ID)
				if want := map[int64]string{x[2]: "mine"}[en.Chapter.ID]; en.Chapter.Meta["note"] != want {
					t.Fatalf("meta of chapter %d = %v", en.Chapter.ID, en.Chapter.Meta)
				}
			}
			next = p.Next
		}
		return out
	}
	if got := ids("chapter"); !slices.Equal(got, []int64{z[0], x[2], y[0], x[1], x[0]}) {
		t.Fatalf("per chapter = %v", got)
	}

	del := func(d api.HistoryDelete, want int) {
		t.Helper()
		var res api.HistoryDeleted
		e.want(200, "POST", "/api/v1/history/delete", reader, d, &res)
		if res.Cleared != want {
			t.Fatalf("delete %+v cleared %d, want %d", d, res.Cleared, want)
		}
	}
	del(api.HistoryDelete{ChapterIDs: []int64{}, MangaIDs: []int64{}}, 0)
	if got := ids("chapter"); !slices.Equal(got, []int64{z[0], x[2], y[0], x[1], x[0]}) {
		t.Fatalf("empty selections changed history: %v", got)
	}
	e.want(400, "POST", "/api/v1/history/delete", reader, api.HistoryDelete{All: true, ChapterIDs: []int64{}}, nil)

	del(api.HistoryDelete{ChapterIDs: []int64{x[2]}}, 1)
	if got := ids("manga"); !slices.Equal(got, []int64{z[0], y[0], x[1]}) {
		t.Fatalf("by manga after deleting a chapter = %v", got)
	}
	del(api.HistoryDelete{MangaIDs: []int64{yID}}, 1)
	del(api.HistoryDelete{All: true}, 3)
	if got := ids("chapter"); len(got) != 0 {
		t.Fatalf("after deleting all = %v", got)
	}
	// Only when it was read is gone, and only the caller's.
	var d api.MangaDetail
	e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", xID), reader, nil, &d)
	for _, c := range d.Chapters {
		if !c.State.Read || c.State.LastReadAt != nil {
			t.Fatalf("chapter after deleting history = %+v", c)
		}
	}
	e.want(200, "GET", "/api/v1/history", admin, nil, &page)
	if len(page.Entries) != 1 {
		t.Fatalf("admin history after reader's delete = %+v", page)
	}
	for _, bad := range []api.HistoryDelete{{}, {All: true, ChapterIDs: []int64{x[0]}}, {ChapterIDs: []int64{x[0]}, MangaIDs: []int64{1}}} {
		e.want(400, "POST", "/api/v1/history/delete", reader, bad, nil)
	}
}

func TestMeta(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	e.want(204, "PUT", "/api/v1/meta", reader, api.MetaList{Entries: []api.MetaEntry{
		{MetaKey: api.MetaKey{Scope: "global", Key: "sukimi.theme"}, Value: "dark"},
		{MetaKey: api.MetaKey{Scope: "global", Key: "sukimi.lang"}, Value: "zh"},
		{MetaKey: api.MetaKey{Scope: "global", Key: "other"}, Value: "1"},
		{MetaKey: api.MetaKey{Scope: "manga", Target: 7, Key: "reader.mode"}, Value: "webtoon"},
	}}, nil)

	var list api.MetaList
	e.want(200, "GET", "/api/v1/meta?prefix=sukimi.", reader, nil, &list)
	if len(list.Entries) != 2 || list.Entries[0].Key != "sukimi.lang" || list.Entries[1].Value != "dark" {
		t.Fatalf("prefix list = %+v", list)
	}
	e.want(200, "GET", "/api/v1/meta?scope=manga&target=7", reader, nil, &list)
	if len(list.Entries) != 1 || list.Entries[0].Value != "webtoon" {
		t.Fatalf("manga meta = %+v", list)
	}
	e.want(200, "GET", "/api/v1/meta", admin, nil, &list)
	if len(list.Entries) != 0 {
		t.Fatalf("admin sees reader's meta: %+v", list)
	}

	e.want(204, "POST", "/api/v1/meta/delete", reader, api.MetaDelete{Keys: []api.MetaKey{{Scope: "global", Key: "other"}}}, nil)
	e.want(200, "GET", "/api/v1/meta", reader, nil, &list)
	if len(list.Entries) != 2 {
		t.Fatalf("after delete = %+v", list)
	}

	// Chapter meta: by key list, by manga, and in the manga's details.
	m, chs := e.seedManga("meta", 2)
	_, other := e.seedManga("other", 1)
	e.want(204, "PUT", "/api/v1/meta", reader, api.MetaList{Entries: []api.MetaEntry{
		{MetaKey: api.MetaKey{Scope: "chapter", Target: chs[0], Key: "sukimi.pageBookmarks"}, Value: "1,5"},
		{MetaKey: api.MetaKey{Scope: "chapter", Target: chs[1], Key: "hidden"}, Value: "1"},
		{MetaKey: api.MetaKey{Scope: "chapter", Target: other[0], Key: "hidden"}, Value: "1"},
	}}, nil)
	e.want(200, "GET", fmt.Sprintf("/api/v1/meta?scope=chapter&manga=%d", m), reader, nil, &list)
	if len(list.Entries) != 2 {
		t.Fatalf("chapter meta of one manga = %+v", list)
	}
	e.want(200, "GET", "/api/v1/meta?scope=chapter&key=hidden&key=absent", reader, nil, &list)
	if len(list.Entries) != 2 || list.Entries[0].Key != "hidden" || list.Entries[1].Key != "hidden" {
		t.Fatalf("chapter meta by key = %+v", list)
	}
	e.want(200, "GET", "/api/v1/meta?key=sukimi.lang&key=other", reader, nil, &list)
	if len(list.Entries) != 1 || list.Entries[0].Key != "sukimi.lang" {
		t.Fatalf("global meta by key = %+v", list)
	}
	var d api.MangaDetail
	e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", m), reader, nil, &d)
	if d.Chapters[0].Meta["sukimi.pageBookmarks"] != "1,5" || d.Chapters[1].Meta["hidden"] != "1" || len(d.Chapters[0].Meta) != 1 {
		t.Fatalf("chapter meta in details = %+v, %+v", d.Chapters[0].Meta, d.Chapters[1].Meta)
	}
	var ad api.MangaDetail
	e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", m), admin, nil, &ad)
	if ad.Chapters[0].Meta != nil {
		t.Fatalf("admin sees reader's chapter meta: %+v", ad.Chapters[0].Meta)
	}
	e.want(400, "GET", fmt.Sprintf("/api/v1/meta?scope=manga&manga=%d", m), reader, nil, nil)

	e.want(400, "GET", "/api/v1/meta?scope=bogus", reader, nil, nil)
	e.want(400, "GET", "/api/v1/meta?scope=manga&target=x", reader, nil, nil)
	e.want(400, "PUT", "/api/v1/meta", reader, api.MetaList{Entries: []api.MetaEntry{{MetaKey: api.MetaKey{Scope: "manga", Key: "k"}, Value: "v"}}}, nil)
	e.want(400, "PUT", "/api/v1/meta", reader, api.MetaList{Entries: []api.MetaEntry{{MetaKey: api.MetaKey{Scope: "global", Target: 3, Key: "k"}, Value: "v"}}}, nil)
}

func TestWorkCategoryPolicies(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, nil)
	session := e.setupAdmin()
	token, uid := session.AccessToken, model.UserID(session.User.ID)
	a, ac := e.seedManga("first", 1)
	b, bc := e.seedManga("second", 1)
	c, cc := e.seedManga("spare", 1)
	for _, id := range []int64{a, b} {
		e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", id), token, nil, nil)
	}
	var work api.Work
	e.want(200, "POST", "/api/v1/works", token, api.SaveWork{PrimaryMangaID: c, MangaIDs: []int64{a, b, c}}, &work)
	var cat api.Category
	e.want(201, "POST", "/api/v1/categories", token, map[string]string{"name": "Policy"}, &cat)
	e.want(200, "PATCH", fmt.Sprintf("/api/v1/categories/%d", cat.ID), token,
		api.CategoryPatch{IncludeInUpdate: ptr("include"), IncludeInDownload: ptr("exclude")}, nil)
	user := settings.User{AutoDownload: true}
	check := func(categorized bool) {
		t.Helper()
		items, err := e.db.LibraryItems(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		cats, err := e.db.Categories(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		updates, _ := user.UpdateTargets(items, cats, nil)
		for id, chapters := range map[int64][]int64{a: ac, b: bc, c: cc} {
			mid := model.MangaID(id)
			view, err := e.db.MangaView(ctx, uid, mid)
			if err != nil {
				t.Fatal(err)
			}
			got := user.NewChapterDownloads(cats, view, store.SyncResult{New: typed[model.ChapterID](chapters)})
			if slices.Contains(updates, mid) != (id != c && categorized) || (len(got) > 0) != (id != c && !categorized) {
				t.Fatalf("manga %d, categorized=%v: updates %v, downloads %v", id, categorized, updates, got)
			}
		}
	}
	check(false)
	e.want(204, "POST", "/api/v1/library/works", token, api.WorkLibraryEdit{
		Targets: []api.WorkLibraryTarget{{MangaID: c, WorkID: work.ID, Revision: work.Revision}},
		Action:  "set", Categories: []int64{cat.ID},
	}, nil)
	check(true)
}

func TestWorkLibraryBatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	token := e.setupAdmin().AccessToken
	const path = "/api/v1/library/works"
	a, _ := e.seedManga("a", 1)
	b, _ := e.seedManga("b", 1)
	c, _ := e.seedManga("c", 1)
	var work api.Work
	e.want(200, "POST", "/api/v1/works", token, api.SaveWork{PrimaryMangaID: a, MangaIDs: []int64{a, b}}, &work)
	e.want(204, "POST", path, token, api.WorkLibraryEdit{Action: "remove"}, nil)
	e.want(400, "POST", path, token, api.WorkLibraryEdit{Action: "unknown"}, nil)
	e.want(400, "POST", path, token, api.WorkLibraryEdit{Action: "set", Categories: make([]int64, api.MaxBatch+1)}, nil)
	e.want(400, "POST", path, token, api.WorkLibraryEdit{Action: "add", Targets: slices.Repeat([]api.WorkLibraryTarget{{MangaID: c}}, api.MaxBatch+1)}, nil)

	edit := api.WorkLibraryEdit{Action: "add", Targets: []api.WorkLibraryTarget{{MangaID: c}, {MangaID: b}}}
	e.want(409, "POST", path, token, edit, nil)
	var lib api.WorkLibrary
	e.want(200, "GET", path, token, nil, &lib)
	if len(lib.Entries) != 0 {
		t.Fatalf("grouping conflict left partial library: %+v", lib.Entries)
	}
	edit.Targets[1] = api.WorkLibraryTarget{MangaID: b, WorkID: work.ID, Revision: work.Revision}
	e.want(204, "POST", path, token, edit, nil)
	e.want(200, "GET", path, token, nil, &lib)
	if len(lib.Entries) != 2 {
		t.Fatalf("expected a work and a singleton: %+v", lib.Entries)
	}
}

// TestTimesPastJSONRange: stored times outside the years 0 to 9999 in UTC,
// which JSON cannot write and an RFC 3339 offset can reach, come back
// clamped to that range instead of failing the answers that carry them.
func TestTimesPastJSONRange(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	session := e.setupAdmin()
	tok, uid := session.AccessToken, model.UserID(session.User.ID)
	ctx := context.Background()
	mid, ch := e.seedManga("far", 2)
	far := time.Date(9999, 12, 31, 23, 59, 59, 0, time.FixedZone("", -(23*3600+59*60)))
	last := time.Date(9999, 12, 31, 23, 59, 59, 999e6, time.UTC)
	early := time.Date(0, 1, 1, 0, 0, 0, 0, time.FixedZone("", 23*3600+59*60))
	first := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)
	info := []model.ChapterInfo{
		{URL: "/comic/far/1", Name: "1", Number: 1, SourceOrder: 0, UploadedAt: far},
		{URL: "/comic/far/2", Name: "2", Number: 2, SourceOrder: 1, UploadedAt: early},
	}
	if _, err := e.db.SyncChapters(ctx, model.MangaID(mid), info); err != nil {
		t.Fatal(err)
	}
	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", mid), tok, nil, nil)
	if err := e.db.PatchChapterStates(ctx, uid, []model.ChapterID{model.ChapterID(ch[0])}, store.StatePatch{Read: ptr(true), ReadAt: far}); err != nil {
		t.Fatal(err)
	}

	var lib api.Library
	e.want(200, "GET", "/api/v1/library", tok, nil, &lib)
	if len(lib.Entries) != 1 || lib.Entries[0].LastReadAt == nil || !lib.Entries[0].LastReadAt.Equal(last) ||
		lib.Entries[0].LatestUploadedAt == nil || !lib.Entries[0].LatestUploadedAt.Equal(last) {
		t.Fatalf("library = %+v", lib)
	}
	var d api.MangaDetail
	e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", mid), tok, nil, &d)
	if len(d.Chapters) != 2 || d.Chapters[0].State.LastReadAt == nil || !d.Chapters[0].State.LastReadAt.Equal(last) ||
		d.Chapters[0].UploadedAt == nil || !d.Chapters[0].UploadedAt.Equal(last) ||
		d.Chapters[1].UploadedAt == nil || !d.Chapters[1].UploadedAt.Equal(first) {
		t.Fatalf("manga = %+v", d)
	}
	var h api.HistoryPage
	e.want(200, "GET", "/api/v1/history", tok, nil, &h)
	if len(h.Entries) != 1 || h.Entries[0].Chapter.State.LastReadAt == nil || !h.Entries[0].Chapter.State.LastReadAt.Equal(last) {
		t.Fatalf("history = %+v", h)
	}
}

// A device whose clock runs ahead must not keep later reads by other devices
// from moving the chapter's page and time.
func TestReadAheadOfServerClockDoesNotBlockLaterReads(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	tok := e.setupAdmin().AccessToken
	mid, chapters := e.seedManga("fast-clock", 1)
	read := func(page int, at time.Time) api.ChapterState {
		t.Helper()
		e.want(200, "PATCH", "/api/v1/chapters/state", tok, api.PatchChapters{ChapterIDs: chapters, LastPage: &page, ReadAt: &at}, nil)
		var d api.MangaDetail
		e.want(200, "GET", fmt.Sprintf("/api/v1/manga/%d", mid), tok, nil, &d)
		return d.Chapters[0].State
	}
	before := time.Now().Truncate(time.Millisecond)
	fast := read(3, time.Now().Add(48*time.Hour))
	if fast.LastPage != 3 || fast.LastReadAt == nil || fast.LastReadAt.Before(before) || fast.LastReadAt.After(time.Now()) {
		t.Fatalf("read from a fast clock = %+v, want page 3 at the time it arrived", fast)
	}
	if later := read(20, time.Now()); later.LastPage != 20 {
		t.Fatalf("later read from another device = %+v, want page 20", later)
	}
	if stale := read(5, before.Add(-time.Hour)); stale.LastPage != 20 {
		t.Fatalf("late upload = %+v, want page 20 kept", stale)
	}
}

func TestDeleteAndRestorePreset(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin, reader := e.twoUsers()
	const path = "/api/v1/categories"
	const restore = path + "/presets/restore"
	e.want(401, "POST", restore, "", nil, nil)
	var cats []api.Category
	e.want(200, "GET", path, reader, nil, &cats)
	favorite := func(c api.Category) bool { return c.Preset == "favorite" }
	i := slices.IndexFunc(cats, favorite)
	if len(cats) != 3 || i < 0 {
		t.Fatalf("initial categories = %+v", cats)
	}
	target := fmt.Sprintf("%s/%d", path, cats[i].ID)
	e.want(404, "DELETE", target, admin, nil, nil)
	e.want(204, "DELETE", target, reader, nil, nil)
	e.want(200, "POST", restore, admin, nil, nil)
	e.want(200, "GET", path, reader, nil, &cats)
	if len(cats) != 2 || slices.ContainsFunc(cats, favorite) {
		t.Fatalf("after deletion = %+v", cats)
	}
	var restored []api.Category
	e.want(200, "POST", restore, reader, nil, &restored)
	i = slices.IndexFunc(restored, favorite)
	if len(restored) != 3 || i < 0 || restored[i].Icon != "star" || !restored[i].ShelfPolicy["quickButton"] || !restored[i].ShelfPolicy["pinFirst"] || !restored[i].ShelfPolicy["updateNotification"] {
		t.Fatalf("restored categories = %+v", restored)
	}
}

func TestCategoryIcon(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	_, tok := e.twoUsers()
	const path = "/api/v1/categories"
	e.want(400, "POST", path, tok, api.CategoryRequest{Name: "Night", Icon: "Bad!"}, nil)
	var cat api.Category
	e.want(201, "POST", path, tok, api.CategoryRequest{Name: "Night", Icon: "moon"}, &cat)
	if cat.Icon != "moon" {
		t.Fatal(cat)
	}
	target := fmt.Sprintf("%s/%d", path, cat.ID)
	e.want(400, "PATCH", target, tok, api.CategoryPatch{Icon: ptr("bad--icon"), Revision: &cat.Revision}, nil)
	var cleared api.Category
	e.want(200, "PATCH", target, tok, api.CategoryPatch{Icon: ptr(""), Revision: &cat.Revision}, &cleared)
	if cleared.Icon != "" {
		t.Fatal(cleared)
	}
}

func TestCategoryPatchConflictAndEmptyPolicy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, nil)
	session := e.setupAdmin()
	tok, uid := session.AccessToken, model.UserID(session.User.ID)

	mangaID, _ := e.seedManga("fictional-shelf-manga", 1)
	var cat api.Category
	e.want(201, "POST", "/api/v1/categories", tok, api.CategoryRequest{Name: "FictionalShelf"}, &cat)
	target := fmt.Sprintf("/api/v1/categories/%d", cat.ID)

	// Enable allowOutsideLibrary and set policy flags.
	e.want(200, "PATCH", target, tok, api.CategoryPatch{
		Revision:            &cat.Revision,
		AllowOutsideLibrary: ptr(true),
		ShelfPolicy: map[string]bool{
			"quickButton": true,
			"pinFirst":    true,
			"blurCovers":  true,
		},
	}, &cat)
	if !cat.AllowOutsideLibrary || !cat.ShelfPolicy["allowOutsideLibrary"] || !cat.ShelfPolicy["pinFirst"] {
		t.Fatalf("initial shelf setup = %+v", cat)
	}

	// Put manga in library, assign to category, then remove from library so it becomes an outside-library member.
	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", mangaID), tok, nil, nil)
	e.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d/categories", mangaID), tok, api.SetCategories{CategoryIDs: []int64{cat.ID}}, nil)
	e.want(204, "DELETE", fmt.Sprintf("/api/v1/library/%d", mangaID), tok, nil, nil)

	outsideCount := func() int {
		t.Helper()
		est, err := e.db.MihonExportPreview(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		return est.OutsideLibraryOmitted
	}
	if n := outsideCount(); n != 1 {
		t.Fatalf("expected 1 outside-library member, got %d", n)
	}
	fetchCat := func() api.Category {
		t.Helper()
		var cats []api.Category
		e.want(200, "GET", "/api/v1/categories", tok, nil, &cats)
		for _, c := range cats {
			if c.ID == cat.ID {
				return c
			}
		}
		t.Fatalf("category %d not found", cat.ID)
		return api.Category{}
	}

	// Combination 2: conflicting top-level allowOutsideLibrary (true) vs shelfPolicy.allowOutsideLibrary (false).
	var apiErr api.Error
	conflictBody := fmt.Sprintf(`{"revision":%d,"allowOutsideLibrary":true,"shelfPolicy":{"allowOutsideLibrary":false,"pinFirst":false}}`, cat.Revision)
	e.want(400, "PATCH", target, tok, conflictBody, &apiErr)
	if apiErr.Code != api.CodeInvalid {
		t.Fatalf("conflict true/false error code = %q, want %q", apiErr.Code, api.CodeInvalid)
	}
	if n := outsideCount(); n != 1 {
		t.Fatalf("conflict true/false cleared outside-library members: count = %d", n)
	}
	if got := fetchCat(); got.Revision != cat.Revision || !got.AllowOutsideLibrary || !got.ShelfPolicy["pinFirst"] {
		t.Fatalf("conflict true/false mutated category: got %+v, want rev %d", got, cat.Revision)
	}

	// Reverse conflict: top-level false vs shelfPolicy true.
	apiErr = api.Error{}
	reverseConflictBody := fmt.Sprintf(`{"revision":%d,"allowOutsideLibrary":false,"shelfPolicy":{"allowOutsideLibrary":true}}`, cat.Revision)
	e.want(400, "PATCH", target, tok, reverseConflictBody, &apiErr)
	if apiErr.Code != api.CodeInvalid {
		t.Fatalf("conflict false/true error code = %q, want %q", apiErr.Code, api.CodeInvalid)
	}
	if n := outsideCount(); n != 1 {
		t.Fatalf("conflict false/true cleared outside-library members: count = %d", n)
	}

	// Combination 3: matching top-level and shelfPolicy allowOutsideLibrary (both true).
	prevRev := cat.Revision
	matchingBody := fmt.Sprintf(`{"revision":%d,"allowOutsideLibrary":true,"shelfPolicy":{"allowOutsideLibrary":true,"pinFirst":true}}`, cat.Revision)
	e.want(200, "PATCH", target, tok, matchingBody, &cat)
	if cat.Revision != prevRev+1 || !cat.AllowOutsideLibrary || !cat.ShelfPolicy["allowOutsideLibrary"] || !cat.ShelfPolicy["pinFirst"] || cat.ShelfPolicy["quickButton"] {
		t.Fatalf("matching update = %+v", cat)
	}
	if n := outsideCount(); n != 1 {
		t.Fatalf("matching update lost outside-library members: count = %d", n)
	}

	// Combination 5: raw HTTP empty shelfPolicy without revision -> 400 invalid.
	apiErr = api.Error{}
	e.want(400, "PATCH", target, tok, `{"shelfPolicy":{}}`, &apiErr)
	if apiErr.Code != api.CodeInvalid {
		t.Fatalf("empty shelfPolicy without revision code = %q, want %q", apiErr.Code, api.CodeInvalid)
	}
	if got := fetchCat(); got.Revision != cat.Revision || !got.ShelfPolicy["pinFirst"] {
		t.Fatalf("empty shelfPolicy without revision mutated category: %+v", got)
	}

	// Combination 5: raw HTTP empty shelfPolicy with revision -> 200, resets all 9 JSON policy keys, preserves allowOutsideLibrary.
	prevRev = cat.Revision
	e.want(200, "PATCH", target, tok, fmt.Sprintf(`{"revision":%d,"shelfPolicy":{}}`, cat.Revision), &cat)
	if cat.Revision != prevRev+1 || !cat.AllowOutsideLibrary || !cat.ShelfPolicy["allowOutsideLibrary"] {
		t.Fatalf("empty shelfPolicy with revision = %+v", cat)
	}
	for _, k := range []string{"quickButton", "pinFirst", "updateNotification", "showOnHome", "showContinueReading", "showUnreadCount", "blurCovers", "hideFromHome", "removeAfterRead"} {
		if cat.ShelfPolicy[k] {
			t.Fatalf("empty shelfPolicy left %q = true: %+v", k, cat.ShelfPolicy)
		}
	}
	if n := outsideCount(); n != 1 {
		t.Fatalf("empty shelfPolicy dropped outside-library members: count = %d", n)
	}

	// Combination 1: legacy client sending only top-level allowOutsideLibrary=false drops outside-library members.
	prevRev = cat.Revision
	e.want(200, "PATCH", target, tok, fmt.Sprintf(`{"revision":%d,"allowOutsideLibrary":false}`, cat.Revision), &cat)
	if cat.Revision != prevRev+1 || cat.AllowOutsideLibrary || cat.ShelfPolicy["allowOutsideLibrary"] {
		t.Fatalf("legacy allowOutsideLibrary=false = %+v", cat)
	}
	if n := outsideCount(); n != 0 {
		t.Fatalf("legacy allowOutsideLibrary=false did not drop outside-library members: count = %d", n)
	}

	// Legacy client sending only top-level allowOutsideLibrary=true.
	prevRev = cat.Revision
	e.want(200, "PATCH", target, tok, fmt.Sprintf(`{"revision":%d,"allowOutsideLibrary":true}`, cat.Revision), &cat)
	if cat.Revision != prevRev+1 || !cat.AllowOutsideLibrary || !cat.ShelfPolicy["allowOutsideLibrary"] {
		t.Fatalf("legacy allowOutsideLibrary=true = %+v", cat)
	}
}

func TestHiddenLocalSourcePagination(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var lc *localcomic.Manager
	e := newEnv(t, func(cfg *Config) {
		var err error
		lc, err = localcomic.Open(cfg.DB, t.TempDir(), true, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lc.Close)
		cfg.LocalComics = lc
	})

	adminAuth := e.setupAdmin()
	adminTok := adminAuth.AccessToken
	e.want(201, "POST", "/api/v1/users", adminTok, api.CreateUserRequest{
		Name: "reader", Password: "reader-pass", Role: "user",
	}, nil)
	readerAuth := e.login("reader", "reader-pass")
	readerTok := readerAuth.AccessToken
	e.want(201, "POST", "/api/v1/users", adminTok, api.CreateUserRequest{
		Name: "localonly", Password: "localonly-pass", Role: "user",
	}, nil)
	localOnlyAuth := e.login("localonly", "localonly-pass")
	localOnlyTok := localOnlyAuth.AccessToken

	adminUser := model.User{ID: model.UserID(adminAuth.User.ID)}
	readerUser := model.User{ID: model.UserID(readerAuth.User.ID)}
	localOnlyUser := model.User{ID: model.UserID(localOnlyAuth.User.ID)}

	// Initialize local source via a root scan so lc.SourceID() is populated.
	rootPath := filepath.Join(t.TempDir(), "LocalShelf")
	if err := os.MkdirAll(rootPath, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := lc.Add(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lc.Rescan(ctx, root.ID, nil); err != nil {
		t.Fatal(err)
	}

	// Seed 1 remote manga and 3 local manga.
	remoteMid, remoteChs := e.seedManga("FictionalRemote", 1)
	localSrc := lc.SourceID()
	if localSrc == 0 {
		t.Fatal("expected non-zero local source ID")
	}
	var localMids []model.MangaID
	var localChs []model.ChapterID
	for i := range 3 {
		ms, err := e.db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{{
			URL:   fmt.Sprintf("/local/fictional-%d", i+1),
			Title: fmt.Sprintf("FictionalLocal%d", i+1),
		}})
		if err != nil {
			t.Fatal(err)
		}
		mid := ms[0].ID
		sync, err := e.db.SyncChapters(ctx, mid, []model.ChapterInfo{{
			URL: fmt.Sprintf("/local/fictional-%d/1", i+1), Name: "Ch 1", Number: 1, SourceOrder: 0,
		}})
		if err != nil {
			t.Fatal(err)
		}
		localMids = append(localMids, mid)
		localChs = append(localChs, sync.IDs[0])
	}

	// Add manga to libraries before creating update chapters.
	for _, uid := range []model.UserID{adminUser.ID, readerUser.ID} {
		if err := e.db.AddToLibrary(ctx, uid, model.MangaID(remoteMid)); err != nil {
			t.Fatal(err)
		}
		for _, mid := range localMids {
			if err := e.db.AddToLibrary(ctx, uid, mid); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, mid := range localMids {
		if err := e.db.AddToLibrary(ctx, localOnlyUser.ID, mid); err != nil {
			t.Fatal(err)
		}
	}

	// Sync an older remote update chapter, then 3 newer local update chapters.
	time.Sleep(15 * time.Millisecond)
	remSync, err := e.db.SyncChapters(ctx, model.MangaID(remoteMid), []model.ChapterInfo{
		{URL: "/comic/FictionalRemote/1", Name: "第1话", Number: 1, SourceOrder: 0},
		{URL: "/comic/FictionalRemote/2", Name: "第2话", Number: 2, SourceOrder: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteUpdateCh := remSync.IDs[1]

	var localUpdateChs []model.ChapterID
	for i, mid := range localMids {
		time.Sleep(15 * time.Millisecond)
		s, err := e.db.SyncChapters(ctx, mid, []model.ChapterInfo{
			{URL: fmt.Sprintf("/local/fictional-%d/1", i+1), Name: "Ch 1", Number: 1, SourceOrder: 0},
			{URL: fmt.Sprintf("/local/fictional-%d/2", i+1), Name: "Ch 2", Number: 2, SourceOrder: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		localUpdateChs = append(localUpdateChs, s.IDs[1])
	}

	// Seed history: 1 older remote chapter + 3 newer local chapters.
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	for _, uid := range []model.UserID{adminUser.ID, readerUser.ID} {
		if err := e.db.PatchChapterStates(ctx, uid, []model.ChapterID{model.ChapterID(remoteChs[0])}, store.StatePatch{
			Read: ptr(true), ReadAt: base,
		}); err != nil {
			t.Fatal(err)
		}
		for i, cid := range localChs {
			if err := e.db.PatchChapterStates(ctx, uid, []model.ChapterID{cid}, store.StatePatch{
				Read: ptr(true), ReadAt: base.Add(time.Duration(i+1) * time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, cid := range localChs {
		if err := e.db.PatchChapterStates(ctx, localOnlyUser.ID, []model.ChapterID{cid}, store.StatePatch{
			Read: ptr(true), ReadAt: base.Add(time.Duration(i+1) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Seed page bookmarks: 1 older remote bookmark + 3 newer local bookmarks.
	const bmKey = "sukimi.pageBookmarks"
	for _, uid := range []model.UserID{adminUser.ID, readerUser.ID} {
		if err := e.db.SetMeta(ctx, uid, map[model.MetaKey]string{
			{Scope: model.MetaChapter, TargetID: remoteChs[0], Key: bmKey}: "1",
		}); err != nil {
			t.Fatal(err)
		}
		for _, cid := range localChs {
			time.Sleep(5 * time.Millisecond)
			if err := e.db.SetMeta(ctx, uid, map[model.MetaKey]string{
				{Scope: model.MetaChapter, TargetID: int64(cid), Key: bmKey}: "2",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, cid := range localChs {
		time.Sleep(5 * time.Millisecond)
		if err := e.db.SetMeta(ctx, localOnlyUser.ID, map[model.MetaKey]string{
			{Scope: model.MetaChapter, TargetID: int64(cid), Key: bmKey}: "2",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Non-admin history (group=chapter and group=manga): must return the 1 remote entry and empty next.
	for _, group := range []string{"chapter", "manga"} {
		var page api.HistoryPage
		e.want(200, "GET", "/api/v1/history?group="+group+"&limit=2", readerTok, nil, &page)
		if len(page.Entries) != 1 || page.Next != "" || page.Entries[0].Chapter.ID != remoteChs[0] {
			t.Fatalf("non-admin history group=%s: got %d entries (next=%q), want 1 remote entry and empty next", group, len(page.Entries), page.Next)
		}
	}

	// 2. Non-admin page-bookmarks: must return the 1 remote bookmark and empty next.
	var bmPage api.PageBookmarkPage
	e.want(200, "GET", "/api/v1/page-bookmarks?limit=2", readerTok, nil, &bmPage)
	if len(bmPage.Entries) != 1 || bmPage.Next != "" || bmPage.Entries[0].ChapterID != remoteChs[0] {
		t.Fatalf("non-admin page-bookmarks: got %d entries (next=%q), want 1 remote entry and empty next", len(bmPage.Entries), bmPage.Next)
	}

	// 3. Non-admin updates: must return the 1 remote update and empty next.
	var updPage api.UpdatesPage
	e.want(200, "GET", "/api/v1/updates?limit=2", readerTok, nil, &updPage)
	if len(updPage.Entries) != 1 || updPage.Next != "" || updPage.Entries[0].Chapter.ID != int64(remoteUpdateCh) {
		t.Fatalf("non-admin updates: got %d entries (next=%q), want 1 remote entry and empty next", len(updPage.Entries), updPage.Next)
	}

	// 4. Non-admin with ONLY local-source records: all three endpoints must return empty entries and empty next.
	for _, group := range []string{"chapter", "manga"} {
		var page api.HistoryPage
		e.want(200, "GET", "/api/v1/history?group="+group+"&limit=2", localOnlyTok, nil, &page)
		if len(page.Entries) != 0 || page.Next != "" {
			t.Fatalf("local-only non-admin history group=%s: got %d entries (next=%q), want 0 and empty next", group, len(page.Entries), page.Next)
		}
	}
	bmPage = api.PageBookmarkPage{}
	e.want(200, "GET", "/api/v1/page-bookmarks?limit=2", localOnlyTok, nil, &bmPage)
	if len(bmPage.Entries) != 0 || bmPage.Next != "" {
		t.Fatalf("local-only non-admin page-bookmarks: got %d entries (next=%q), want 0 and empty next", len(bmPage.Entries), bmPage.Next)
	}
	updPage = api.UpdatesPage{}
	e.want(200, "GET", "/api/v1/updates?limit=2", localOnlyTok, nil, &updPage)
	if len(updPage.Entries) != 0 || updPage.Next != "" {
		t.Fatalf("local-only non-admin updates: got %d entries (next=%q), want 0 and empty next", len(updPage.Entries), updPage.Next)
	}

	// 5. Admin retains full visibility across all pages (3 local + 1 remote = 4 entries).
	var adminHistChs []int64
	for next := ""; ; {
		path := "/api/v1/history?group=chapter&limit=2"
		if next != "" {
			path += "&cursor=" + next
		}
		var page api.HistoryPage
		e.want(200, "GET", path, adminTok, nil, &page)
		for _, entry := range page.Entries {
			adminHistChs = append(adminHistChs, entry.Chapter.ID)
		}
		if page.Next == "" {
			break
		}
		if len(page.Entries) != 2 {
			t.Fatalf("admin history non-final page len = %d, want 2", len(page.Entries))
		}
		next = page.Next
	}
	wantHist := []int64{int64(localChs[2]), int64(localChs[1]), int64(localChs[0]), remoteChs[0]}
	if !slices.Equal(adminHistChs, wantHist) {
		t.Fatalf("admin history = %v, want %v", adminHistChs, wantHist)
	}

	var adminBmChs []int64
	for next := ""; ; {
		path := "/api/v1/page-bookmarks?limit=2"
		if next != "" {
			path += "&cursor=" + next
		}
		var page api.PageBookmarkPage
		e.want(200, "GET", path, adminTok, nil, &page)
		for _, entry := range page.Entries {
			adminBmChs = append(adminBmChs, entry.ChapterID)
		}
		if page.Next == "" {
			break
		}
		if len(page.Entries) != 2 {
			t.Fatalf("admin page-bookmarks non-final page len = %d, want 2", len(page.Entries))
		}
		next = page.Next
	}
	if !slices.Equal(adminBmChs, wantHist) {
		t.Fatalf("admin page-bookmarks = %v, want %v", adminBmChs, wantHist)
	}

	var adminUpdChs []int64
	for next := ""; ; {
		path := "/api/v1/updates?limit=2"
		if next != "" {
			path += "&cursor=" + next
		}
		var page api.UpdatesPage
		e.want(200, "GET", path, adminTok, nil, &page)
		for _, entry := range page.Entries {
			adminUpdChs = append(adminUpdChs, entry.Chapter.ID)
		}
		if page.Next == "" {
			break
		}
		if len(page.Entries) != 2 {
			t.Fatalf("admin updates non-final page len = %d, want 2", len(page.Entries))
		}
		next = page.Next
	}
	wantUpd := []int64{int64(localUpdateChs[2]), int64(localUpdateChs[1]), int64(localUpdateChs[0]), int64(remoteUpdateCh)}
	if !slices.Equal(adminUpdChs, wantUpd) {
		t.Fatalf("admin updates = %v, want %v", adminUpdChs, wantUpd)
	}

	// 6. When LocalComics is nil, non-admin receives all records without source exclusion.
	t.Run("nil_local_comics", func(t *testing.T) {
		t.Parallel()
		e2 := newEnv(t, func(cfg *Config) {
			cfg.LocalComics = nil
		})
		_, userTok := e2.twoUsers()
		mid, chs := e2.seedManga("NilLocalRemote", 2)
		e2.want(204, "PUT", fmt.Sprintf("/api/v1/library/%d", mid), userTok, nil, nil)
		time.Sleep(15 * time.Millisecond)
		if _, err := e2.db.SyncChapters(ctx, model.MangaID(mid), []model.ChapterInfo{
			{URL: "/comic/NilLocalRemote/1", Name: "第1话", Number: 1, SourceOrder: 0},
			{URL: "/comic/NilLocalRemote/2", Name: "第2话", Number: 2, SourceOrder: 1},
			{URL: "/comic/NilLocalRemote/3", Name: "第3话", Number: 3, SourceOrder: 2},
		}); err != nil {
			t.Fatal(err)
		}
		readAt := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
		e2.want(200, "PATCH", "/api/v1/chapters/state", userTok, api.PatchChapters{
			ChapterIDs: chs[:1], Read: ptr(true), ReadAt: &readAt,
		}, nil)
		e2.want(204, "PUT", "/api/v1/meta", userTok, api.MetaList{
			Entries: []api.MetaEntry{{MetaKey: api.MetaKey{Scope: "chapter", Target: chs[0], Key: "sukimi.pageBookmarks"}, Value: "1"}},
		}, nil)

		var hp api.HistoryPage
		e2.want(200, "GET", "/api/v1/history?group=chapter&limit=2", userTok, nil, &hp)
		if len(hp.Entries) != 1 || hp.Next != "" {
			t.Fatalf("nil LocalComics history = %+v", hp)
		}
		var bp api.PageBookmarkPage
		e2.want(200, "GET", "/api/v1/page-bookmarks?limit=2", userTok, nil, &bp)
		if len(bp.Entries) != 1 || bp.Next != "" {
			t.Fatalf("nil LocalComics page-bookmarks = %+v", bp)
		}
		var up api.UpdatesPage
		e2.want(200, "GET", "/api/v1/updates?limit=2", userTok, nil, &up)
		if len(up.Entries) != 1 || up.Next != "" {
			t.Fatalf("nil LocalComics updates = %+v", up)
		}
	})
}
