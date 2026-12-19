package store

import (
	"context"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestPatchChapterStatesTimestampGuard(t *testing.T) {
	ctx := context.Background()
	t1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Minute)
	t3 := t2.Add(10 * time.Minute)

	assertState := func(t *testing.T, f fixture, ch model.ChapterID, wantRead bool, wantPage int, wantReadAt time.Time) {
		t.Helper()
		states, err := f.db.ChapterStates(ctx, f.alice, f.manga)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := states[ch]
		if !ok {
			t.Fatalf("chapter %d state missing", ch)
		}
		if got.Read != wantRead || got.LastPage != wantPage || !got.LastReadAt.Equal(wantReadAt) {
			t.Fatalf("chapter %d state = {Read:%v LastPage:%d LastReadAt:%v}, want {Read:%v LastPage:%d LastReadAt:%v}",
				ch, got.Read, got.LastPage, got.LastReadAt, wantRead, wantPage, wantReadAt)
		}
	}

	assertUnread := func(t *testing.T, counts []MangaUnread, manga model.MangaID, want int) {
		t.Helper()
		if len(counts) != 1 || counts[0].ID != manga || counts[0].Unread != want {
			t.Fatalf("unread counts = %+v, want [{ID:%d Unread:%d}]", counts, manga, want)
		}
	}

	t.Run("older patch does not clobber newer read state and unread count", func(t *testing.T) {
		f := newFixture(t)
		c0 := f.chapters[0]

		counts, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(true),
			LastPage: ptr(20),
			ReadAt:   t2,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, true, 20, t2)
		assertUnread(t, counts, f.manga, 1)

		// Out-of-order older patch (T1 < T2) must keep read=true, last_page=20, last_read_at=T2, and unread=1.
		counts, err = f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(false),
			LastPage: ptr(5),
			ReadAt:   t1,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, true, 20, t2)
		assertUnread(t, counts, f.manga, 1)

		// Retrying the same stale patch remains idempotent.
		counts, err = f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(false),
			LastPage: ptr(5),
			ReadAt:   t1,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, true, 20, t2)
		assertUnread(t, counts, f.manga, 1)
	})

	t.Run("explicit unread without ReadAt is not resurrected by older read patch", func(t *testing.T) {
		f := newFixture(t)
		c0 := f.chapters[0]

		if _, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(true),
			LastPage: ptr(20),
			ReadAt:   t2,
		}); err != nil {
			t.Fatal(err)
		}

		// Explicit mark unread (ReadAt.IsZero()) applies unconditionally and preserves last_read_at=T2.
		counts, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read: ptr(false),
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, false, 20, t2)
		assertUnread(t, counts, f.manga, 2)

		// Delayed stale read patch (T1 < T2) must not flip read back to true.
		counts, err = f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(true),
			LastPage: ptr(5),
			ReadAt:   t1,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, false, 20, t2)
		assertUnread(t, counts, f.manga, 2)
	})

	t.Run("newer equal and retried timestamps update consistently", func(t *testing.T) {
		f := newFixture(t)
		c0 := f.chapters[0]

		if _, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(true),
			LastPage: ptr(20),
			ReadAt:   t2,
		}); err != nil {
			t.Fatal(err)
		}

		// Newer timestamp (T3 > T2) overwrites read, last_page, and last_read_at.
		counts, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(false),
			LastPage: ptr(10),
			ReadAt:   t3,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, false, 10, t3)
		assertUnread(t, counts, f.manga, 2)

		// Equal timestamp (T3 == T3) applies as expected.
		counts, err = f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(true),
			LastPage: ptr(20),
			ReadAt:   t3,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, true, 20, t3)
		assertUnread(t, counts, f.manga, 1)

		// Retrying the same current patch (T3 == T3) is idempotent.
		counts, err = f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(true),
			LastPage: ptr(20),
			ReadAt:   t3,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, true, 20, t3)
		assertUnread(t, counts, f.manga, 1)
	})

	t.Run("initial null last_read_at accepts first timestamped patch", func(t *testing.T) {
		f := newFixture(t)
		c0 := f.chapters[0]

		// Create row with last_read_at IS NULL via explicit patch without ReadAt.
		counts, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read: ptr(false),
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, false, 0, time.Time{})
		assertUnread(t, counts, f.manga, 2)

		// First timestamped patch (T1) applies cleanly over NULL last_read_at.
		counts, err = f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(true),
			LastPage: ptr(5),
			ReadAt:   t1,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, true, 5, t1)
		assertUnread(t, counts, f.manga, 1)
	})

	t.Run("explicit patches without ReadAt preserve unconditional semantics", func(t *testing.T) {
		f := newFixture(t)
		c0 := f.chapters[0]

		if _, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(true),
			LastPage: ptr(20),
			ReadAt:   t2,
		}); err != nil {
			t.Fatal(err)
		}

		// Explicit unread + page reset without ReadAt applies directly and keeps last_read_at=T2.
		counts, err := f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read:     ptr(false),
			LastPage: ptr(0),
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, false, 0, t2)
		assertUnread(t, counts, f.manga, 2)

		// Explicit mark read without ReadAt also applies directly and keeps last_read_at=T2.
		counts, err = f.db.PatchChapterStatesAndCount(ctx, f.alice, []model.ChapterID{c0}, StatePatch{
			Read: ptr(true),
		})
		if err != nil {
			t.Fatal(err)
		}
		assertState(t, f, c0, true, 0, t2)
		assertUnread(t, counts, f.manga, 1)
	})
}
