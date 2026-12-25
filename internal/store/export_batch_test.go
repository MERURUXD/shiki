package store

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// TestExportMatchesPerMangaReads: reading each table once for the whole
// library exports the same data, in the same order, as reading every manga
// on its own did, over libraries mixing every kind of exported row.
func TestExportMatchesPerMangaReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for seed := range uint64(4) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			db := openTest(t)
			users := exportFixture(t, db, seed)
			for _, uid := range users {
				want, err := db.exportUserPerManga(ctx, uid)
				if err != nil {
					t.Fatal(err)
				}
				got, err := db.ExportUser(ctx, uid)
				if err != nil {
					t.Fatal(err)
				}
				if seed == 0 && uid == users[0] && len(want.Manga) < 30 {
					t.Fatalf("fixture exports only %d manga", len(want.Manga))
				}
				if !reflect.DeepEqual(got, want) {
					for i := range min(len(got.Manga), len(want.Manga)) {
						if !reflect.DeepEqual(got.Manga[i], want.Manga[i]) {
							t.Fatalf("user %d manga %d:\n got %+v\nwant %+v", uid, i, got.Manga[i], want.Manga[i])
						}
					}
					t.Fatalf("user %d: export differs: %d manga, want %d", uid, len(got.Manga), len(want.Manga))
				}
			}
		})
	}
}

