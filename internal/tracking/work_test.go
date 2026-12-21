package tracking_test

import (
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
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
	e.al.DeleteEntry(1001)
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

func TestWorkTrackMangaWriteConvergence(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	a, b := e.manga, e.addManga(t, "/b")
	work, _, err := e.db.SaveWork(e.ctx, e.user, 0, 0, a, []model.MangaID{a, b})
	if err != nil {
		t.Fatal(err)
	}

	// Manga-level Bind on a work member syncs all members and uses that manga's ReadProgress.
	recA, err := e.svc.Bind(e.ctx, e.user, a, model.TrackerAniList, 1001, nil)
	if err != nil {
		t.Fatal(err)
	}
	if recA.MangaID != a || recA.RemoteID != 1001 || recA.LastChapterRead != 3 {
		t.Fatalf("bind member A: %+v", recA)
	}
	for _, m := range []model.MangaID{a, b} {
		recs, err := e.svc.Records(e.ctx, e.user, m)
		if err != nil || len(recs) != 1 || recs[0].RemoteID != 1001 || recs[0].LastChapterRead != 3 {
			t.Fatalf("member %d records after bind = %+v, %v", m, recs, err)
		}
	}

	// Manga-level Bind to another entry on the same tracker is rejected before reaching the tracker.
	if _, err := e.svc.Bind(e.ctx, e.user, b, model.TrackerAniList, 1002, nil); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("bind conflicting entry on member B: %v", err)
	}
	if _, ok := e.al.Entry(1002); ok {
		t.Fatal("conflicting manga-level bind reached the tracker")
	}
	if wr, err := e.svc.WorkRecords(e.ctx, e.user, work.ID); err != nil || len(wr) != 1 || wr[0].RemoteID != 1001 {
		t.Fatalf("work records after rejected bind = %+v, %v", wr, err)
	}
	if wr, err := e.svc.AdvanceWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, 5); err != nil || wr.LastChapterRead != 5 {
		t.Fatalf("AdvanceWork after rejected bind = %+v, %v", wr, err)
	}

	// Manga-level Update fetches fresh remote state (preserving remote score) and syncs all members.
	entry, _ := e.al.Entry(1001)
	e.al.PutEntry(trackingtest.AniListEntry{ID: entry.ID, MediaID: 1001, Status: "CURRENT", Progress: 5, Score: 80})
	ten := 10.0
	recA, err = e.svc.Update(e.ctx, e.user, recA.ID, tracking.Patch{LastChapterRead: &ten})
	if err != nil || recA.MangaID != a || recA.LastChapterRead != 10 || recA.Score != 80 {
		t.Fatalf("update member A = %+v, %v", recA, err)
	}
	for _, m := range []model.MangaID{a, b} {
		recs, err := e.svc.Records(e.ctx, e.user, m)
		if err != nil || len(recs) != 1 || recs[0].LastChapterRead != 10 || recs[0].Score != 80 {
			t.Fatalf("member %d records after update = %+v, %v", m, recs, err)
		}
	}

	// Manga-level Refresh syncs remote state to all members.
	e.al.PutEntry(trackingtest.AniListEntry{ID: entry.ID, MediaID: 1001, Status: "PAUSED", Progress: 14, Score: 60})
	recA, err = e.svc.Refresh(e.ctx, e.user, recA.ID)
	if err != nil || recA.MangaID != a || recA.LastChapterRead != 14 || recA.Status != 3 || recA.Score != 60 {
		t.Fatalf("refresh member A = %+v, %v", recA, err)
	}
	for _, m := range []model.MangaID{a, b} {
		recs, err := e.svc.Records(e.ctx, e.user, m)
		if err != nil || len(recs) != 1 || recs[0].LastChapterRead != 14 || recs[0].Status != 3 || recs[0].Score != 60 {
			t.Fatalf("member %d records after refresh = %+v, %v", m, recs, err)
		}
	}

	// Conflict state blocks manga-level Update and Refresh, while Unbind resolves one side.
	c := e.addManga(t, "/c")
	recC, err := e.svc.Bind(e.ctx, e.user, c, model.TrackerAniList, 1002, nil)
	if err != nil {
		t.Fatal(err)
	}
	if work, _, err = e.db.SaveWork(e.ctx, e.user, work.ID, work.Revision, a, []model.MangaID{a, b, c}); err != nil {
		t.Fatal(err)
	}
	eleven := 11.0
	if _, err := e.svc.Update(e.ctx, e.user, recA.ID, tracking.Patch{LastChapterRead: &eleven}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("manga-level update in conflict: %v", err)
	}
	if _, err := e.svc.Refresh(e.ctx, e.user, recA.ID); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("manga-level refresh in conflict: %v", err)
	}
	if err := e.svc.Unbind(e.ctx, e.user, recC.ID, false); err != nil {
		t.Fatalf("manga-level unbind conflict side: %v", err)
	}
	if _, ok := e.al.Entry(1002); !ok {
		t.Fatal("unbind without delete removed remote 1002")
	}

	// Manga-level Unbind with deleteRemote=true deletes remote and clears all members (no ghost bindings).
	if err := e.svc.Unbind(e.ctx, e.user, recA.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.al.Entry(1001); ok {
		t.Fatal("remote entry 1001 survived manga-level unbind with deleteRemote")
	}
	for _, m := range []model.MangaID{a, b, c} {
		if got := e.aniListRecords(t, m); len(got) != 0 {
			t.Fatalf("ghost binding left on member %d: %v", m, got)
		}
	}
}

