package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// Imported data never overwrites what Shiki already knows about shared
// manga and chapters: a backup only fills empty fields and adds missing
// rows. Personal state is merged so nothing read is ever lost: read and
// bookmark are OR-ed, page and last-read time take the maximum. Values with
// no such merge, which are the user's meta and the join times of favorites
// and later, stay as the user has them unless the import prefers the backup.

// ForeignSourceKey is the key of a source known only by its Mihon id.
func ForeignSourceKey(mihonID int64) string { return "mihon:" + strconv.FormatInt(mihonID, 10) }

// ResolveMihonSource returns the source answering to a Mihon id, creating a
// foreign source named name when none does.
func (db *DB) ResolveMihonSource(ctx context.Context, mihonID int64, name string) (model.SourceID, error) {
	var id model.SourceID
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = resolveMihonSource(ctx, tx, mihonID, name)
		return err
	})
	return id, err
}

func resolveMihonSource(ctx context.Context, tx *sql.Tx, mihonID int64, name string) (model.SourceID, error) {
	var id model.SourceID
	err := tx.QueryRowContext(ctx, `SELECT source_id FROM source_alias WHERE mihon_id = ?`, mihonID).Scan(&id)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	if name == "" {
		name = "Mihon " + strconv.FormatInt(mihonID, 10)
	}
	if err := tx.QueryRowContext(ctx, `INSERT INTO source (key, kind, name) VALUES (?, 'foreign', ?)
		ON CONFLICT (key) DO UPDATE SET key = key RETURNING id`, ForeignSourceKey(mihonID), name).Scan(&id); err != nil {
		return id, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO source_alias (mihon_id, source_id) VALUES (?, ?)`, mihonID, id)
	return id, err
}

// MihonManga names a manga the way Mihon-family servers do: by the Mihon id
// its source answers to and its URL on that source.
type MihonManga struct {
	Source       int64
	SourceName   string // names the foreign source made for an unknown id
	URL          string
	Title        string
	ThumbnailURL string
}

// ResolveMihonManga returns the manga each ref names, in order, adding what
// Shiki lacks as an import would: an unknown Mihon id gets a foreign source,
// and a known manga only has an empty title or thumbnail filled.
func (db *DB) ResolveMihonManga(ctx context.Context, refs []MihonManga) ([]model.MangaID, error) {
	for _, r := range refs {
		if r.URL == "" {
			return nil, fmt.Errorf("%w: manga URL is required", model.ErrInvalid)
		}
	}
	ids := make([]model.MangaID, len(refs))
	if len(refs) == 0 {
		return ids, nil
	}
	stamp := now()
	err := db.tx(ctx, func(tx *sql.Tx) error {
		st, err := tx.PrepareContext(ctx, `INSERT INTO manga (id, source_id, url, title, thumbnail_url, created_at)
			VALUES (`+nextMangaID+`, ?, ?, ?, ?, ?)
			ON CONFLICT (source_id, url) DO UPDATE SET
				title = iif(title = '', excluded.title, title),
				thumbnail_url = iif(thumbnail_url = '', excluded.thumbnail_url, thumbnail_url)
			RETURNING id`)
		if err != nil {
			return err
		}
		defer st.Close()
		sources := map[int64]model.SourceID{}
		for i, r := range refs {
			src, ok := sources[r.Source]
			if !ok {
				if src, err = resolveMihonSource(ctx, tx, r.Source, r.SourceName); err != nil {
					return err
				}
				sources[r.Source] = src
			}
			if err := st.QueryRowContext(ctx, src, r.URL, r.Title, r.ThumbnailURL, stamp).Scan(&ids[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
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

// ImportCategories creates the user's missing categories in the given order
// and merges existing categories by name. mergeResidue preserves the stored
// bytes and may add at most maxGrowth bytes to them. preferBackup makes the
// backup's meta replace the user's own.
func (db *DB) ImportCategories(ctx context.Context, uid model.UserID, cats []ImportCategory, preferBackup bool, residueLimit int, mergeResidue func(existing, incoming []byte, maxGrowth int) ([]byte, error)) (map[string]model.CategoryID, error) {
	ids := map[string]model.CategoryID{}
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var remaining int
		readRemaining := residueLimit
		if slices.ContainsFunc(cats, func(c ImportCategory) bool { return c.Name != "" && len(c.Residue) > 0 }) {
			var stored int64
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(length(residue)), 0)
				FROM category WHERE user_id = ?`, uid).Scan(&stored); err != nil {
				return err
			}
			// Legacy data may exceed the budget. Allow zero-growth imports.
			remaining = int(max(0, int64(residueLimit)-stored))
		}
		// When a backup identifies discarded explicitly, a legacy marker
		// on another category belongs to that ordinary category.
		keyedDiscard := slices.ContainsFunc(cats, func(c ImportCategory) bool {
			return c.Name != "" && c.Meta[presetCategoryKey] == "discarded"
		})
		for _, c := range cats {
			if c.Name == "" {
				continue
			}
			// A backup's preset shelf lands in the account's preset, whatever
			// either is called, keeping its meta and residue.
			_, marked := c.Meta[shelfCategoryKey]
			legacyDiscard := marked && !keyedDiscard
			preset, err := importPresetCategory(ctx, tx, uid, c.Meta[presetCategoryKey], legacyDiscard)
			if err != nil {
				return err
			}
			residue := c.Residue
			if len(residue) > 0 {
				var existing []byte
				var size int
				// Legacy rows may already exceed the aggregate limit.
				// Bound the total bytes loaded for comparisons as well.
				err := tx.QueryRowContext(ctx, `SELECT coalesce(length(residue), 0),
					CASE WHEN length(residue) <= ? THEN residue END
					FROM category WHERE user_id = ? AND (id = ? OR ? = 0 AND name = ?)`,
					readRemaining, uid, preset, preset, c.Name).Scan(&size, &existing)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if size > readRemaining {
					return fmt.Errorf("stored category residue exceeds %d-byte merge read limit", residueLimit)
				}
				readRemaining -= size
				residue, err = mergeResidue(existing, residue, remaining)
				if err != nil {
					return err
				}
				growth := len(residue) - size
				remaining -= growth
				if growth == 0 {
					residue = nil
				}
			}
			id := preset
			if id != 0 {
				_, err = tx.ExecContext(ctx, `UPDATE category SET
					flags = CASE WHEN flags = 0 THEN ?3 ELSE flags END, residue = coalesce(?4, residue)
					WHERE user_id = ?1 AND id = ?2`, uid, id, c.Flags, nilIfEmpty(residue))
			} else {
				err = tx.QueryRowContext(ctx, `INSERT INTO category (user_id, name, sort, flags, residue)
					VALUES (?1, ?2, (SELECT coalesce(max(sort), -1) + 1 FROM category WHERE user_id = ?1), ?3, ?4)
					ON CONFLICT (user_id, name) DO UPDATE SET
						flags = CASE WHEN flags = 0 THEN excluded.flags ELSE flags END,
						residue = coalesce(excluded.residue, residue)
					RETURNING id`, uid, c.Name, c.Flags, nilIfEmpty(residue)).Scan(&id)
			}
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
			}
			if err != nil {
				return err
			}
			ids[c.Name] = id
			meta := maps.Clone(c.Meta)
			delete(meta, presetCategoryKey)
			if err := importMetaTx(ctx, tx, uid, model.MetaCategory, int64(id), meta, preferBackup); err != nil {
				return err
			}
			if legacyDiscard && preset == 0 {
				if err := promoteShelfCategory(ctx, tx, uid, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return ids, err
}

type ImportManga struct {
	Info          model.MangaInfo
	InLibrary     bool
	AddedAt       time.Time
	Categories    []model.CategoryID
	Chapters      []ImportChapter
	Tracks        []ImportTrack
	Meta          map[string]string
	Residue       []byte
	OrphanHistory map[string][]byte
	// PreferBackup makes the backup's meta replace the user's own.
	PreferBackup bool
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
	Info           model.ChapterInfo
	FetchedAt      time.Time
	Read           bool
	Bookmarked     bool
	LastPage       int
	LastReadAt     time.Time
	ReadDuration   time.Duration
	Meta           map[string]string
	Residue        []byte
	HistoryResidue []byte
}

func (c ImportChapter) hasState() bool {
	return c.Read || c.Bookmarked || c.LastPage > 0 || !c.LastReadAt.IsZero() || len(c.Residue) > 0 || len(c.HistoryResidue) > 0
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
				_, err := tx.ExecContext(ctx, `INSERT INTO category_manga (user_id, category_id, manga_id, added_at) VALUES (?, ?, ?, ?)
					ON CONFLICT DO NOTHING`, uid, c, mid, added)
				if isForeignKeyViolation(err) {
					return fmt.Errorf("%w: category %d", model.ErrNotFound, c)
				}
				if err != nil {
					return err
				}
			}
		}

		st, err := prepareChapterImport(ctx, tx, m.PreferBackup)
		if err != nil {
			return err
		}
		defer st.close()
		for _, c := range m.Chapters {
			if err := st.importChapter(ctx, tx, uid, mid, c, stamp); err != nil {
				return fmt.Errorf("chapter %q: %w", c.Info.URL, err)
			}
		}
		for _, t := range m.Tracks {
			if err := importTrack(ctx, tx, uid, mid, t); err != nil {
				return fmt.Errorf("track on %d: %w", t.Tracker, err)
			}
		}
		if err := importMetaTx(ctx, tx, uid, model.MetaManga, int64(mid), m.Meta, m.PreferBackup); err != nil {
			return err
		}
		for url, data := range m.OrphanHistory {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mihon_orphan_history (user_id, manga_id, url, data) VALUES (?, ?, ?, ?)
				ON CONFLICT DO UPDATE SET data = excluded.data`, uid, mid, url, data); err != nil {
				return err
			}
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

func prepareChapterImport(ctx context.Context, tx *sql.Tx, preferBackup bool) (*chapterImport, error) {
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
			(user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at, residue, history_residue)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (user_id, chapter_id) DO UPDATE SET
				read = read OR excluded.read,
				bookmarked = bookmarked OR excluded.bookmarked,
				last_page = max(last_page, excluded.last_page),
				last_read_at = nullif(max(coalesce(last_read_at, 0), coalesce(excluded.last_read_at, 0)), 0),
				residue = coalesce(excluded.residue, residue),
				history_residue = coalesce(excluded.history_residue, history_residue),
				updated_at = excluded.updated_at
			WHERE (read, bookmarked, last_page, last_read_at, residue, history_residue) IS NOT
				(read OR excluded.read,
				 bookmarked OR excluded.bookmarked,
				 max(last_page, excluded.last_page),
				 nullif(max(coalesce(last_read_at, 0), coalesce(excluded.last_read_at, 0)), 0),
				 coalesce(excluded.residue, residue),
				 coalesce(excluded.history_residue, history_residue))`},
		{&st.event, `INSERT INTO read_event (user_id, chapter_id, read_at, duration_ms, imported)
			VALUES (?, ?, ?, ?, 1) ON CONFLICT (user_id, chapter_id) WHERE imported = 1
			DO UPDATE SET read_at = max(read_at, excluded.read_at), duration_ms = max(duration_ms, excluded.duration_ms)`},
		{&st.meta, importMetaSQL(preferBackup)},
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

