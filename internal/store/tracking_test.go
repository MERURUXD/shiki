package store

import (
	"database/sql"
	"reflect"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestTracksExcludingSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := openTest(t)

	u1, err := db.CreateUser(ctx, "reader1", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	u2, err := db.CreateUser(ctx, "reader2", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}

	if err := db.tx(ctx, func(tx *sql.Tx) error {
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		exec(`INSERT INTO source (id, key, kind, name, lang) VALUES
			(1, 'remote.src', 'plugin', 'RemoteSrc', 'en'),
			(2, 'local.src', 'foreign', 'LocalSrc', '')`)
		// Manga 1: standalone remote
		// Manga 2: remote member of u1's mixed work (with local manga 3)
		// Manga 3: local member of u1's mixed work
		// Manga 4: standalone local
		// Manga 5: remote member of u1's pure-remote work (with remote manga 6)
		// Manga 6: remote member of u1's pure-remote work; also in u2's mixed work with local manga 4
		exec(`INSERT INTO manga (id, source_id, url, title, initialized, created_at) VALUES
			(1, 1, '/r/1', 'StandaloneRemote', 1, 1700000000000),
			(2, 1, '/r/2', 'MixedRemote', 1, 1700000000000),
			(3, 2, '/l/1', 'MixedLocal', 1, 1700000000000),
			(4, 2, '/l/2', 'StandaloneLocal', 1, 1700000000000),
			(5, 1, '/r/3', 'PureWorkRemoteA', 1, 1700000000000),
			(6, 1, '/r/4', 'PureWorkRemoteB', 1, 1700000000000)`)
		exec(`INSERT INTO work (id, user_id, revision) VALUES
			(1, ?, 1),
			(2, ?, 1),
			(3, ?, 1)`, u1.ID, u1.ID, u2.ID)
		exec(`INSERT INTO work_member (user_id, work_id, manga_id, is_primary) VALUES
			(?, 1, 2, 1), (?, 1, 3, 0),
			(?, 2, 5, 1), (?, 2, 6, 0),
			(?, 3, 6, 1), (?, 3, 4, 0)`, u1.ID, u1.ID, u1.ID, u1.ID, u2.ID, u2.ID)
		exec(`INSERT INTO track (user_id, manga_id, tracker, remote_id, title, url, status, last_chapter_read, score) VALUES
			(?, 1, 1, 101, 'T1', 'https://example.invalid/101', 1, 1, 7),
			(?, 2, 1, 102, 'T2', 'https://example.invalid/102', 1, 2, 8),
			(?, 3, 1, 103, 'T3', 'https://example.invalid/103', 1, 3, 9),
			(?, 4, 1, 104, 'T4', 'https://example.invalid/104', 1, 4, 6),
			(?, 5, 1, 105, 'T5', 'https://example.invalid/105', 1, 5, 8),
			(?, 6, 1, 106, 'T6', 'https://example.invalid/106', 1, 6, 8),
			(?, 1, 1, 201, 'U2T1', 'https://example.invalid/201', 1, 1, 7),
			(?, 6, 1, 206, 'U2T6', 'https://example.invalid/206', 1, 6, 8)`,
			u1.ID, u1.ID, u1.ID, u1.ID, u1.ID, u1.ID, u2.ID, u2.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	mangaIDs := func(tracks []model.Track) []model.MangaID {
		out := make([]model.MangaID, len(tracks))
		for i, tr := range tracks {
			out[i] = tr.MangaID
		}
		return out
	}

	// excludeSource == 0 returns all tracks of u1 (and none of u2).
	all, err := db.TracksExcludingSource(ctx, u1.ID, 0)
	if err != nil {
		t.Fatalf("TracksExcludingSource(u1, 0): %v", err)
	}
	if got, want := mangaIDs(all), []model.MangaID{1, 2, 3, 4, 5, 6}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TracksExcludingSource(u1, 0) mangaIDs = %v, want %v", got, want)
	}

	// excludeSource == 2 excludes local manga (3, 4) and u1's mixed-work remote member (2),
	// while keeping standalone remote (1) and u1's pure-remote work members (5, 6)
	// even though u2 has manga 6 in a mixed work with local manga 4.
	filtered, err := db.TracksExcludingSource(ctx, u1.ID, 2)
	if err != nil {
		t.Fatalf("TracksExcludingSource(u1, 2): %v", err)
	}
	if got, want := mangaIDs(filtered), []model.MangaID{1, 5, 6}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TracksExcludingSource(u1, 2) mangaIDs = %v, want %v", got, want)
	}

	// Parameter binding order with explicit manga filter under excludeSource != 0.
	subset, err := db.TracksExcludingSource(ctx, u1.ID, 2, 1, 2, 3, 5)
	if err != nil {
		t.Fatalf("TracksExcludingSource(u1, 2, 1,2,3,5): %v", err)
	}
	if got, want := mangaIDs(subset), []model.MangaID{1, 5}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TracksExcludingSource(u1, 2, 1,2,3,5) mangaIDs = %v, want %v", got, want)
	}

	// Explicit manga filter with excludeSource == 0 keeps mixed and local IDs.
	unfilteredSubset, err := db.TracksExcludingSource(ctx, u1.ID, 0, 2, 3)
	if err != nil {
		t.Fatalf("TracksExcludingSource(u1, 0, 2,3): %v", err)
	}
	if got, want := mangaIDs(unfilteredSubset), []model.MangaID{2, 3}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TracksExcludingSource(u1, 0, 2,3) mangaIDs = %v, want %v", got, want)
	}

	// u2 has manga 6 in a mixed work with local manga 4, so u2 excludes manga 6 while keeping manga 1.
	u2Filtered, err := db.TracksExcludingSource(ctx, u2.ID, 2)
	if err != nil {
		t.Fatalf("TracksExcludingSource(u2, 2): %v", err)
	}
	if got, want := mangaIDs(u2Filtered), []model.MangaID{1}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TracksExcludingSource(u2, 2) mangaIDs = %v, want %v", got, want)
	}
}
