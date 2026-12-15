package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

// BenchmarkMangaAudience measures finding who has a manga in their library,
// done after each refresh that finds new chapters and for each change to
// shared manga, in a server of a few users with a few thousand manga each.
func BenchmarkMangaAudience(b *testing.B) {
	for _, size := range []struct{ users, manga int }{{1, 5000}, {5, 5000}, {10, 5000}} {
		b.Run(fmt.Sprintf("%dx%d", size.users, size.manga), func(b *testing.B) {
			ctx := context.Background()
			db, err := Open(ctx, b.TempDir()+"/shiki.db")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { db.Close() })
			for _, q := range []string{
				`INSERT INTO source (id, key, kind, name) VALUES (1, 'fake', 'plugin', 'Fake')`,
				fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
					INSERT INTO users (id, name, role, created_at) SELECT i, 'u' || i, 'user', 0 FROM n`, size.users),
				fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
					INSERT INTO manga (id, source_id, url, title, created_at) SELECT i, 1, '/m/' || i, 'M' || i, 0 FROM n`, size.manga),
				`INSERT INTO library_entry (user_id, manga_id, added_at) SELECT u.id, m.id, 0 FROM users u, manga m`,
			} {
				if _, err := db.w.ExecContext(ctx, q); err != nil {
					b.Fatal(err)
				}
			}
			changed := make([]model.MangaID, 20)
			for i := range changed {
				changed[i] = model.MangaID(i*size.manga/len(changed) + 1)
			}
			b.Run("Followers", func(b *testing.B) {
				for i := range b.N {
					users, err := db.Followers(ctx, model.MangaID(i%size.manga+1))
					if err != nil || len(users) != size.users {
						b.Fatalf("%d followers, %v", len(users), err)
					}
				}
			})
			b.Run("CatalogMangaAudience", func(b *testing.B) {
				for range b.N {
					byUser, err := db.CatalogMangaAudience(ctx, changed)
					if err != nil || len(byUser) != size.users {
						b.Fatalf("%d users, %v", len(byUser), err)
					}
				}
			})
		})
	}
}