func (st *chapterImport) importChapter(ctx context.Context, tx *sql.Tx, uid model.UserID, mid model.MangaID, c ImportChapter, stamp int64) error {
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
			nullMillis(c.LastReadAt), stamp, nilIfEmpty(c.Residue), nilIfEmpty(c.HistoryResidue)); err != nil {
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
		if k == pageBookmarkMetaKey {
			if err := restoreBookmarkPages(ctx, tx, uid, int64(cid), v); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(k, pageBookmarkMetaKey+".") {
			if merged, err := restoreNumberedBookmarks(ctx, tx, uid, int64(cid), k, v); err != nil {
				return err
			} else if merged {
				continue
			}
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

func importMetaTx(ctx context.Context, tx *sql.Tx, uid model.UserID, scope model.MetaScope, target int64, kv map[string]string, preferBackup bool) error {
	q := importMetaSQL(preferBackup)
	for k, v := range kv {
		if k == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, q, uid, scope, target, k, v); err != nil {
			return err
		}
	}
	return nil
}

const (
	insertMetaSQL = `INSERT INTO user_meta (user_id, scope, target_id, key, value) VALUES (?, ?, ?, ?, ?)
	ON CONFLICT DO `
	upsertMetaSQL = insertMetaSQL + `UPDATE SET value = excluded.value`
	addMetaSQL    = insertMetaSQL + `NOTHING`
)

func importMetaSQL(preferBackup bool) string {
	if preferBackup {
		return upsertMetaSQL
	}
	return addMetaSQL
}

func nilIfEmpty(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

// BackupMangaRef names a backup entry by its Mihon source and manga URL.
type BackupMangaRef struct {
	MihonSource int64
	URL         string
}

// ImportGlobalMeta stores a backup's global meta. A legacy personal mark
// names its manga by the exporting server's manga ID, which on another
// server is an unrelated manga or none, so it is kept only when that ID
// resolves here to the manga of one of the backup's entries, by source and
// URL; any other legacy mark is dropped. preferBackup makes the backup's
// values replace the user's own.
func (db *DB) ImportGlobalMeta(ctx context.Context, uid model.UserID, entries map[model.MetaKey]string, manga []BackupMangaRef, preferBackup bool) error {
	for k := range entries {
		if err := validMetaKey(k); err != nil {
			return err
		}
	}
	refs := make(map[BackupMangaRef]bool, len(manga))
	for _, m := range manga {
		refs[m] = true
	}
	return db.tx(ctx, func(tx *sql.Tx) error {
		var own ownMarks
		if !preferBackup {
			// Read once, before any write: the backup's own spellings of one
			// mark must not count as the user's.
			var err error
			if own, err = readOwnMarks(ctx, tx, uid); err != nil {
				return err
			}
		}
		matches := map[model.MangaID]bool{}
		for k, v := range entries {
			if feature, id, ok := parseLegacyWorkMarkKey(k.Key); ok && k.Scope == model.MetaGlobal {
				match, known := matches[id]
				if !known {
					var err error
					if match, err = backupHasManga(ctx, tx, id, refs); err != nil {
						return err
					}
					matches[id] = match
				}
				if !match || own.has(feature, id) {
					continue
				}
			}
			if handled, err := writeLegacyPresetMark(ctx, tx, uid, k, v); handled {
				// An unreadable mark time is dropped like an unknown manga.
				if err != nil && !errors.Is(err, model.ErrInvalid) {
					return err
				}
				continue
			}
			var err error
			if k.Scope == model.MetaChapter && k.Key == pageBookmarkMetaKey {
				err = restoreBookmarkPages(ctx, tx, uid, k.TargetID, v)
			} else {
				_, err = tx.ExecContext(ctx, importMetaSQL(preferBackup), uid, k.Scope, k.TargetID, k.Key, v)
			}
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// ownMarks are the legacy marks a user already has a value for, by feature
// and manga.
type ownMarks map[string]map[model.MangaID]bool

func (o ownMarks) has(feature string, id model.MangaID) bool { return o[feature][id] }

func (o ownMarks) add(feature string, id model.MangaID) {
	if o[feature] == nil {
		o[feature] = map[model.MangaID]bool{}
	}
	o[feature][id] = true
}

// readOwnMarks collects the user's marks under any spelling of their key.
// A work's record also speaks for its members' tags and NSFW marks,
// explicit clears included. Favorites and later are shelf memberships, which
// belong to each manga and add up, so only a member's own join time counts.
func readOwnMarks(ctx context.Context, tx *sql.Tx, uid model.UserID) (ownMarks, error) {
	meta, err := globalMarks(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	own := ownMarks{}
	for key := range meta {
		if feature, id, ok := parseLegacyWorkMarkKey(key); ok {
			own.add(feature, id)
		}
	}
	works, err := workMemberLists(ctx, tx, uid, nil)
	if err != nil {
		return nil, err
	}
	for work, members := range works {
		values, err := decodeWorkMarks(meta[workMarkKey(work)])
		if err != nil {
			// No record, or a broken one its readers report.
			continue
		}
		for feature := range values {
			if isPresetMark(feature) {
				continue
			}
			for _, id := range members {
				own.add(feature, id)
			}
		}
	}
	return own, nil
}

// backupHasManga reports whether a backup entry resolves to manga id: a
// Mihon id of its source and its URL.
func backupHasManga(ctx context.Context, tx *sql.Tx, id model.MangaID, refs map[BackupMangaRef]bool) (bool, error) {
	if len(refs) == 0 {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.mihon_id, m.url FROM manga m
		JOIN source_alias a ON a.source_id = m.source_id WHERE m.id = ?`, id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref BackupMangaRef
		if err := rows.Scan(&ref.MihonSource, &ref.URL); err != nil {
			return false, err
		}
		if refs[ref] {
			return true, nil
		}
	}
	return false, rows.Err()
}
