package store

import (
	"database/sql"
	"runtime"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func syncReconcileChapters(t *testing.T, f fixture, chapters ...model.ChapterInfo) SyncResult {
	t.Helper()
	result, err := f.db.SyncChapters(t.Context(), f.manga, chapters)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSyncChaptersReconcilesStagedURLChange(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	old := model.ChapterInfo{URL: "fiction/1", Number: 1, Name: "Chapter 1", Scanlator: "Team A"}
	replacement := old
	replacement.URL = "mirror/fiction/1"
	keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "Chapter 2"}
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	if err := f.db.PatchChapterStates(t.Context(), f.alice, f.chapters[:1], StatePatch{
		Read: ptr(true), Bookmarked: ptr(true), LastPage: ptr(7), ReadAt: at,
	}); err != nil {
		t.Fatal(err)
	}

	overlap := syncReconcileChapters(t, f, old, replacement, keep)
	if overlap.Transferred != 0 {
		t.Fatalf("overlap transferred=%d, want 0 while both URLs are listed", overlap.Transferred)
	}
	if again := syncReconcileChapters(t, f, replacement, keep, old); again.Transferred != 0 || again.Changed() {
		t.Fatalf("second overlap sync = %+v", again)
	}
	id := overlap.IDs[1]
	if err := f.db.PatchChapterStates(t.Context(), f.bob, []model.ChapterID{id}, StatePatch{LastPage: ptr(3)}); err != nil {
		t.Fatal(err)
	}

	after := syncReconcileChapters(t, f, replacement, keep, replacement)
	retry := syncReconcileChapters(t, f, replacement, keep)
	states, err := f.db.ChapterStates(t.Context(), f.alice, f.manga)
	if err != nil {
		t.Fatal(err)
	}
	history, _, err := f.db.History(t.Context(), f.alice, HistoryQuery{Limit: 20, PerChapter: true})
	if err != nil || len(history) != 1 {
		t.Fatalf("history entries=%d, err=%v; want 1", len(history), err)
	}
	s := states[id]
	if after.Transferred != 1 || retry.Transferred != 0 || !s.Read || !s.Bookmarked || s.LastPage != 7 ||
		!s.LastReadAt.Equal(at) || history[0].Chapter.ID != id || !history[0].Chapter.MissingSince.IsZero() {
		t.Fatalf("drop/retry transfers=%d/%d; replacement read=%t bookmark=%t page=%d; history URL=%q missing=%t; want transfers=1/0, read=true, bookmark=true, page=7, history URL=%q",
			after.Transferred, retry.Transferred, s.Read, s.Bookmarked, s.LastPage, history[0].Chapter.URL,
			!history[0].Chapter.MissingSince.IsZero(), replacement.URL)
	}
	if after.Added != 0 || after.Missing != 1 || after.Ambiguous != 0 || len(after.New) != 0 ||
		after.IDs[0] != id || after.IDs[2] != id || retry.Changed() {
		t.Fatalf("drop sync = %+v, retry = %+v", after, retry)
	}
	if predecessor := chaptersByURL(t, f.db, f.manga)[old.URL]; predecessor.ID != f.chapters[0] || predecessor.MissingSince.IsZero() {
		t.Fatalf("predecessor = %+v, want its original ID marked missing", predecessor)
	}
	bob, err := f.db.ChapterStates(t.Context(), f.bob, f.manga)
	if b := bob[id]; err != nil || b.LastPage != 3 || b.Read || b.Bookmarked {
		t.Fatalf("other user's state = %+v, err=%v", b, err)
	}

	direct := replacement
	direct.URL = "other/fiction/1"
	next := syncReconcileChapters(t, f, direct, keep)
	nextRetry := syncReconcileChapters(t, f, direct, keep)
	states, err = f.db.ChapterStates(t.Context(), f.alice, f.manga)
	if err != nil || next.Transferred != 1 || len(next.New) != 0 || !states[next.IDs[0]].Bookmarked ||
		nextRetry.IDs[0] != next.IDs[0] || nextRetry.Transferred != 0 || nextRetry.Changed() {
		t.Fatalf("direct change after staged change = %+v, retry = %+v, states = %+v, err = %v", next, nextRetry, states, err)
	}
}

func TestSyncChaptersDoesNotGuessURLReplacement(t *testing.T) {
	t.Parallel()
	old := model.ChapterInfo{URL: "fiction/1", Number: 1, Name: "Chapter 1", Scanlator: "Team A"}
	replacement := old
	replacement.URL = "mirror/fiction/1"
	rival := replacement
	rival.URL = "alternate/fiction/1"
	rival.Scanlator = ""
	otherTeam := rival
	otherTeam.Scanlator = "Team B"
	keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "Chapter 2"}
	newNumber := replacement
	newNumber.Number = 3
	newTitle := replacement
	newTitle.Name = "Revised edition"
	unknownOld, unknownReplacement := old, replacement
	unknownOld.Number, unknownReplacement.Number = -1, -1
	datedOld, datedReplacement := old, replacement
	datedOld.UploadedAt = time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	datedReplacement.UploadedAt = datedOld.UploadedAt.AddDate(0, 0, 1)

	for _, tc := range []struct {
		name   string
		lists  [][]model.ChapterInfo
		latest []model.ChapterInfo
	}{
		{
			name:   "unreferenced missing predecessor blocks direct match",
			lists:  [][]model.ChapterInfo{{old, rival}},
			latest: []model.ChapterInfo{replacement},
		},
		{
			name:   "unreferenced missing predecessor blocks staged match",
			lists:  [][]model.ChapterInfo{{old, replacement, rival}},
			latest: []model.ChapterInfo{replacement},
		},
		{
			name:   "retained and new successors both match",
			lists:  [][]model.ChapterInfo{{old, replacement}},
			latest: []model.ChapterInfo{replacement, rival},
		},
		{
			name:   "two retained successors match",
			lists:  [][]model.ChapterInfo{{old, replacement, rival}},
			latest: []model.ChapterInfo{replacement, rival},
		},
		{
			name:   "returning URL had no overlap",
			lists:  [][]model.ChapterInfo{{old, replacement}, {old}},
			latest: []model.ChapterInfo{replacement},
		},
		{
			name:   "ambiguous drop cannot be resolved on retry",
			lists:  [][]model.ChapterInfo{{old, replacement, rival}, {replacement, rival}},
			latest: []model.ChapterInfo{replacement},
		},
		{
			name:   "retained URL cannot claim a previously missing chapter",
			lists:  [][]model.ChapterInfo{{old, newNumber}, {newNumber}, {replacement}},
			latest: []model.ChapterInfo{replacement},
		},
		{
			name:   "same number appears only after renumbering",
			lists:  [][]model.ChapterInfo{{old, newNumber}},
			latest: []model.ChapterInfo{replacement},
		},
		{
			name:   "different chapter title",
			lists:  [][]model.ChapterInfo{{old, newTitle}},
			latest: []model.ChapterInfo{newTitle},
		},
		{
			name:   "different scanlator",
			lists:  [][]model.ChapterInfo{{old, otherTeam}},
			latest: []model.ChapterInfo{otherTeam},
		},
		{
			name:   "unknown scanlator is not an exact staged match",
			lists:  [][]model.ChapterInfo{{old, rival}},
			latest: []model.ChapterInfo{rival},
		},
		{
			name:   "unknown chapter number",
			lists:  [][]model.ChapterInfo{{unknownOld, unknownReplacement}},
			latest: []model.ChapterInfo{unknownReplacement},
		},
		{
			name:   "different known upload dates",
			lists:  [][]model.ChapterInfo{{datedOld, datedReplacement}},
			latest: []model.ChapterInfo{datedReplacement},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			id := f.chapters[0]
			if err := f.db.PatchChapterStates(t.Context(), f.alice, []model.ChapterID{id}, StatePatch{
				Bookmarked: ptr(true), LastPage: ptr(7),
			}); err != nil {
				t.Fatal(err)
			}
			for _, list := range tc.lists {
				if got := syncReconcileChapters(t, f, append(list, keep)...); got.Transferred != 0 {
					t.Fatalf("setup transferred data: %+v", got)
				}
			}
			got := syncReconcileChapters(t, f, append(tc.latest, keep)...)
			states, err := f.db.ChapterStates(t.Context(), f.alice, f.manga)
			oldChapter, chapterErr := f.db.Chapter(t.Context(), id)
			if got.Transferred != 0 || err != nil || !states[id].Bookmarked || states[id].LastPage != 7 ||
				chapterErr != nil || oldChapter.MissingSince.IsZero() {
				t.Fatalf("drop transfers=%d; predecessor present=%t missing=%t state=%+v; want transfers=0 and predecessor missing with its bookmark and page 7",
					got.Transferred, chapterErr == nil, !oldChapter.MissingSince.IsZero(), states[id])
			}
			for _, candidate := range got.IDs {
				if s := states[candidate]; s.Bookmarked || s.LastPage != 0 {
					t.Fatalf("listed chapter %d received predecessor state: %+v", candidate, s)
				}
			}
		})
	}
}

