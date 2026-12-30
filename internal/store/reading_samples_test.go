package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestReadingSamples(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ms, err := f.db.AddBrowsedManga(ctx, f.source, []model.MangaInfo{{URL: "/second", Title: "Second"}})
	if err != nil {
		t.Fatal(err)
	}
	second := ms[0].ID
	chapters, err := f.db.SyncChapters(ctx, second, []model.ChapterInfo{{URL: "/second/1", Name: "One"}})
	if err != nil {
		t.Fatal(err)
	}

	var reports []ReadSession
	for i := range 21 {
		reports = append(reports, ReadSession{
			Chapter: f.chapters[i%2], SessionID: fmt.Sprintf("session-%d", i),
			StartedAt: fromMillis(2000), Duration: time.Second, Pages: []PageRange{{0, 2}},
		})
	}
	recordTestReading(t, f.db, f.alice, reports...)
	empty := ReadSession{Chapter: chapters.IDs[0], SessionID: "empty", StartedAt: fromMillis(4000), Pages: []PageRange{}}
	recordTestReading(t, f.db, f.alice, empty,
		ReadSession{Chapter: f.chapters[0], SessionID: "older", StartedAt: fromMillis(1000), Pages: []PageRange{}},
		ReadSession{Chapter: f.chapters[0], StartedAt: fromMillis(3000), Duration: time.Second})
	recordTestReading(t, f.db, f.bob, ReadSession{Chapter: f.chapters[0], SessionID: "bob", StartedAt: fromMillis(5000), Pages: []PageRange{}})
	if _, err := f.db.w.ExecContext(ctx, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported, pages)
		VALUES (?, ?, 6000, 1000, 1, '[]')`, f.alice, f.chapters[0]); err != nil {
		t.Fatal(err)
	}

	var want []ReadingEntry
	for i := 20; i >= 1; i-- {
		want = append(want, ReadingEntry{ReadSession: reports[i], Manga: f.manga, Source: f.source})
	}
	want = append(want, ReadingEntry{ReadSession: empty, Manga: second, Source: f.source})
	check := func(ids []int64, expected []ReadingEntry) {
		t.Helper()
		got, err := f.db.ReadingSamples(ctx, f.alice, ids)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(got, expected, sameReadingEntry) {
			t.Fatalf("ReadingSamples(%v) = %+v, want %+v", ids, got, expected)
		}
	}
	check([]int64{int64(second), int64(f.manga), int64(f.manga)}, want)
	check([]int64{int64(second)}, want[20:])
	check(nil, nil)
}

func TestReadingSamplesExcludingSource(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	localSrc, err := f.db.UpsertSource(ctx, model.Source{Key: model.LocalSourceKey, Kind: model.SourcePlugin, Name: "Local"})
	if err != nil {
		t.Fatal(err)
	}
	localBooks, err := f.db.AddBrowsedManga(ctx, localSrc, []model.MangaInfo{{URL: "/local/book", Title: "Local Book"}})
	if err != nil {
		t.Fatal(err)
	}
	localManga := localBooks[0].ID
	localChs, err := f.db.SyncChapters(ctx, localManga, []model.ChapterInfo{{URL: "/local/book/1", Name: "Ch 1"}})
	if err != nil {
		t.Fatal(err)
	}

	remoteSession := ReadSession{
		Chapter: f.chapters[0], SessionID: "remote-1",
		StartedAt: fromMillis(2000), Duration: time.Second, Pages: []PageRange{{0, 5}},
	}
	localSession := ReadSession{
		Chapter: localChs.IDs[0], SessionID: "local-1",
		StartedAt: fromMillis(3000), Duration: 2 * time.Second, Pages: []PageRange{{0, 8}},
	}
	recordTestReading(t, f.db, f.alice, remoteSession, localSession)

	ids := []int64{int64(localManga), int64(f.manga)}
	got, err := f.db.ReadingSamplesExcludingSource(ctx, f.alice, ids, localSrc)
	if err != nil {
		t.Fatal(err)
	}
	wantRemote := []ReadingEntry{{ReadSession: remoteSession, Manga: f.manga, Source: f.source}}
	if !slices.EqualFunc(got, wantRemote, sameReadingEntry) {
		t.Fatalf("ReadingSamplesExcludingSource(localSrc) = %+v, want %+v", got, wantRemote)
	}

	// Local-only request with localSrc excluded returns empty.
	empty, err := f.db.ReadingSamplesExcludingSource(ctx, f.alice, []int64{int64(localManga)}, localSrc)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 {
		t.Fatalf("ReadingSamplesExcludingSource(local only) = %+v, want empty", empty)
	}

	// Zero excludeSource preserves full results.
	all, err := f.db.ReadingSamplesExcludingSource(ctx, f.alice, ids, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("ReadingSamplesExcludingSource(0) len = %d, want 2", len(all))
	}
}
