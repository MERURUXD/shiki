package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// Imported data never overwrites what Shiki already knows about shared
// manga and chapters: a backup only fills empty fields and adds missing
// rows. Personal state is merged so nothing read is ever lost: read and
// bookmark are OR-ed, page and last-read time take the maximum.

// ForeignSourceKey is the key of a source known only by its Mihon id.
func ForeignSourceKey(mihonID int64) string { return "mihon:" + strconv.FormatInt(mihonID, 10) }

// ResolveMihonSource returns the source answering to a Mihon id, creating a
// foreign source named name when none does.
func (db *DB) ResolveMihonSource(ctx context.Context, mihonID int64, name string) (model.SourceID, error) {
	var id model.SourceID
	err := db.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT source_id FROM source_alias WHERE mihon_id = ?`, mihonID).Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if name == "" {
			name = "Mihon " + strconv.FormatInt(mihonID, 10)
		}
		if err := tx.QueryRowContext(ctx, `INSERT INTO source (key, kind, name) VALUES (?, 'foreign', ?)
			ON CONFLICT (key) DO UPDATE SET key = key RETURNING id`, ForeignSourceKey(mihonID), name).Scan(&id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO source_alias (mihon_id, source_id) VALUES (?, ?)`, mihonID, id)
		return err
	})
	return id, err
}

// MihonSourceServed reports whether an installed plugin serves the source
// answering to a Mihon id.
func (db *DB) MihonSourceServed(ctx context.Context, mihonID int64) (bool, error) {
	var served bool
	err := db.r.QueryRowContext(ctx, `SELECT s.plugin_id IS NOT NULL FROM source_alias a JOIN source s ON s.id = a.source_id
		WHERE a.mihon_id = ?`, mihonID).Scan(&served)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return served, err
}

type ImportCategory struct {
	Name    string
	Flags   int64
	Meta    map[string]string
	Residue []byte
}

// ImportCategories creates the user's missing categories in the given
// order, matched by name, and returns every category's id by name.
func (db *DB) ImportCategories(ctx context.Context, uid model.UserID, cats []ImportCategory) (map[string]model.CategoryID, error) {
	ids := map[string]model.CategoryID{}
	err := db.tx(ctx, func(tx *sql.Tx) error {
		for _, c := range cats {
			if c.Name == "" {
				continue
			}
			var id model.CategoryID
			err := tx.QueryRowContext(ctx, `INSERT INTO category (user_id, name, sort, flags, residue)
				VALUES (?1, ?2, (SELECT coalesce(max(sort), -1) + 1 FROM category WHERE user_id = ?1), ?3, ?4)
				ON CONFLICT (user_id, name) DO UPDATE SET residue = coalesce(excluded.residue, residue)
				RETURNING id`, uid, c.Name, c.Flags, nilIfEmpty(c.Residue)).Scan(&id)
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
			}
			if err != nil {
				return err
			}
			ids[c.Name] = id
			if err := setMetaTx(ctx, tx, uid, model.MetaCategory, int64(id), c.Meta); err != nil {
				return err
			}
		}
		return nil
	})
	return ids, err
}

type ImportManga struct {
	Info       model.MangaInfo
	InLibrary  bool
	AddedAt    time.Time
	Categories []model.CategoryID
	Chapters   []ImportChapter
	Tracks     []ImportTrack
	Meta       map[string]string
	Residue    []byte
}

// ImportTrack is a track record from a backup, with the entry it was read
// from. A record the user already has for the manga on the tracker wins,
// as in Mihon's restore: only a higher last chapter read is taken from the
// backup.
type ImportTrack struct {
	model.Track
	Backup []byte
}

type ImportChapter struct {
	Info         model.ChapterInfo
	FetchedAt    time.Time
	Read         bool
	Bookmarked   bool
	LastPage     int
	LastReadAt   time.Time
	ReadDuration time.Duration
	Meta         map[string]string
	Residue      []byte
}

func (c ImportChapter) hasState() bool {
	return c.Read || c.Bookmarked || c.LastPage > 0 || !c.LastReadAt.IsZero() || len(c.Residue) > 0
}

