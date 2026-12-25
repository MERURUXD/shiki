package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func seedQueuedDownloads(tb testing.TB, db *DB, n, sources int, futureRetryEvery int, now time.Time) []model.ChapterID {
	tb.Helper()
	if n == 0 {
		return nil
	}
	ctx := context.Background()
	nowMs := now.UnixMilli()
	futureMs := now.Add(5 * time.Minute).UnixMilli()
	queries := []string{
		fmt.Sprintf(`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM s WHERE i < %d)
			INSERT INTO source (id, key, kind, name)
			SELECT i, 'src-' || i, 'plugin', 'Source ' || i FROM s`, sources),
		fmt.Sprintf(`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM s WHERE i < %d)
			INSERT INTO manga (id, source_id, url, title, created_at)
			SELECT i, i, '/m/' || i, 'Manga ' || i, %d FROM s`, sources, nowMs),
		fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d)
			INSERT INTO chapter (id, manga_id, url, name, number, source_order, fetched_at)
			SELECT i, ((i - 1) %% %d) + 1, '/c/' || i, 'Chapter ' || i, i, i, %d FROM c`, n, sources, nowMs),
	}
	if futureRetryEvery > 0 {
		queries = append(queries, fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d)
			INSERT INTO download (chapter_id, state, position, retry_at, queued_at)
			SELECT i, 'queued', i, CASE WHEN i %% %d = 0 THEN %d ELSE NULL END, %d FROM c`, n, futureRetryEvery, futureMs, nowMs))
	} else {
		queries = append(queries, fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d)
			INSERT INTO download (chapter_id, state, position, retry_at, queued_at)
			SELECT i, 'queued', i, NULL, %d FROM c`, n, nowMs))
	}
	for _, q := range queries {
		if _, err := db.w.ExecContext(ctx, q); err != nil {
			tb.Fatalf("%s: %v", q, err)
		}
	}
	ids := make([]model.ChapterID, n)
	for i := range n {
		ids[i] = model.ChapterID(i + 1)
	}
	return ids
}

// BenchmarkDispatchQueueScan measures selecting up to 3 ready queued downloads
// (one per non-busy source) and finding the earliest future retry across queue
// sizes from empty to stress scale.
func BenchmarkDispatchQueueScan(b *testing.B) {
	scenarios := []struct {
		name string
		n    int
	}{
		{name: "empty_0", n: 0},
		{name: "small_10", n: 10},
		{name: "typical_500", n: 500},
		{name: "stress_5000", n: 5000},
	}
	const (
		numSources = 8
		limit      = 3
	)
	busySources := []model.SourceID{1, 2}
	now := time.UnixMilli(1700000000000).UTC()

	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			ctx := context.Background()
			db, err := Open(ctx, b.TempDir()+"/shiki.db")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { db.Close() })
			seedQueuedDownloads(b, db, sc.n, numSources, 5, now)

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				queue, next, err := db.NextQueuedDownloads(ctx, now, busySources, limit)
				if err != nil {
					b.Fatal(err)
				}
				if sc.n == 0 {
					if len(queue) != 0 || !next.IsZero() {
						b.Fatalf("empty queue = %d, next=%v", len(queue), next)
					}
				} else if len(queue) != limit {
					b.Fatalf("picked %d, want %d", len(queue), limit)
				}
			}
		})
	}
}

// BenchmarkRemoveDownloads measures RemoveDownloads across empty, small,
// typical, and stress batch sizes.
func BenchmarkRemoveDownloads(b *testing.B) {
	scenarios := []struct {
		name string
		n    int
	}{
		{name: "empty_0", n: 0},
		{name: "small_10", n: 10},
		{name: "typical_200", n: 200},
		{name: "stress_1000", n: 1000},
	}
	now := time.UnixMilli(1700000000000).UTC()
	nowMs := now.UnixMilli()

	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			ctx := context.Background()
			db, err := Open(ctx, b.TempDir()+"/shiki.db")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { db.Close() })
			ids := seedQueuedDownloads(b, db, sc.n, 4, 0, now)
			reinsert := ""
			if sc.n > 0 {
				reinsert = fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d)
					INSERT INTO download (chapter_id, state, position, queued_at)
					SELECT i, 'queued', i, %d FROM c`, sc.n, nowMs)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				if i > 0 && reinsert != "" {
					b.StopTimer()
					if _, err := db.w.ExecContext(ctx, reinsert); err != nil {
						b.Fatal(err)
					}
					b.StartTimer()
				}
				gone, err := db.RemoveDownloads(ctx, ids, true)
				if err != nil {
					b.Fatal(err)
				}
				if len(gone) != sc.n {
					b.Fatalf("removed %d, want %d", len(gone), sc.n)
				}
			}
		})
	}
}
