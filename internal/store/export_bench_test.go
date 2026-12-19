package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

// BenchmarkExportAndSync measures ExportUser and SyncTx.Snapshot across
// empty/idle, typical, and stress library sizes with mixed local and imported
// read events.
func BenchmarkExportAndSync(b *testing.B) {
	scenarios := []struct {
		name     string
		manga    int
		chapters int
	}{
		{name: "empty", manga: 0, chapters: 0},
		{name: "typical", manga: 100, chapters: 50},
		{name: "stress", manga: 500, chapters: 100},
	}
	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			ctx := context.Background()
			db, err := Open(ctx, b.TempDir()+"/shiki.db")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { db.Close() })
			u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
			if err != nil {
				b.Fatal(err)
			}
			if sc.manga > 0 {
				queries := []string{
					`INSERT INTO source (id, key, kind, name) VALUES (1, 'fake', 'plugin', 'Fake')`,
					`INSERT INTO source_alias (mihon_id, source_id, chapter_url_rule) VALUES (100, 1, '')`,
					fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
						INSERT INTO manga (id, source_id, url, title, created_at)
						SELECT i, 1, '/m/' || i, 'Manga ' || i, 1700000000000 FROM n`, sc.manga),
					fmt.Sprintf(`INSERT INTO library_entry (user_id, manga_id, added_at)
						SELECT %d, id, 1700000000000 FROM manga`, u.ID),
					fmt.Sprintf(`WITH RECURSIVE c(j) AS (SELECT 0 UNION ALL SELECT j + 1 FROM c WHERE j + 1 < %d)
						INSERT INTO chapter (id, manga_id, url, name, number, source_order, fetched_at)
						SELECT m.id * 1000 + c.j, m.id, '/m/' || m.id || '/' || c.j, 'Ch ' || c.j, c.j, %d - 1 - c.j, 1700000000000
						FROM manga m, c`, sc.chapters, sc.chapters),
					fmt.Sprintf(`INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at)
						SELECT %d, id, 1, 0, 20, 1700000000000 + (id %% 1000) * 1000, 1700000000000
						FROM chapter WHERE (id %% 1000) < %d`, u.ID, sc.chapters/2),
					fmt.Sprintf(`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported)
						SELECT %d, chapter_id, last_read_at, 60000, 1 FROM chapter_state WHERE user_id = %d`, u.ID, u.ID),
					fmt.Sprintf(`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported)
						SELECT %d, chapter_id, last_read_at - 1000, 20000, 0 FROM chapter_state WHERE user_id = %d AND (chapter_id %% 2) = 0`, u.ID, u.ID),
					fmt.Sprintf(`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported)
						SELECT %d, chapter_id, last_read_at + 1000, 15000, 0 FROM chapter_state WHERE user_id = %d AND (chapter_id %% 4) = 0`, u.ID, u.ID),
				}
				for _, q := range queries {
					if _, err := db.w.ExecContext(ctx, q); err != nil {
						b.Fatalf("%s: %v", q, err)
					}
				}
			}

			b.Run("ExportUser", func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					exp, err := db.ExportUser(ctx, u.ID)
					if err != nil || len(exp.Manga) != sc.manga {
						b.Fatalf("ExportUser: %d manga, %v", len(exp.Manga), err)
					}
				}
			})

			b.Run("SyncSnapshot", func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					tx, err := db.r.BeginTx(ctx, nil)
					if err != nil {
						b.Fatal(err)
					}
					snap, unmapped, err := (SyncTx{tx: tx, userID: u.ID}).Snapshot(ctx)
					_ = tx.Rollback()
					if err != nil || unmapped != 0 || len(snap.Manga) != sc.manga {
						b.Fatalf("Snapshot: %d manga, unmapped=%d, %v", len(snap.Manga), unmapped, err)
					}
				}
			})
		})
	}
}