func TestSyncChaptersDoesNotMoveProgressBackToOlderURL(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	old := model.ChapterInfo{URL: "fiction/1", Number: 1, Name: "Chapter 1", Scanlator: "Team A"}
	keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "Chapter 2"}
	replacement := old
	replacement.URL = "mirror/fiction/1"
	id := syncReconcileChapters(t, f, old, replacement, keep).IDs[1]
	if err := f.db.PatchChapterStates(t.Context(), f.alice, []model.ChapterID{id}, StatePatch{Bookmarked: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	got := syncReconcileChapters(t, f, old, keep)
	states, err := f.db.ChapterStates(t.Context(), f.alice, f.manga)
	if err != nil || got.Transferred != 0 || !states[id].Bookmarked || states[got.IDs[0]].Bookmarked {
		t.Fatalf("older list transferred %d; older bookmarked=%t newer bookmarked=%t, err=%v",
			got.Transferred, states[got.IDs[0]].Bookmarked, states[id].Bookmarked, err)
	}
}

func TestSyncChaptersKeepsStateAfterURLReplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		staged  bool
		overlap bool
	}{
		{name: "staged change then old URL", staged: true},
		{name: "staged change then replayed overlap", staged: true, overlap: true},
		{name: "direct change then old URL"},
		{name: "direct change then replayed overlap", overlap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			old := model.ChapterInfo{URL: "fiction/1", Number: 1, Name: "Chapter 1", Scanlator: "Team A"}
			keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "Chapter 2"}
			current := old
			current.URL = "mirror/fiction/1"
			oldID := f.chapters[0]
			readAt := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
			if err := f.db.PatchChapterStates(t.Context(), f.alice, []model.ChapterID{oldID}, StatePatch{
				Read: ptr(true), Bookmarked: ptr(true), LastPage: ptr(7), ReadAt: readAt,
			}); err != nil {
				t.Fatal(err)
			}
			if tc.staged {
				syncReconcileChapters(t, f, old, current, keep)
			}
			transfer := syncReconcileChapters(t, f, current, keep)
			if transfer.Transferred != 1 || len(transfer.New) != 0 {
				t.Fatalf("initial transfer = %+v, want one transfer and no news", transfer)
			}
			currentID := transfer.IDs[0]
			for i := range 3 {
				if tc.overlap {
					syncReconcileChapters(t, f, old, current, keep)
				}
				replay := syncReconcileChapters(t, f, old, keep)
				states, err := f.db.ChapterStates(t.Context(), f.alice, f.manga)
				if err != nil {
					t.Fatal(err)
				}
				previous, latest := states[replay.IDs[0]], states[currentID]
				if replay.Transferred != 0 || previous.Read || previous.Bookmarked ||
					!latest.Read || !latest.Bookmarked || latest.LastPage != 7 || !latest.LastReadAt.Equal(readAt) {
					t.Fatalf("replay %d transferred=%d, old read=%t bookmark=%t, current read=%t bookmark=%t page=%d; want 0, false, false, true, true, 7",
						i, replay.Transferred, previous.Read, previous.Bookmarked, latest.Read, latest.Bookmarked, latest.LastPage)
				}
				if replay.IDs[0] != oldID || replay.Added != 0 || len(replay.New) != 0 {
					t.Fatalf("replay %d reused URL %q with result %+v, want original ID %d and no news", i, old.URL, replay, oldID)
				}
				if got := syncReconcileChapters(t, f, current, keep); got.IDs[0] != currentID || got.Transferred != 0 || got.Added != 0 {
					t.Fatalf("restore %d = %+v, want existing chapter %d without a transfer", i, got, currentID)
				}
			}
			history, _, err := f.db.History(t.Context(), f.alice, HistoryQuery{Limit: 20, PerChapter: true})
			if err != nil || len(history) != 1 || history[0].Chapter.ID != currentID || !history[0].Chapter.MissingSince.IsZero() {
				t.Fatalf("history = %+v, err=%v, want one entry for listed chapter %d", history, err, currentID)
			}
		})
	}
}

