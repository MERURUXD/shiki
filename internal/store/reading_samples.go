package store

import (
	"context"

	"github.com/MERURUXD/shiki/internal/model"
)

// ReadingSamples returns up to 20 recent local sessions with known pages per manga.
func (db *DB) ReadingSamples(ctx context.Context, uid model.UserID, mangaIDs []int64) ([]ReadingEntry, error) {
	if len(mangaIDs) == 0 {
		return nil, nil
	}
	// CROSS JOIN keeps SQLite probing events by requested chapter. Rank IDs
	// first so older sessions' page lists stay out of the window sort.
	rows, err := db.r.QueryContext(ctx, `WITH ranked AS (
		SELECT c.manga_id, e.id,
			row_number() OVER (PARTITION BY c.manga_id ORDER BY e.read_at DESC, e.id DESC) AS rn
		FROM chapter c CROSS JOIN read_event e INDEXED BY read_event_local ON e.chapter_id = c.id
		WHERE e.user_id = ? AND e.imported = 0 AND e.pages IS NOT NULL
			AND c.manga_id IN (`+placeholders(len(mangaIDs))+`)
	)
	SELECT `+readingEventColumns+`, r.manga_id, m.source_id
	FROM ranked r JOIN read_event e ON e.id = r.id JOIN manga m ON m.id = r.manga_id
	WHERE r.rn <= 20 ORDER BY r.manga_id, r.rn`, append([]any{uid}, anySlice(mangaIDs)...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []ReadingEntry
	for rows.Next() {
		var e readingEvent
		var entry ReadingEntry
		if err := e.scan(rows, &entry.Manga, &entry.Source); err != nil {
			return nil, err
		}
		entry.ReadSession = e.ReadSession
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}
