package tracking_test

import (
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/tracking"
	"github.com/MERURUXD/shiki/internal/tracking/trackingtest"
)

// addManga adds another manga of the fake source, with no chapters.
func (e *env) addManga(t *testing.T, url string) model.MangaID {
	t.Helper()
	src, _ := e.db.UpsertSource(e.ctx, model.Source{Key: "fake", Kind: model.SourcePlugin, Name: "Fake", Lang: "zh"})
	ms, err := e.db.AddBrowsedManga(e.ctx, src, []model.MangaInfo{{URL: url, Title: "Fictional Moon"}})
	if err != nil {
		t.Fatal(err)
	}
	return ms[0].ID
}

func (e *env) aniListRecords(t *testing.T, manga model.MangaID) []int64 {
	t.Helper()
	recs, err := e.svc.Records(e.ctx, e.user, manga)
	if err != nil {
		t.Fatal(err)
	}
	var out []int64
	for _, r := range recs {
		if r.Tracker == model.TrackerAniList {
			out = append(out, r.RemoteID)
		}
	}
	return out
}

func TestWorkBinding(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	a, b := e.manga, e.addManga(t, "/b")
	work, _, err := e.db.SaveWork(e.ctx, e.user, 0, 0, a, []model.MangaID{a, b})
	if err != nil {
		t.Fatal(err)
	}

	// The client's progress across the members wins over the primary's
	// own chapter numbers (three read); the start date is still the
	// members' earliest read.
	rec, err := e.svc.BindWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, nil, 7)
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := e.al.Entry(1001)
	if entry.Progress != 7 || entry.Status != "CURRENT" || entry.Started != [3]int{2024, 3, 2} {
		t.Fatalf("remote entry %+v", entry)
	}
	if rec.MangaID != a || !slices.Equal(rec.MangaIDs, []model.MangaID{a, b}) || rec.LastChapterRead != 7 {
		t.Fatalf("work record %+v", rec)
	}
	for _, m := range []model.MangaID{a, b} {
		if got := e.aniListRecords(t, m); !slices.Equal(got, []int64{1001}) {
			t.Fatalf("manga %d records %v", m, got)
		}
	}

	// Progress only moves forward, from what the tracker has now.
	if rec, err = e.svc.AdvanceWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, 5); err != nil || rec.LastChapterRead != 7 {
		t.Fatalf("advance backwards: %+v, %v", rec, err)
	}
	e.al.PutEntry(trackingtest.AniListEntry{ID: entry.ID, MediaID: 1001, Status: "CURRENT", Progress: 12})
	if rec, err = e.svc.AdvanceWork(e.ctx, e.user, work.ID, model.TrackerAniList, 10, 10); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("advance an entry the work is not bound to: %+v, %v", rec, err)
	}
	if rec, err = e.svc.AdvanceWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, 10); err != nil || rec.LastChapterRead != 12 {
		t.Fatalf("advance behind the tracker: %+v, %v", rec, err)
	}
	if entry, _ := e.al.Entry(1001); entry.Progress != 12 {
		t.Fatalf("remote progress went back to %v", entry.Progress)
	}
	if rec, err = e.svc.AdvanceWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, 99); err != nil || rec.LastChapterRead != 20 || rec.Status != 2 {
		t.Fatalf("advance past the last chapter: %+v, %v", rec, err) // capped, completing the entry
	}

	// A member bound to another entry is a conflict: work writes wait
	// until the user unbinds one side.
	c := e.addManga(t, "/c")
	if _, err := e.svc.Bind(e.ctx, e.user, c, model.TrackerAniList, 1002, nil); err != nil {
		t.Fatal(err)
	}
	if work, _, err = e.db.SaveWork(e.ctx, e.user, work.ID, work.Revision, a, []model.MangaID{a, b, c}); err != nil {
		t.Fatal(err)
	}
	recs, _ := e.svc.WorkRecords(e.ctx, e.user, work.ID)
	if len(recs) != 2 || recs[0].RemoteID != 1001 || recs[1].RemoteID != 1002 || !slices.Equal(recs[1].MangaIDs, []model.MangaID{c}) {
		t.Fatalf("conflicting records %+v", recs)
	}
	one := "1"
	if _, err := e.svc.UpdateWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, tracking.Patch{Score: &one}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("update in conflict: %v", err)
	}
	if _, err := e.svc.AdvanceWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1002, 3); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("advance in conflict: %v", err)
	}
	if _, err := e.svc.BindWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1003, nil, 0); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("bind over another entry: %v", err)
	}
	if _, ok := e.al.Entry(1003); ok {
		t.Fatal("a refused bind reached the tracker")
	}
	if _, err := e.svc.UnbindWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1002, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.al.Entry(1002); !ok {
		t.Fatal("unbinding without delete removed the remote entry")
	}
	if rec, err = e.svc.RefreshWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001); err != nil || !slices.Equal(rec.MangaIDs, []model.MangaID{a, b, c}) {
		t.Fatalf("refresh after resolving: %+v, %v", rec, err)
	}

	// A member leaving the work keeps the binding.
	if work, _, err = e.db.SaveWork(e.ctx, e.user, work.ID, work.Revision, a, []model.MangaID{a, c}); err != nil {
		t.Fatal(err)
	}
	if got := e.aniListRecords(t, b); !slices.Equal(got, []int64{1001}) {
		t.Fatalf("detached member records %v", got)
	}

	// An entry removed from the list is not added back by a push.
	if err := e.svc.Unbind(e.ctx, e.user, recs[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AdvanceWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, 20); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("advance a removed entry: %v", err)
	}
	if _, ok := e.al.Entry(1001); ok {
		t.Fatal("a push added the removed entry back")
	}
	if _, err := e.svc.UnbindWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, false); err != nil {
		t.Fatal(err)
	}
	if recs, _ := e.svc.WorkRecords(e.ctx, e.user, work.ID); len(recs) != 0 {
		t.Fatalf("records after unbinding %+v", recs)
	}
	if got := e.aniListRecords(t, b); !slices.Equal(got, []int64{1001}) {
		t.Fatalf("unbinding the work reached a former member: %v", got)
	}
}

