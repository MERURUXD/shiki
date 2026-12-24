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