// exportFixture fills db with users whose libraries, reading state,
// history, categories, meta, tracks, works and imported residue vary with
// seed, over sources with and without Mihon ids, and returns the users.
func exportFixture(t *testing.T, db *DB, seed uint64) []model.UserID {
	t.Helper()
	ctx := context.Background()
	r := rand.New(rand.NewPCG(seed, 7))
	maybe := func(p float64) bool { return r.Float64() < p }
	blob := func() []byte {
		switch r.IntN(3) {
		case 0:
			return nil
		case 1:
			return []byte{}
		}
		return []byte{0x50, byte(r.IntN(256))}
	}
	nullTime := func(p float64) any {
		if maybe(p) {
			return nil
		}
		return 1_700_000_000_000 + r.Int64N(1_000_000_000)
	}
	var users []model.UserID
	for _, name := range []string{"alice", "bob", "carol"} {
		u, err := db.CreateUser(ctx, name, model.RoleUser, "")
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, u.ID)
	}
	if err := db.tx(ctx, func(tx *sql.Tx) error {
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		// Sources: one Mihon id, two ids and a chapter URL rule, none, and an
		// adult source.
		exec(`INSERT INTO source (id, key, kind, name, lang) VALUES (1, 'one', 'plugin', 'One', 'zh'), (2, 'two', 'plugin', 'Two', 'en'),
			(3, 'none', 'foreign', 'None', ''), (4, 'adult', 'plugin', 'Adult', 'ja')`)
		exec(`UPDATE source SET nsfw = 1, content_rating = 'adult' WHERE id = 4`)
		exec(`INSERT INTO source_alias (mihon_id, source_id, chapter_url_rule) VALUES (100, 1, ''), (205, 2, ''), (201, 2, ''),
			(199, 2, 'rule'), (400, 4, ''), (0, 3, 'rule')`)

		var chapters []model.ChapterID
		chaptersOf := map[model.MangaID][]model.ChapterID{}
		const manga = 60
		for i := 1; i <= manga; i++ {
			exec(`INSERT INTO manga (id, source_id, url, title, author, description, genres, status, thumbnail_url, web_url,
				initialized, created_at, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				i*3, 1+r.IntN(4), "/m/"+strconv.Itoa(i), "Manga "+strconv.Itoa(i), "A"+strconv.Itoa(r.IntN(5)), "d",
				[]string{`[]`, `["a"]`, `["热血","b"]`}[r.IntN(3)], r.IntN(4), "t", "w", r.IntN(2), 1_600_000_000_000+i, nullTime(0.3))
			for j := range r.IntN(12) {
				id := model.ChapterID(1000*i + j*7 + r.IntN(5))
				exec(`INSERT INTO chapter (id, manga_id, url, name, scanlator, number, source_order, uploaded_at, fetched_at,
					missing_since, page_count) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					id, i*3, "/c/"+strconv.Itoa(int(id)), "C"+strconv.Itoa(j), "s", float64(j)/2, r.IntN(4),
					nullTime(0.3), 1_650_000_000_000+int64(j), nullTime(0.8), []any{nil, 20}[r.IntN(2)])
				chapters = append(chapters, id)
				chaptersOf[model.MangaID(i*3)] = append(chaptersOf[model.MangaID(i*3)], id)
				if maybe(0.2) {
					exec(`INSERT INTO download (chapter_id, state, position, queued_at) VALUES (?, ?, ?, 0)`,
						id, []string{"done", "queued", "failed"}[r.IntN(3)], id)
				}
			}
		}

		for n, uid := range users[:2] {
			cats := []int64{}
			for c := range 4 {
				var id int64
				// Two categories share a sort position.
				if err := tx.QueryRowContext(ctx, `INSERT INTO category (user_id, name, sort, flags, residue)
					VALUES (?, ?, ?, ?, ?) RETURNING id`, uid, "cat"+strconv.Itoa(c), min(c, 2)*(n+1), c, blob()).Scan(&id); err != nil {
					t.Fatal(err)
				}
				cats = append(cats, id)
				if maybe(0.5) {
					exec(`INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'category', ?, 'k', 'v')`, uid, id)
				}
			}
			exec(`INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'global', 0, 'g', ?)`, uid, strconv.Itoa(n))
			exec(`INSERT INTO backup_residue (user_id, data, imported_at) VALUES (?, ?, 1)`, uid, []byte{0x52, byte(n)})
			exec(`INSERT INTO mihon_source_residue (user_id, mihon_id, name, data) VALUES (?, 100, 'One', ?), (?, 999, 'Gone', ?)`,
				uid, []byte{1}, uid, []byte{2})
			for i := 1; i <= manga; i++ {
				mid := model.MangaID(i * 3)
				inLibrary := maybe(0.6)
				if inLibrary {
					exec(`INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)`, uid, mid, 1_690_000_000_000+i)
					for _, c := range cats {
						if maybe(0.4) {
							exec(`INSERT INTO category_manga (user_id, category_id, manga_id) VALUES (?, ?, ?)`, uid, c, mid)
						}
					}
				}
				// Manga outside the library come along through any one kind of
				// per-user row.
				switch {
				case maybe(0.15):
					exec(`INSERT INTO manga_residue (user_id, manga_id, data) VALUES (?, ?, ?)`, uid, mid, []byte{0x60, byte(i)})
				case maybe(0.1):
					exec(`INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'manga', ?, 'mk', ?)`, uid, mid, "x")
				case maybe(0.1):
					exec(`INSERT INTO mihon_orphan_history (user_id, manga_id, url, data) VALUES (?, ?, '/gone', ?), (?, ?, ?, ?)`,
						uid, mid, []byte{0x08, 1}, uid, mid, "/c/"+strconv.Itoa(int(1000*i)), []byte{0x08, 2})
				}
				for tracker := range r.IntN(3) {
					exec(`INSERT INTO track (user_id, manga_id, tracker, remote_id, title, url, status, last_chapter_read, score,
						started_at, finished_at, private, backup) VALUES (?, ?, ?, ?, 't', 'u', 1, 2.5, 7, ?, ?, ?, ?)`,
						uid, mid, 2-tracker*2+5, i, nullTime(0.5), nullTime(0.5), r.IntN(2), blob())
				}
				for k, c := range chaptersOf[mid] {
					if maybe(0.05) {
						exec(`INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'chapter', ?, 'ck', ?)`, uid, c, "y")
					}
					if maybe(0.5) {
						continue
					}
					if maybe(0.85) {
						exec(`INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at,
							residue, history_residue) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
							uid, c, r.IntN(2), r.IntN(2), r.IntN(30), nullTime(0.4), 1_700_000_000_000+k, blob(), blob())
					}
					// Read events, local and imported, sometimes newer than the
					// state's read time and sometimes on chapters without state.
					at := int64(1_700_000_000_000)
					for e := range r.IntN(4) {
						at += r.Int64N(2_000_000_000)
						exec(`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES (?, ?, ?, ?, ?)`,
							uid, c, at, r.IntN(100_000), b2i(e == 0 && maybe(0.5)))
					}
				}
			}
			// A work groups two manga, with a legacy mark on one of them.
			var work int64
			if err := tx.QueryRowContext(ctx, `INSERT INTO work (user_id, revision) VALUES (?, 1) RETURNING id`, uid).Scan(&work); err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO work_member (user_id, work_id, manga_id, is_primary) VALUES (?, ?, 3, 1), (?, ?, 6, 0)`, uid, work, uid, work)
			exec(`INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, 'global', 0, ?, '1')`,
				uid, WorkMarkPrefix+strconv.FormatInt(work, 10))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return users
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// exportUserPerManga is the export as it read every manga on its own: the
// reference the batched reads are checked against.
func (db *DB) exportUserPerManga(ctx context.Context, uid model.UserID) (*UserExport, error) {
	tx, err := db.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	out := &UserExport{}
	meta, err := userMeta(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	out.GlobalMeta = meta[metaTarget{model.MetaGlobal, 0}]
	if err := excludeGroupedLegacyMarks(ctx, tx, uid, out.GlobalMeta); err != nil {
		return nil, err
	}

	err = tx.QueryRowContext(ctx, `SELECT data FROM backup_residue WHERE user_id = ?`, uid).Scan(&out.BackupResidue)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if out.SourceResidue, err = exportMihonSourceResidue(ctx, tx, uid); err != nil {
		return nil, err
	}
	orphanHistory, err := exportMihonOrphanHistory(ctx, tx, uid)
	if err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(ctx, `SELECT id, name, sort, flags, residue, preset_key FROM category WHERE user_id = ? ORDER BY sort, id`, uid)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c ExportCategory
		if err := rows.Scan(&c.ID, &c.Name, &c.Sort, &c.Flags, &c.Residue, &c.Preset); err != nil {
			rows.Close()
			return nil, err
		}
		c.Meta = meta[metaTarget{model.MetaCategory, int64(c.ID)}]
		if c.Preset != "" {
			if c.Meta == nil {
				c.Meta = map[string]string{}
			}
			c.Meta[presetCategoryKey] = c.Preset
		}
		out.Categories = append(out.Categories, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	ids, err := exportedMangaIDsPerManga(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		m, err := exportMangaPerManga(ctx, tx, uid, id, meta)
		if err != nil {
			return nil, err
		}
		m.OrphanHistory = orphanHistory[id]
		out.Manga = append(out.Manga, m)
	}
	return out, nil
}

func exportedMangaIDsPerManga(ctx context.Context, q querier, uid model.UserID) ([]model.MangaID, error) {
	rows, err := q.QueryContext(ctx, exportedMangaQuery+` ORDER BY 1`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []model.MangaID
	for rows.Next() {
		var id model.MangaID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func exportMangaPerManga(ctx context.Context, tx *sql.Tx, uid model.UserID, id model.MangaID, meta map[metaTarget]map[string]string) (ExportManga, error) {
	var m ExportManga
	var err error
	if m.Manga, err = getManga(ctx, tx, id); err != nil {
		return m, err
	}
	var mihon sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT s.name, (SELECT min(mihon_id) FROM source_alias WHERE source_id = s.id AND chapter_url_rule = '')
		FROM source s WHERE s.id = ?`, m.SourceID).Scan(&m.SourceName, &mihon); err != nil {
		return m, err
	}
	m.MihonSource, m.HasMihonSource = mihon.Int64, mihon.Valid

	var added sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT added_at FROM library_entry WHERE user_id = ? AND manga_id = ?`, uid, id).Scan(&added)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return m, err
	}
	m.InLibrary, m.AddedAt = added.Valid, fromNullMillis(added)

	rows, err := tx.QueryContext(ctx, `SELECT cm.category_id FROM category_manga cm JOIN category c ON c.id = cm.category_id
		WHERE cm.user_id = ? AND cm.manga_id = ? ORDER BY c.sort`, uid, id)
	if err != nil {
		return m, err
	}
	for rows.Next() {
		var c model.CategoryID
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return m, err
		}
		m.Categories = append(m.Categories, c)
	}
	rows.Close()

	err = tx.QueryRowContext(ctx, `SELECT data FROM manga_residue WHERE user_id = ? AND manga_id = ?`, uid, id).Scan(&m.Residue)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return m, err
	}
	m.Meta = meta[metaTarget{model.MetaManga, int64(id)}]
	if m.Tracks, err = exportTracksPerManga(ctx, tx, uid, id); err != nil {
		return m, err
	}

	chapters, err := listChapters(ctx, tx, id, true)
	if err != nil {
		return m, err
	}
	states, err := exportStatesPerManga(ctx, tx, uid, id)
	if err != nil {
		return m, err
	}
	for _, c := range chapters {
		ec := ExportChapter{Chapter: c, Meta: meta[metaTarget{model.MetaChapter, int64(c.ID)}]}
		if s, ok := states[c.ID]; ok {
			ec.State, ec.HasState, ec.ReadDuration, ec.Residue = s.ChapterState, true, s.duration, s.residue
			ec.HistoryResidue = s.historyResidue
		}
		m.Chapters = append(m.Chapters, ec)
	}
	return m, nil
}

func exportTracksPerManga(ctx context.Context, q querier, uid model.UserID, manga model.MangaID) ([]ExportTrack, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+trackColumns+`, backup FROM track
		WHERE user_id = ? AND manga_id = ? ORDER BY tracker`, uid, manga)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExportTrack
	for rows.Next() {
		var t ExportTrack
		var started, finished sql.NullInt64
		if err := rows.Scan(&t.ID, &t.UserID, &t.MangaID, &t.Tracker, &t.RemoteID, &t.LibraryID, &t.Title, &t.URL, &t.Status,
			&t.LastChapterRead, &t.TotalChapters, &t.Score, &started, &finished, &t.Private, &t.Backup); err != nil {
			return nil, err
		}
		t.StartedAt, t.FinishedAt = fromNullMillis(started), fromNullMillis(finished)
		out = append(out, t)
	}
	return out, rows.Err()
}

type exportStatePerManga struct {
	model.ChapterState
	duration       time.Duration
	residue        []byte
	historyResidue []byte
}

func exportStatesPerManga(ctx context.Context, q querier, uid model.UserID, manga model.MangaID) (map[model.ChapterID]exportStatePerManga, error) {
	rows, err := q.QueryContext(ctx, `SELECT s.chapter_id, s.read, s.bookmarked, s.last_page,
			CASE WHEN s.last_read_at IS NOT NULL THEN
				nullif(max(s.last_read_at, coalesce((SELECT max(read_at) FROM read_event e
					WHERE e.user_id = s.user_id AND e.chapter_id = s.chapter_id), 0)), 0)
			END,
			s.updated_at, s.residue, s.history_residue,
			CASE WHEN s.last_read_at IS NOT NULL THEN
				(SELECT coalesce(sum(duration_ms), 0) FROM counted_read_event e WHERE e.user_id = s.user_id AND e.chapter_id = s.chapter_id)
			ELSE 0 END
		FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id
		WHERE s.user_id = ? AND c.manga_id = ?`, uid, manga)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.ChapterID]exportStatePerManga{}
	for rows.Next() {
		var s exportStatePerManga
		var readAt sql.NullInt64
		var updated, dur int64
		if err := rows.Scan(&s.ChapterID, &s.Read, &s.Bookmarked, &s.LastPage, &readAt, &updated, &s.residue, &s.historyResidue, &dur); err != nil {
			return nil, err
		}
		s.LastReadAt, s.UpdatedAt, s.duration = fromNullMillis(readAt), fromMillis(updated), time.Duration(dur)*time.Millisecond
		out[s.ChapterID] = s
	}
	return out, rows.Err()
}

func TestUserReadEventsAggregation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTest(t)
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.w.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO source (id, key, kind, name) VALUES (1, 'one', 'plugin', 'One')`)
	exec(`INSERT INTO source_alias (mihon_id, source_id, chapter_url_rule) VALUES (100, 1, '')`)
	exec(`INSERT INTO manga (id, source_id, url, title, created_at) VALUES (10, 1, '/m/10', 'M10', 1000)`)
	exec(`INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, 10, 1000)`, u.ID)

	// Chapters with tied source_order to exercise (source_order, id) sorting,
	// plus varied reading event combinations.
	for _, ch := range []struct {
		id    model.ChapterID
		order int
	}{
		{101, 2}, // local before, at exact same timestamp, and after imported
		{102, 1}, // imported duration smaller than local sum before it
		{103, 1}, // zero-duration read event
		{104, 0}, // chapter_state with no read_event
		{105, 0}, // read_event with no chapter_state
		{106, 2}, // chapter_state with NULL last_read_at and read_event present
	} {
		exec(`INSERT INTO chapter (id, manga_id, url, name, number, source_order, fetched_at)
			VALUES (?, 10, ?, ?, ?, ?, 1000)`, ch.id, "/c/"+strconv.Itoa(int(ch.id)), "C", float64(ch.id), ch.order)
	}

	exec(`INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at) VALUES
		(?1, 101, 1, 0, 10, 1500, 2000),
		(?1, 102, 1, 0, 10, 5000, 2000),
		(?1, 103, 1, 0, 10, 1000, 2000),
		(?1, 104, 1, 0, 10, 3000, 2000),
		(?1, 106, 0, 1, 0, NULL, 2000)`, u.ID)

	exec(`INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported) VALUES
		(?1, 101, 1000, 200, 0),
		(?1, 101, 2000, 300, 0),
		(?1, 101, 2000, 800, 1),
		(?1, 101, 3000, 400, 0),
		(?1, 102, 1000, 600, 0),
		(?1, 102, 2000, 400, 1),
		(?1, 102, 3000, 100, 0),
		(?1, 103, 2500, 0, 0),
		(?1, 105, 4000, 900, 0),
		(?1, 106, 4500, 250, 0)`, u.ID)

	got, err := db.ExportUser(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	want, err := db.exportUserPerManga(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExportUser mismatch:\n got %+v\nwant %+v", got, want)
	}

	chs := got.Manga[0].Chapters
	wantOrder := []model.ChapterID{104, 105, 102, 103, 101, 106}
	for i, id := range wantOrder {
		if chs[i].ID != id {
			t.Fatalf("chapter[%d].ID = %d, want %d", i, chs[i].ID, id)
		}
	}
	byID := map[model.ChapterID]ExportChapter{}
	for _, c := range chs {
		byID[c.ID] = c
	}
	if got := byID[101].ReadDuration; got != 1200*time.Millisecond {
		t.Errorf("ch 101 ReadDuration = %v, want 1.2s", got)
	}
	if got := byID[101].State.LastReadAt; !got.Equal(fromMillis(3000)) {
		t.Errorf("ch 101 LastReadAt = %v, want %v", got, fromMillis(3000))
	}
	if got := byID[102].ReadDuration; got != 700*time.Millisecond {
		t.Errorf("ch 102 ReadDuration = %v, want 700ms", got)
	}
	if got := byID[102].State.LastReadAt; !got.Equal(fromMillis(5000)) {
		t.Errorf("ch 102 LastReadAt = %v, want %v", got, fromMillis(5000))
	}
	if got := byID[103].ReadDuration; got != 0 {
		t.Errorf("ch 103 ReadDuration = %v, want 0", got)
	}
	if got := byID[104].ReadDuration; got != 0 {
		t.Errorf("ch 104 ReadDuration = %v, want 0", got)
	}
	if byID[105].HasState || byID[105].ReadDuration != 0 {
		t.Errorf("ch 105 should have no state or duration: %+v", byID[105])
	}
	if got := byID[106].ReadDuration; got != 0 {
		t.Errorf("ch 106 ReadDuration = %v, want 0", got)
	}
	if got := byID[106].State.LastReadAt; !got.IsZero() {
		t.Errorf("ch 106 LastReadAt = %v, want zero", got)
	}
}