// TestPatchKeepsProgressMadeElsewhere: two works bound to one entry; a
// score edit on the second, whose records still say chapter 5, must not
// send that back after the first pushed chapter 10.
func TestPatchKeepsProgressMadeElsewhere(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	var works []model.WorkID
	for _, urls := range [][2]string{{"/b", "/c"}, {"/d", "/e"}} {
		a, b := e.addManga(t, urls[0]), e.addManga(t, urls[1])
		w, _, err := e.db.SaveWork(e.ctx, e.user, 0, 0, a, []model.MangaID{a, b})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.BindWork(e.ctx, e.user, w.ID, model.TrackerAniList, 1001, nil, 5); err != nil {
			t.Fatal(err)
		}
		works = append(works, w.ID)
	}
	if _, err := e.svc.AdvanceWork(e.ctx, e.user, works[0], model.TrackerAniList, 1001, 10); err != nil {
		t.Fatal(err)
	}
	seven := "7"
	rec, err := e.svc.UpdateWork(e.ctx, e.user, works[1], model.TrackerAniList, 1001, tracking.Patch{Score: &seven})
	if err != nil || rec.LastChapterRead != 10 || rec.Score != 70 {
		t.Fatalf("patched %+v, %v", rec, err)
	}
	if entry, _ := e.al.Entry(1001); entry.Progress != 10 || entry.Score != 70 {
		t.Fatalf("remote entry %+v", entry)
	}
}

// TestConcurrentAdvancesNeverGoBack: a user's writes on one tracker take
// turns, so a slower, lower push or a patch that read old progress cannot
// land after a higher push, and of two binds to different entries only the
// first reaches the tracker.
func TestConcurrentAdvancesNeverGoBack(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	a, b := e.manga, e.addManga(t, "/b")
	work, _, err := e.db.SaveWork(e.ctx, e.user, 0, 0, a, []model.MangaID{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.BindWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, nil, 0); err != nil {
		t.Fatal(err)
	}
	// A score edit sends the whole record, progress included, so it takes
	// the same turn as the pushes.
	var wg sync.WaitGroup
	for n := 1; n <= 15; n++ {
		wg.Go(func() {
			if _, err := e.svc.AdvanceWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, float64(n)); err != nil {
				t.Error(err)
			}
		})
		score := strconv.Itoa(n % 10)
		wg.Go(func() {
			if _, err := e.svc.UpdateWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, tracking.Patch{Score: &score}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if entry, _ := e.al.Entry(1001); entry.Progress != 15 {
		t.Fatalf("remote progress %v", entry.Progress)
	}
	recs, _ := e.svc.WorkRecords(e.ctx, e.user, work.ID)
	if len(recs) != 1 || recs[0].LastChapterRead != 15 {
		t.Fatalf("records %+v", recs)
	}

	c, d := e.addManga(t, "/c"), e.addManga(t, "/d")
	other, _, err := e.db.SaveWork(e.ctx, e.user, 0, 0, c, []model.MangaID{c, d})
	if err != nil {
		t.Fatal(err)
	}
	var bound sync.WaitGroup
	for _, remote := range []int64{1002, 1003} {
		bound.Go(func() { e.svc.BindWork(e.ctx, e.user, other.ID, model.TrackerAniList, remote, nil, 0) })
	}
	bound.Wait()
	_, ok2 := e.al.Entry(1002)
	_, ok3 := e.al.Entry(1003)
	if ok2 == ok3 {
		t.Fatalf("binds that reached the tracker: 1002 %v, 1003 %v", ok2, ok3)
	}
}