// A reader that opened a chapter before its URL changed, or a device that was
// offline then, still writes to the previous ID. The next refresh brings that
// data to the listed chapter instead of leaving it on the missing one.
func TestSyncChaptersMovesLateWritesToSuccessor(t *testing.T) {
	t.Parallel()
	old := model.ChapterInfo{URL: "fiction/1", Number: 1, Name: "Chapter 1", Scanlator: "Team A"}
	keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "Chapter 2"}
	current := old
	current.URL = "mirror/fiction/1"
	renamed := current
	renamed.Name = "Revised edition"
	readAt := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	progress := func(t *testing.T, f fixture, id model.ChapterID, page int, at time.Time) {
		t.Helper()
		if err := f.db.PatchChapterStates(t.Context(), f.alice, []model.ChapterID{id}, StatePatch{LastPage: &page, ReadAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		listed model.ChapterInfo
		late   func(*testing.T, fixture, model.ChapterID)
		page   int
		at     time.Time
		marks  string
		moved  int
	}{
		{name: "progress", listed: current, page: 20, at: readAt.Add(time.Minute), moved: 1,
			late: func(t *testing.T, f fixture, id model.ChapterID) { progress(t, f, id, 20, readAt.Add(time.Minute)) }},
		{name: "page bookmark", listed: current, page: 3, at: readAt, marks: "5", moved: 1,
			late: func(t *testing.T, f fixture, id model.ChapterID) {
				key := model.MetaKey{Scope: model.MetaChapter, TargetID: int64(id), Key: testBookmarkKey}
				if err := f.db.SetMeta(t.Context(), f.alice, map[model.MetaKey]string{key: "5"}); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "different title", listed: renamed, page: 3, at: readAt,
			late: func(t *testing.T, f fixture, id model.ChapterID) { progress(t, f, id, 20, readAt.Add(time.Minute)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			syncReconcileChapters(t, f, old, keep)
			oldID := f.chapters[0]
			progress(t, f, oldID, 3, readAt)
			first := syncReconcileChapters(t, f, tc.listed, keep)
			if first.Transferred != 1 {
				t.Fatalf("URL change = %+v, want one transfer", first)
			}
			id := first.IDs[0]
			if tc.marks != "" {
				tick() // a bookmark in the refresh's own millisecond stays put
			}
			tc.late(t, f, oldID)

			next := syncReconcileChapters(t, f, tc.listed, keep)
			if next.Transferred != tc.moved || next.Changed() != (tc.moved > 0) || len(next.New) != 0 {
				t.Fatalf("refresh after a late write = %+v, want %d transfers and no news", next, tc.moved)
			}
			states, err := f.db.ChapterStates(t.Context(), f.alice, f.manga)
			if err != nil {
				t.Fatal(err)
			}
			if s := states[id]; s.LastPage != tc.page || !s.LastReadAt.Equal(tc.at) {
				t.Fatalf("listed chapter = %+v, want page %d read at %v", s, tc.page, tc.at)
			}
			checkBookmarkRows(t, f.db, f.alice, int64(id), tc.marks, tc.marks)
			if _, left := states[oldID]; left != (tc.moved == 0) {
				t.Fatalf("previous chapter keeps state = %t after %d transfers", left, tc.moved)
			}
			if again := syncReconcileChapters(t, f, tc.listed, keep); again.Transferred != 0 || again.Changed() {
				t.Fatalf("repeated refresh = %+v, want no change", again)
			}
		})
	}
}

// A late write does not settle a match that was ambiguous when the chapter
// disappeared, but an earlier URL of the same chapter does not make it so.
func TestSyncChaptersLateWritesKeepAmbiguity(t *testing.T) {
	t.Parallel()
	old := model.ChapterInfo{URL: "fiction/1", Number: 1, Name: "Chapter 1", Scanlator: "Team A"}
	keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "Chapter 2"}
	current, rival := old, old
	current.URL, rival.URL = "mirror/fiction/1", "alternate/fiction/1"
	for _, tc := range []struct {
		name  string
		lists [][]model.ChapterInfo
		late  string // URL written to after the last list
		moved int
	}{
		{"rival disappeared together", [][]model.ChapterInfo{{old, rival, current}, {current}}, old.URL, 0},
		{"rival disappeared later", [][]model.ChapterInfo{{old, rival, current}, {rival, current}, {current}}, old.URL, 0},
		{"earlier URL of the chain", [][]model.ChapterInfo{{old}, {rival}, {current}}, rival.URL, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			for _, list := range tc.lists {
				syncReconcileChapters(t, f, append(list, keep)...)
				tick()
			}
			id := chaptersByURL(t, f.db, f.manga)[tc.late].ID
			if err := f.db.PatchChapterStates(t.Context(), f.alice, []model.ChapterID{id}, StatePatch{LastPage: ptr(9)}); err != nil {
				t.Fatal(err)
			}
			got := syncReconcileChapters(t, f, current, keep)
			states, err := f.db.ChapterStates(t.Context(), f.alice, f.manga)
			if err != nil {
				t.Fatal(err)
			}
			want := id
			if tc.moved > 0 {
				want = got.IDs[0]
			}
			if got.Transferred != tc.moved || len(states) != 1 || states[want].LastPage != 9 {
				t.Fatalf("transferred %d, states %+v; want %d and page 9 on chapter %d", got.Transferred, states, tc.moved, want)
			}
		})
	}
}

// A write that waited for the refresh to release the write lock is dated
// after it, so the next refresh still recognizes it as late.
func TestStateWriteWaitingForRefreshIsDatedAfterIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 2)
	var refreshed int64
	go func() {
		done <- f.db.tx(t.Context(), func(*sql.Tx) error {
			close(held)
			<-release
			refreshed = now()
			return nil
		})
	}()
	<-held
	waiting := f.db.w.Stats().WaitCount
	go func() {
		done <- f.db.PatchChapterStates(t.Context(), f.alice, f.chapters[:1], StatePatch{LastPage: ptr(9)})
	}()
	for f.db.w.Stats().WaitCount == waiting {
		runtime.Gosched()
	}
	tick() // the refresh reads its clock well after the write was requested
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	states, err := f.db.ChapterStates(t.Context(), f.alice, f.manga)
	if err != nil {
		t.Fatal(err)
	}
	if at := states[f.chapters[0]].UpdatedAt.UnixMilli(); at < refreshed {
		t.Fatalf("write dated %d, before the refresh at %d", at, refreshed)
	}
}