// ImportManga merges one imported manga for the user in a single
// transaction. Running it again with the same input changes nothing.
func (db *DB) ImportManga(ctx context.Context, uid model.UserID, src model.SourceID, m ImportManga) (model.MangaID, error) {
	if m.Info.URL == "" {
		return 0, fmt.Errorf("%w: manga URL is required", model.ErrInvalid)
	}
	genres, err := json.Marshal(nonNil(m.Info.Genres))
	if err != nil {
		return 0, err
	}
	stamp := now()
	var mid model.MangaID
	err = db.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `INSERT INTO manga
			(id, source_id, url, title, author, artist, description, genres, status, thumbnail_url, initialized, created_at)
			VALUES (`+nextMangaID+`, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (source_id, url) DO UPDATE SET
				title = iif(title = '', excluded.title, title),
				author = iif(author = '', excluded.author, author),
				artist = iif(artist = '', excluded.artist, artist),
				description = iif(description = '', excluded.description, description),
				genres = iif(genres = '[]', excluded.genres, genres),
				status = iif(status = 0, excluded.status, status),
				thumbnail_url = iif(thumbnail_url = '', excluded.thumbnail_url, thumbnail_url)
			RETURNING id`,
			src, m.Info.URL, m.Info.Title, m.Info.Author, m.Info.Artist, m.Info.Description, string(genres),
			m.Info.Status, m.Info.ThumbnailURL, m.Info.Initialized, stamp).Scan(&mid)
		if isForeignKeyViolation(err) {
			return fmt.Errorf("%w: source %d", model.ErrNotFound, src)
		}
		if err != nil {
			return err
		}

		if m.InLibrary {
			added := stamp
			if !m.AddedAt.IsZero() {
				added = m.AddedAt.UnixMilli()
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?, ?, ?)
				ON CONFLICT DO UPDATE SET added_at = min(added_at, excluded.added_at)`, uid, mid, added); err != nil {
				return err
			}
			for _, c := range m.Categories {
				_, err := tx.ExecContext(ctx, `INSERT INTO category_manga (user_id, category_id, manga_id) VALUES (?, ?, ?)
					ON CONFLICT DO NOTHING`, uid, c, mid)
				if isForeignKeyViolation(err) {
					return fmt.Errorf("%w: category %d", model.ErrNotFound, c)
				}
				if err != nil {
					return err
				}
			}
		}

		st, err := prepareChapterImport(ctx, tx)
		if err != nil {
			return err
		}
		defer st.close()
		for _, c := range m.Chapters {
			if err := st.importChapter(ctx, uid, mid, c, stamp); err != nil {
				return fmt.Errorf("chapter %q: %w", c.Info.URL, err)
			}
		}
		for _, t := range m.Tracks {
			if err := importTrack(ctx, tx, uid, mid, t); err != nil {
				return fmt.Errorf("track on %d: %w", t.Tracker, err)
			}
		}
		if err := setMetaTx(ctx, tx, uid, model.MetaManga, int64(mid), m.Meta); err != nil {
			return err
		}
		if len(m.Residue) > 0 {
			_, err := tx.ExecContext(ctx, `INSERT INTO manga_residue (user_id, manga_id, data) VALUES (?, ?, ?)
				ON CONFLICT DO UPDATE SET data = excluded.data`, uid, mid, m.Residue)
			return err
		}
		return nil
	})
	return mid, err
}

// importTrack adds the record, or merges it into the user's existing one.
// An existing record bound to the same entry that has no backup entry yet
// takes this one, so its unknown fields reach the next export.
func importTrack(ctx context.Context, tx *sql.Tx, uid model.UserID, mid model.MangaID, t ImportTrack) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO track (user_id, manga_id, tracker, remote_id, library_id, title, url,
			status, last_chapter_read, total_chapters, score, started_at, finished_at, private, backup)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, manga_id, tracker) DO UPDATE SET
			last_chapter_read = max(last_chapter_read, excluded.last_chapter_read),
			backup = iif(backup IS NULL AND remote_id = excluded.remote_id, excluded.backup, backup)`,
		uid, mid, t.Tracker, t.RemoteID, t.LibraryID, t.Title, t.URL, t.Status, t.LastChapterRead,
		t.TotalChapters, t.Score, nullMillis(t.StartedAt), nullMillis(t.FinishedAt), t.Private, nilIfEmpty(t.Backup))
	return err
}

// chapterImport holds the per-chapter statements, prepared once per manga:
// re-parsing them for every chapter dominated import time.
type chapterImport struct {
	chapter, state, event, meta *sql.Stmt
}