func TestWorkBindingClampsInitialProgress(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	a, b := e.manga, e.addManga(t, "/b")
	work, _, err := e.db.SaveWork(e.ctx, e.user, 0, 0, a, []model.MangaID{a, b})
	if err != nil {
		t.Fatal(err)
	}

	// Remote entry 1001 has TotalChapters=20; passing 25 clamps to 20 and marks Completed.
	rec, err := e.svc.BindWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, nil, 25)
	if err != nil {
		t.Fatal(err)
	}
	if rec.LastChapterRead != 20 || rec.Status != 2 || rec.FinishedAt.IsZero() {
		t.Fatalf("BindWork clamped record = %+v", rec)
	}
	entry, ok := e.al.Entry(1001)
	if !ok || entry.Progress != 20 || entry.Status != "COMPLETED" || entry.Completed == ([3]int{}) {
		t.Fatalf("BindWork clamped remote entry = %+v", entry)
	}
	for _, m := range []model.MangaID{a, b} {
		recs, err := e.svc.Records(e.ctx, e.user, m)
		if err != nil || len(recs) != 1 || recs[0].LastChapterRead != 20 || recs[0].Status != 2 || recs[0].FinishedAt.IsZero() {
			t.Fatalf("member %d records after clamped BindWork = %+v, %v", m, recs, err)
		}
	}

	// Standalone manga Bind also clamps when local read progress exceeds TotalChapters.
	e.al.DeleteEntry(1001)
	solo := e.addManga(t, "/solo")
	syncRes, err := e.db.SyncChapters(e.ctx, solo, []model.ChapterInfo{
		{URL: "/solo/25", Name: "Ch 25", Number: 25, SourceOrder: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if err := e.db.PatchChapterStates(e.ctx, e.user, syncRes.IDs, store.StatePatch{Read: &yes}); err != nil {
		t.Fatal(err)
	}
	soloRec, err := e.svc.Bind(e.ctx, e.user, solo, model.TrackerAniList, 1001, nil)
	if err != nil {
		t.Fatal(err)
	}
	if soloRec.LastChapterRead != 20 || soloRec.Status != 2 || soloRec.FinishedAt.IsZero() {
		t.Fatalf("standalone Bind clamped record = %+v", soloRec)
	}
	if entry, _ := e.al.Entry(1001); entry.Progress != 20 || entry.Status != "COMPLETED" {
		t.Fatalf("standalone Bind clamped remote = %+v", entry)
	}
}

func TestPatchChapterExceedingTotalPreservesValue(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}

	// Standalone manga PATCH above TotalChapters (20) keeps 25 and does not auto-complete.
	solo := e.addManga(t, "/solo-patch")
	soloRec, err := e.svc.Bind(e.ctx, e.user, solo, model.TrackerAniList, 1001, nil)
	if err != nil {
		t.Fatal(err)
	}
	ch25 := 25.0
	gotSolo, err := e.svc.Update(e.ctx, e.user, soloRec.ID, tracking.Patch{LastChapterRead: &ch25})
	if err != nil {
		t.Fatal(err)
	}
	if gotSolo.LastChapterRead != 25 || gotSolo.Status != 1 || !gotSolo.FinishedAt.IsZero() {
		t.Fatalf("standalone Update(>total) = %+v, want ch=25 status=1 unfinished", gotSolo)
	}
	if entry, _ := e.al.Entry(1001); entry.Progress != 25 || entry.Status != "CURRENT" {
		t.Fatalf("standalone Update(>total) remote = %+v, want progress=25 CURRENT", entry)
	}

	// Work-level UpdateWork and work-member Update above TotalChapters also preserve the explicit value.
	e.al.DeleteEntry(1001)
	a, b := e.manga, e.addManga(t, "/b-patch")
	work, _, err := e.db.SaveWork(e.ctx, e.user, 0, 0, a, []model.MangaID{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.BindWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, nil, 0); err != nil {
		t.Fatal(err)
	}
	gotWork, err := e.svc.UpdateWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, tracking.Patch{LastChapterRead: &ch25})
	if err != nil {
		t.Fatal(err)
	}
	if gotWork.LastChapterRead != 25 || gotWork.Status != 1 || !gotWork.FinishedAt.IsZero() {
		t.Fatalf("UpdateWork(>total) = %+v, want ch=25 status=1 unfinished", gotWork)
	}
	if entry, _ := e.al.Entry(1001); entry.Progress != 25 || entry.Status != "CURRENT" {
		t.Fatalf("UpdateWork(>total) remote = %+v, want progress=25 CURRENT", entry)
	}

	bRecs, err := e.svc.Records(e.ctx, e.user, b)
	if err != nil || len(bRecs) != 1 || bRecs[0].LastChapterRead != 25 || bRecs[0].Status != 1 {
		t.Fatalf("member b after UpdateWork(>total) = %+v, %v", bRecs, err)
	}
	ch26 := 26.0
	gotMember, err := e.svc.Update(e.ctx, e.user, bRecs[0].ID, tracking.Patch{LastChapterRead: &ch26})
	if err != nil {
		t.Fatal(err)
	}
	if gotMember.LastChapterRead != 26 || gotMember.Status != 1 || !gotMember.FinishedAt.IsZero() {
		t.Fatalf("member Update(>total) = %+v, want ch=26 status=1 unfinished", gotMember)
	}
	if entry, _ := e.al.Entry(1001); entry.Progress != 26 || entry.Status != "CURRENT" {
		t.Fatalf("member Update(>total) remote = %+v, want progress=26 CURRENT", entry)
	}
}

func TestWorkTrackConcurrentWrites(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Login(e.ctx, e.user, model.TrackerAniList, "", "al-token"); err != nil {
		t.Fatal(err)
	}
	a, b := e.manga, e.addManga(t, "/b")
	work, _, err := e.db.SaveWork(e.ctx, e.user, 0, 0, a, []model.MangaID{a, b})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := e.svc.BindWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Concurrent manga-level Update (score) and work-level AdvanceWork must serialize via writeKey.
	var wg sync.WaitGroup
	for n := 1; n <= 15; n++ {
		wg.Go(func() {
			if _, err := e.svc.AdvanceWork(e.ctx, e.user, work.ID, model.TrackerAniList, 1001, float64(n)); err != nil {
				t.Error(err)
			}
		})
		score := strconv.Itoa(n % 10)
		wg.Go(func() {
			if _, err := e.svc.Update(e.ctx, e.user, rec.ID, tracking.Patch{Score: &score}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if entry, _ := e.al.Entry(1001); entry.Progress != 15 {
		t.Fatalf("remote progress regressed to %v", entry.Progress)
	}
	for _, m := range []model.MangaID{a, b} {
		recs, err := e.svc.Records(e.ctx, e.user, m)
		if err != nil || len(recs) != 1 || recs[0].LastChapterRead != 15 {
			t.Fatalf("member %d records after concurrent writes = %+v, %v", m, recs, err)
		}
	}

	// Concurrent manga-level Bind to different entries on the same work: only one reaches the tracker.
	c, d := e.addManga(t, "/c"), e.addManga(t, "/d")
	if _, _, err := e.db.SaveWork(e.ctx, e.user, 0, 0, c, []model.MangaID{c, d}); err != nil {
		t.Fatal(err)
	}
	var bound sync.WaitGroup
	bound.Go(func() { e.svc.Bind(e.ctx, e.user, c, model.TrackerAniList, 1002, nil) })
	bound.Go(func() { e.svc.Bind(e.ctx, e.user, d, model.TrackerAniList, 1003, nil) })
	bound.Wait()
	_, ok2 := e.al.Entry(1002)
	_, ok3 := e.al.Entry(1003)
	if ok2 == ok3 {
		t.Fatalf("concurrent manga-level binds reached tracker: 1002=%v 1003=%v", ok2, ok3)
	}
}