func TestSyncChaptersKeepsUploadDateAcrossOmissions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	old := model.ChapterInfo{URL: "fiction/1", Number: 1, Name: "Chapter 1", Scanlator: "Team A",
		UploadedAt: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)}
	keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "Chapter 2"}
	current := old
	current.URL = "mirror/fiction/1"
	current.UploadedAt = old.UploadedAt.AddDate(0, 0, 1)
	oldID, oldDate, currentDate := f.chapters[0], old.UploadedAt, current.UploadedAt
	if err := f.db.PatchChapterStates(t.Context(), f.alice, []model.ChapterID{oldID}, StatePatch{
		Bookmarked: ptr(true), LastPage: ptr(7),
	}); err != nil {
		t.Fatal(err)
	}
	currentID := syncReconcileChapters(t, f, old, current, keep).IDs[1]
	old.UploadedAt, current.UploadedAt = time.Time{}, time.Time{}
	first := syncReconcileChapters(t, f, old, current, keep)
	second := syncReconcileChapters(t, f, old, current, keep)
	got := syncReconcileChapters(t, f, current, keep)
	states, err := f.db.ChapterStates(t.Context(), f.alice, f.manga)
	if err != nil {
		t.Fatal(err)
	}
	if got.Transferred != 0 || states[currentID].Bookmarked || !states[oldID].Bookmarked {
		t.Fatalf("after two date omissions: transferred=%d, old bookmark=%t, current bookmark=%t; want 0, true, false",
			got.Transferred, states[oldID].Bookmarked, states[currentID].Bookmarked)
	}
	if first.Changed() || second.Changed() {
		t.Fatalf("date omissions reported changes: first=%+v, second=%+v", first, second)
	}
	chapters := chaptersByURL(t, f.db, f.manga)
	if !chapters[old.URL].UploadedAt.Equal(oldDate) || !chapters[current.URL].UploadedAt.Equal(currentDate) {
		t.Fatalf("upload dates = %v and %v, want %v and %v", chapters[old.URL].UploadedAt, chapters[current.URL].UploadedAt, oldDate, currentDate)
	}
}