func prepareChapterImport(ctx context.Context, tx *sql.Tx) (*chapterImport, error) {
	var st chapterImport
	for _, p := range []struct {
		dst **sql.Stmt
		q   string
	}{
		{&st.chapter, `INSERT INTO chapter
			(id, manga_id, url, name, scanlator, number, source_order, uploaded_at, fetched_at)
			VALUES (` + nextChapterID + `, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (manga_id, url) DO UPDATE SET name = iif(name = '', excluded.name, name)
			RETURNING id`},
		{&st.state, `INSERT INTO chapter_state
			(user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at, residue)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (user_id, chapter_id) DO UPDATE SET
				read = read OR excluded.read,
				bookmarked = bookmarked OR excluded.bookmarked,
				last_page = max(last_page, excluded.last_page),
				last_read_at = nullif(max(coalesce(last_read_at, 0), coalesce(excluded.last_read_at, 0)), 0),
				residue = coalesce(excluded.residue, residue),
				updated_at = excluded.updated_at
			WHERE (read, bookmarked, last_page, last_read_at, residue) IS NOT
				(read OR excluded.read,
				 bookmarked OR excluded.bookmarked,
				 max(last_page, excluded.last_page),
				 nullif(max(coalesce(last_read_at, 0), coalesce(excluded.last_read_at, 0)), 0),
				 coalesce(excluded.residue, residue))`},
		{&st.event, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported)
			VALUES (?, ?, ?, ?, 1) ON CONFLICT DO NOTHING`},
		{&st.meta, upsertMetaSQL},
	} {
		var err error
		if *p.dst, err = tx.PrepareContext(ctx, p.q); err != nil {
			st.close()
			return nil, err
		}
	}
	return &st, nil
}

func (st *chapterImport) close() {
	for _, s := range []*sql.Stmt{st.chapter, st.state, st.event, st.meta} {
		if s != nil {
			s.Close()
		}
	}
}

func (st *chapterImport) importChapter(ctx context.Context, uid model.UserID, mid model.MangaID, c ImportChapter, stamp int64) error {
	if c.Info.URL == "" {
		return fmt.Errorf("%w: chapter URL is required", model.ErrInvalid)
	}
	fetched := stamp
	if !c.FetchedAt.IsZero() {
		fetched = c.FetchedAt.UnixMilli()
	}
	var cid model.ChapterID
	err := st.chapter.QueryRowContext(ctx, mid, c.Info.URL, c.Info.Name, c.Info.Scanlator, c.Info.Number,
		c.Info.SourceOrder, nullMillis(c.Info.UploadedAt), fetched).Scan(&cid)
	if err != nil {
		return err
	}
	if c.hasState() {
		if _, err := st.state.ExecContext(ctx, uid, cid, c.Read, c.Bookmarked, max(c.LastPage, 0),
			nullMillis(c.LastReadAt), stamp, nilIfEmpty(c.Residue)); err != nil {
			return err
		}
	}
	if !c.LastReadAt.IsZero() {
		if _, err := st.event.ExecContext(ctx, uid, cid, c.LastReadAt.UnixMilli(), c.ReadDuration.Milliseconds()); err != nil {
			return err
		}
	}
	for k, v := range c.Meta {
		if k == "" {
			continue
		}
		if _, err := st.meta.ExecContext(ctx, uid, model.MetaChapter, int64(cid), k, v); err != nil {
			return err
		}
	}
	return nil
}

// SetBackupResidue stores the backup-level fields of the user's latest
// import, replacing earlier ones. Global meta goes to SetMeta instead.
func (db *DB) SetBackupResidue(ctx context.Context, uid model.UserID, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	_, err := db.w.ExecContext(ctx, `INSERT INTO backup_residue (user_id, data, imported_at) VALUES (?, ?, ?)
		ON CONFLICT DO UPDATE SET data = excluded.data, imported_at = excluded.imported_at`, uid, data, now())
	return err
}

func setMetaTx(ctx context.Context, tx *sql.Tx, uid model.UserID, scope model.MetaScope, target int64, kv map[string]string) error {
	for k, v := range kv {
		if k == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, upsertMetaSQL, uid, scope, target, k, v); err != nil {
			return err
		}
	}
	return nil
}

const upsertMetaSQL = `INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, ?, ?, ?, ?)
	ON CONFLICT DO UPDATE SET value = excluded.value`

func nilIfEmpty(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}