func TestSyncChaptersIgnoresUnreferencedHistoricalURL(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "Chapter 2"}
	moved := model.ChapterInfo{URL: "mirror/fiction/1", Number: 1, Name: "Chapter 1", Scanlator: "Team A"}
	oldID := syncReconcileChapters(t, f, moved, keep).IDs[0]
	if err := f.db.PatchChapterStates(t.Context(), f.alice, []model.ChapterID{oldID}, StatePatch{Bookmarked: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	moved.URL = "other/fiction/1"
	got := syncReconcileChapters(t, f, moved, keep)
	states, err := f.db.ChapterStates(t.Context(), f.alice, f.manga)
	if err != nil || got.Transferred != 1 || len(got.New) != 0 || !states[got.IDs[0]].Bookmarked {
		t.Fatalf("second URL change transferred %d with %d new chapters, bookmarked=%t, err=%v",
			got.Transferred, len(got.New), states[got.IDs[0]].Bookmarked, err)
	}
}

func TestSyncChaptersReconcilesUnreadURLChange(t *testing.T) {
	t.Parallel()
	t.Run("direct and consecutive unread URL changes inherit fetched_at and page_count", func(t *testing.T) {
		f := newFixture(t)
		keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "第2话", SourceOrder: 0}
		if err := f.db.SetChapterPageCount(t.Context(), f.chapters[0], 24); err != nil {
			t.Fatal(err)
		}
		orig, err := f.db.Chapter(t.Context(), f.chapters[0])
		if err != nil {
			t.Fatal(err)
		}

		tick()
		first := syncReconcileChapters(t, f,
			model.ChapterInfo{URL: "mirror/fiction/1", Number: 1, Name: "第1话", SourceOrder: 1},
			keep,
		)
		if first.Added != 1 || first.Missing != 1 || first.Transferred != 0 || first.Ambiguous != 0 || len(first.New) != 0 {
			t.Fatalf("first unread URL change = %+v, want Added=1 Missing=1 Transferred=0 Ambiguous=0 New=[]", first)
		}
		ch1, err := f.db.Chapter(t.Context(), first.IDs[0])
		if err != nil {
			t.Fatal(err)
		}
		if !ch1.FetchedAt.Equal(orig.FetchedAt) || ch1.PageCount != 24 {
			t.Fatalf("first successor = (FetchedAt=%v, PageCount=%d), want (%v, 24)", ch1.FetchedAt, ch1.PageCount, orig.FetchedAt)
		}

		tick()
		second := syncReconcileChapters(t, f,
			model.ChapterInfo{URL: "other/fiction/1", Number: 1, Name: "第1话", SourceOrder: 1},
			keep,
		)
		if second.Added != 1 || second.Missing != 1 || second.Transferred != 0 || second.Ambiguous != 0 || len(second.New) != 0 {
			t.Fatalf("second unread URL change = %+v, want Added=1 Missing=1 Transferred=0 Ambiguous=0 New=[]", second)
		}
		ch2, err := f.db.Chapter(t.Context(), second.IDs[0])
		if err != nil {
			t.Fatal(err)
		}
		if !ch2.FetchedAt.Equal(orig.FetchedAt) || ch2.PageCount != 24 {
			t.Fatalf("second successor = (FetchedAt=%v, PageCount=%d), want (%v, 24)", ch2.FetchedAt, ch2.PageCount, orig.FetchedAt)
		}
	})

	t.Run("ambiguous unread URL change stays in New and does not inherit metadata", func(t *testing.T) {
		f := newFixture(t)
		keep := model.ChapterInfo{URL: "fiction/2", Number: 2, Name: "第2话", SourceOrder: 0}
		if err := f.db.SetChapterPageCount(t.Context(), f.chapters[0], 24); err != nil {
			t.Fatal(err)
		}
		orig, err := f.db.Chapter(t.Context(), f.chapters[0])
		if err != nil {
			t.Fatal(err)
		}

		tick()
		got := syncReconcileChapters(t, f,
			model.ChapterInfo{URL: "mirror-a/fiction/1", Number: 1, Name: "第1话", SourceOrder: 2},
			model.ChapterInfo{URL: "mirror-b/fiction/1", Number: 1, Name: "第1话", SourceOrder: 1},
			keep,
		)
		if got.Ambiguous != 2 || got.Transferred != 0 || len(got.New) != 2 {
			t.Fatalf("ambiguous unread URL change = %+v, want Ambiguous=2 Transferred=0 len(New)=2", got)
		}
		for _, id := range got.IDs[:2] {
			ch, err := f.db.Chapter(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if !ch.FetchedAt.After(orig.FetchedAt) || ch.PageCount != 0 {
				t.Fatalf("ambiguous candidate %d = (FetchedAt=%v, PageCount=%d), want FetchedAt > %v and PageCount=0",
					id, ch.FetchedAt, ch.PageCount, orig.FetchedAt)
			}
		}
	})
}
