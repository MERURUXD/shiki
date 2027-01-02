package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/MERURUXD/shiki/internal/model"
)

// UpsertSource registers a source by key and returns its id. Name, language,
// kind and content rating are updated when the key already exists.
func (db *DB) UpsertSource(ctx context.Context, s model.Source) (model.SourceID, error) {
	if s.Key == "" || (s.Kind != model.SourcePlugin && s.Kind != model.SourceForeign) {
		return 0, fmt.Errorf("%w: source key and kind are required", model.ErrInvalid)
	}
	rating := model.NormalizeRating(s.ContentRating, s.NSFW)
	var id model.SourceID
	err := db.w.QueryRowContext(ctx, `INSERT INTO source (key, kind, name, lang, nsfw, content_rating) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET kind = excluded.kind, name = excluded.name, lang = excluded.lang,
			nsfw = excluded.nsfw, content_rating = excluded.content_rating
		RETURNING id`, s.Key, s.Kind, s.Name, s.Lang, rating != model.RatingSafe, rating).Scan(&id)
	return id, err
}

// fillFromList is the update of a manga row a browse listing may make:
// a list item knows less than a details fetch, so it only fills empty fields
// or replaces fields of a manga whose details were never fetched.
func fillFromList(col, empty string) string {
	return col + ` = CASE WHEN excluded.` + col + ` <> ` + empty + ` AND (` + col + ` = ` + empty +
		` OR initialized = 0) THEN excluded.` + col + ` ELSE ` + col + ` END`
}

const (
	nextMangaID   = `(SELECT max(coalesce((SELECT max(id) FROM manga), 0), id) + 1 FROM catalog_id_floor WHERE kind = 'manga')`
	nextChapterID = `(SELECT max(coalesce((SELECT max(id) FROM chapter), 0), id) + 1 FROM catalog_id_floor WHERE kind = 'chapter')`
)

var browseUpsert = `INSERT INTO manga
	(id, source_id, url, title, author, artist, description, genres, status, thumbnail_url, web_url, created_at)
	VALUES (` + nextMangaID + `, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (source_id, url) DO UPDATE SET ` +
	fillFromList("title", "''") + `, ` + fillFromList("author", "''") + `, ` +
	fillFromList("artist", "''") + `, ` + fillFromList("description", "''") + `, ` +
	fillFromList("genres", "'[]'") + `, ` + fillFromList("status", "0") + `, ` +
	fillFromList("thumbnail_url", "''") + `, ` + fillFromList("web_url", "''") + `
	RETURNING id`

// AddBrowsedManga stores manga from a source listing and returns them as
// stored, in input order. Details already fetched are never overwritten.
func (db *DB) AddBrowsedManga(ctx context.Context, src model.SourceID, list []model.MangaInfo) ([]model.Manga, error) {
	out := make([]model.Manga, 0, len(list))
	err := db.tx(ctx, func(tx *sql.Tx) error {
		for _, m := range list {
			if m.URL == "" || m.Title == "" {
				return fmt.Errorf("%w: manga URL and title are required", model.ErrInvalid)
			}
			genres, err := json.Marshal(nonNil(m.Genres))
			if err != nil {
				return err
			}
			var id model.MangaID
			err = tx.QueryRowContext(ctx, browseUpsert, src, m.URL, m.Title, m.Author, m.Artist, m.Description,
				string(genres), m.Status, m.ThumbnailURL, m.WebURL, now()).Scan(&id)
			if isForeignKeyViolation(err) {
				return fmt.Errorf("%w: source %d", model.ErrNotFound, src)
			}
			if err != nil {
				return err
			}
			row, err := getManga(ctx, tx, id)
			if err != nil {
				return err
			}
			out = append(out, row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateMangaDetails merges a details fetch. Empty strings, unknown status,
// and omitted genres preserve stored values. An empty genre list clears it.
func (db *DB) UpdateMangaDetails(ctx context.Context, id model.MangaID, m model.MangaInfo) error {
	var genres any
	if m.Genres != nil {
		encoded, err := json.Marshal(m.Genres)
		if err != nil {
			return err
		}
		genres = string(encoded)
	}
	r, err := db.w.ExecContext(ctx, `UPDATE manga SET
		title = CASE WHEN ?1 <> '' THEN ?1 ELSE title END,
		author = COALESCE(NULLIF(?2, ''), author),
		artist = COALESCE(NULLIF(?3, ''), artist),
		description = COALESCE(NULLIF(?4, ''), description),
		genres = COALESCE(?5, genres),
		status = COALESCE(NULLIF(?6, 0), status),
		thumbnail_url = CASE WHEN ?7 <> '' THEN ?7 ELSE thumbnail_url END,
		web_url = CASE WHEN ?10 <> '' THEN ?10 ELSE web_url END,
		initialized = 1, fetched_at = ?8
		WHERE id = ?9`, m.Title, m.Author, m.Artist, m.Description, genres, m.Status, m.ThumbnailURL, now(), id, m.WebURL)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: manga %d", model.ErrNotFound, id)
	}
	return nil
}

func (db *DB) Manga(ctx context.Context, id model.MangaID) (model.Manga, error) {
	var m model.Manga
	err := scanManga(db.mangaStmt.QueryRowContext(ctx, id), &m)
	return m, err
}

const mangaByIDsQuery = `SELECT ` + mangaColumns + ` FROM manga m WHERE m.id IN (SELECT value FROM json_each(?))`

// MangaByIDs returns the manga rows that exist for ids, keyed by ID.
// Single-ID lookups reuse the prepared point-lookup statement.
func (db *DB) MangaByIDs(ctx context.Context, ids []model.MangaID) (map[model.MangaID]model.Manga, error) {
	if len(ids) == 0 {
		return map[model.MangaID]model.Manga{}, nil
	}
	if len(ids) == 1 {
		m, err := db.Manga(ctx, ids[0])
		if errors.Is(err, model.ErrNotFound) {
			return map[model.MangaID]model.Manga{}, nil
		}
		if err != nil {
			return nil, err
		}
		return map[model.MangaID]model.Manga{m.ID: m}, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := db.mangaByIDsStmt.QueryContext(ctx, string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[model.MangaID]model.Manga, len(ids))
	for rows.Next() {
		var m model.Manga
		if err := scanManga(rows, &m); err != nil {
			return nil, err
		}
		out[m.ID] = m
	}
	return out, rows.Err()
}

// LocalCatalogSnapshot holds the minimal per-source manga URLs and non-missing
// chapter URLs needed by localcomic incremental rescanning.
type LocalCatalogSnapshot struct {
	MangaURLs      map[model.MangaID]string
	ActiveChapters map[model.MangaID]map[string]struct{}
}

const (
	sourceMangaURLsQuery         = `SELECT m.id, m.url FROM manga m WHERE m.source_id = ?`
	sourceActiveChapterURLsQuery = `SELECT c.manga_id, c.url FROM manga m JOIN chapter c ON c.manga_id = m.id WHERE m.source_id = ? AND c.missing_since IS NULL`
)

// SourceActiveCatalog loads all manga (id -> url) and non-missing chapter URLs
// (manga_id -> set of urls) belonging to source using existing unique indexes.
func (db *DB) SourceActiveCatalog(ctx context.Context, source model.SourceID) (LocalCatalogSnapshot, error) {
	if source == 0 {
		return LocalCatalogSnapshot{}, nil
	}
	rows, err := db.r.QueryContext(ctx, sourceMangaURLsQuery, source)
	if err != nil {
		return LocalCatalogSnapshot{}, err
	}
	mangaURLs := make(map[model.MangaID]string)
	for rows.Next() {
		var id model.MangaID
		var u string
		if err := rows.Scan(&id, &u); err != nil {
			rows.Close()
			return LocalCatalogSnapshot{}, err
		}
		mangaURLs[id] = u
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return LocalCatalogSnapshot{}, err
	}
	rows.Close()
	if len(mangaURLs) == 0 {
		return LocalCatalogSnapshot{MangaURLs: mangaURLs}, nil
	}

	crows, err := db.r.QueryContext(ctx, sourceActiveChapterURLsQuery, source)
	if err != nil {
		return LocalCatalogSnapshot{}, err
	}
	defer crows.Close()
	activeChapters := make(map[model.MangaID]map[string]struct{}, len(mangaURLs))
	for crows.Next() {
		var mid model.MangaID
		var chURL string
		if err := crows.Scan(&mid, &chURL); err != nil {
			return LocalCatalogSnapshot{}, err
		}
		set := activeChapters[mid]
		if set == nil {
			set = make(map[string]struct{})
			activeChapters[mid] = set
		}
		set[chURL] = struct{}{}
	}
	if err := crows.Err(); err != nil {
		return LocalCatalogSnapshot{}, err
	}
	return LocalCatalogSnapshot{
		MangaURLs:      mangaURLs,
		ActiveChapters: activeChapters,
	}, nil
}

// querier is satisfied by *sql.DB and *sql.Tx.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// mangaColumns are the columns scanManga reads, for a query aliasing manga as m.
const mangaColumns = `m.id, m.source_id, m.url, m.title, m.author, m.artist, m.description, m.genres,
	m.status, m.thumbnail_url, m.web_url, m.initialized, m.created_at, m.fetched_at`

// mangaScan collects mangaColumns from a row; call finish after Scan.
type mangaScan struct {
	m       *model.Manga
	genres  string
	created int64
	fetched sql.NullInt64
}

func (s *mangaScan) dest() []any {
	m := s.m
	return []any{&m.ID, &m.SourceID, &m.URL, &m.Title, &m.Author, &m.Artist, &m.Description, &s.genres,
		&m.Status, &m.ThumbnailURL, &m.WebURL, &m.Initialized, &s.created, &s.fetched}
}

func (s *mangaScan) finish() error {
	s.m.CreatedAt, s.m.FetchedAt = fromMillis(s.created), fromNullMillis(s.fetched)
	return json.Unmarshal([]byte(s.genres), &s.m.Genres)
}

// scanManga scans mangaColumns followed by extra destinations.
func scanManga(row interface{ Scan(...any) error }, m *model.Manga, extra ...any) error {
	s := mangaScan{m: m}
	err := row.Scan(append(s.dest(), extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrNotFound
	}
	if err != nil {
		return err
	}
	return s.finish()
}

func getManga(ctx context.Context, q querier, id model.MangaID) (model.Manga, error) {
	var m model.Manga
	err := scanManga(q.QueryRowContext(ctx, mangaByID, id), &m)
	return m, err
}

const mangaByID = `SELECT ` + mangaColumns + ` FROM manga m WHERE m.id = ?`

// SyncResult reports a chapter list refresh.
type SyncResult struct {
	IDs         []model.ChapterID // per input chapter
	Added       int
	Missing     int  // newly marked missing
	Transferred int  // listed chapters that took over a missing chapter's user data
	Updated     int  // listed chapters whose name, number, order or upload time changed
	Ambiguous   int  // possible URL replacements whose match was ambiguous
	First       bool // the manga had no chapters before: none of them is news
	// New lists the chapters that are news: added, taking over no missing
	// chapter, and not part of the first list. Oldest first.
	New []model.ChapterID
	// LatestBefore is the highest chapter number the source listed before
	// this sync, -1 if it listed none with a number.
	LatestBefore float64
	// AffectedDownloads lists chapter ids whose non-done download rows were
	// migrated, reset to queued, or deleted during chapter merges.
	AffectedDownloads []model.ChapterID
}

// Changed reports whether the sync changed the stored chapter list or moved
// user data between its chapters.
func (r SyncResult) Changed() bool { return r.Added+r.Missing+r.Updated+r.Transferred > 0 }

// SyncChapters makes the stored chapter list of a manga match a fresh one
// from its source, keyed by URL. Stored chapters keep their ids; chapters
// the source no longer lists are marked missing, never deleted while they
// carry user data. A newly listed chapter may take over after a URL change
// if the number and scanlator yield a unique pairing. A chapter that was
// already listed can also take over when an older matching URL disappears
// after an overlap and their identifying metadata agrees, or when a user
// writes to that older chapter after it disappeared. Transferring user data
// leaves the predecessor marked missing so a replay of the old list cannot
// make it look like a newly listed chapter.
//
// An empty list for a manga with listed chapters is refused: it is far more
// likely a broken response than a manga that lost every chapter.
func (db *DB) SyncChapters(ctx context.Context, manga model.MangaID, chapters []model.ChapterInfo) (SyncResult, error) {
	return db.syncChapters(ctx, manga, chapters, true)
}

// SyncChaptersByURL only matches canonical chapter URLs. It is used when
// a manifest promises stable UUIDs and the importer handles legacy aliases.
func (db *DB) SyncChaptersByURL(ctx context.Context, manga model.MangaID, chapters []model.ChapterInfo) (SyncResult, error) {
	return db.syncChapters(ctx, manga, chapters, false)
}

func (db *DB) syncChapters(ctx context.Context, manga model.MangaID, chapters []model.ChapterInfo, inferSuccessors bool) (SyncResult, error) {
	var res SyncResult
	err := db.tx(ctx, func(tx *sql.Tx) error {
		res = SyncResult{}
		existing, err := syncedChapters(ctx, tx, manga)
		if err != nil {
			return err
		}
		res.First, res.LatestBefore = len(existing) == 0, -1
		for _, e := range existing {
			if !e.missing {
				res.LatestBefore = max(res.LatestBefore, e.number)
			}
		}
		if len(chapters) == 0 {
			for _, e := range existing {
				if !e.missing {
					return fmt.Errorf("%w: source returned no chapters for manga %d", model.ErrInvalid, manga)
				}
			}
			return nil
		}
		// Prepared on the first chapter to write: most refreshes write none,
		// and preparing took about a tenth of an unchanged sync.
		var st *sql.Stmt
		defer func() {
			if st != nil {
				st.Close()
			}
		}()
		t := now()
		seen := map[string]model.ChapterID{}
		listed := make([]syncListing, 0, len(chapters))
		for _, c := range chapters {
			if c.URL == "" {
				return fmt.Errorf("%w: chapter URL is required", model.ErrInvalid)
			}
			if id, dup := seen[c.URL]; dup {
				res.IDs = append(res.IDs, id)
				continue
			}
			e, ok := existing[c.URL]
			if ok && c.Number == -1 {
				c.Number = e.number
			}
			uploaded := nullMillis(c.UploadedAt)
			if !uploaded.Valid {
				uploaded = e.uploaded
			}
			sameIdentity := e.number == c.Number && e.scanlator == c.Scanlator && e.name == c.Name
			unchanged := ok && !e.missing && sameIdentity && e.order == c.SourceOrder && e.uploaded == uploaded
			// A refresh usually changes nothing; rewriting every row of a
			// long series would only bloat the WAL.
			id := model.ChapterID(e.id)
			if !unchanged {
				if st == nil {
					if st, err = tx.PrepareContext(ctx, upsertChapter); err != nil {
						return err
					}
				}
				err := st.QueryRowContext(ctx, manga, c.URL, c.Name, c.Scanlator, c.Number, c.SourceOrder,
					uploaded, t).Scan(&id)
				if isForeignKeyViolation(err) {
					return fmt.Errorf("%w: manga %d", model.ErrNotFound, manga)
				}
				if err != nil {
					return err
				}
			}
			seen[c.URL] = id
			res.IDs = append(res.IDs, id)
			listed = append(listed, syncListing{
				syncChapter: syncChapter{
					id: int64(id), number: c.Number, scanlator: c.Scanlator, name: c.Name, order: c.SourceOrder, uploaded: uploaded,
				},
				added:  !ok,
				stable: ok && !e.missing && sameIdentity && !conflictingUploadDates(e.uploaded, uploaded),
			})
			switch {
			case !ok:
				res.Added++
			case !unchanged:
				res.Updated++
			}
		}
		var gone, unused []syncChapter
		for url, e := range existing {
			if _, listed := seen[url]; listed {
				continue
			}
			if !e.missing {
				if _, err := tx.ExecContext(ctx, `UPDATE chapter SET missing_since = ? WHERE id = ?`, t, e.id); err != nil {
					return err
				}
				res.Missing++
			} else if inferSuccessors {
				used, err := chapterReferenced(ctx, tx, e.id)
				if err != nil {
					return err
				}
				if !used {
					unused = append(unused, e)
					continue
				}
			}
			if inferSuccessors {
				gone = append(gone, e)
			}
		}
		var fresh []syncChapter
		if inferSuccessors {
			fresh, err = reconcile(ctx, tx, listed, gone, unused, &res)
			if err != nil {
				return err
			}
		} else {
			for _, c := range listed {
				if c.added {
					fresh = append(fresh, c.syncChapter)
				}
			}
		}
		if res.First {
			return nil
		}
		// Sources list newest first.
		slices.SortStableFunc(fresh, func(a, b syncChapter) int { return cmp.Compare(b.order, a.order) })
		for _, c := range fresh {
			res.New = append(res.New, model.ChapterID(c.id))
		}
		return nil
	})
	if err != nil {
		return SyncResult{}, err
	}
	return res, nil
}

const upsertChapter = `INSERT INTO chapter
	(id, manga_id, url, name, scanlator, number, source_order, uploaded_at, fetched_at)
	VALUES (` + nextChapterID + `, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (manga_id, url) DO UPDATE SET
		name = excluded.name, scanlator = excluded.scanlator, number = excluded.number,
		source_order = excluded.source_order, uploaded_at = excluded.uploaded_at,
		missing_since = NULL
	RETURNING id`

type syncChapter struct {
	id        int64
	number    float64
	scanlator string
	order     int
	missing   bool
	since     int64 // when it went missing, if it was before this sync
	name      string
	uploaded  sql.NullInt64
}

type syncListing struct {
	syncChapter
	added  bool
	stable bool
}

func syncedChapters(ctx context.Context, tx *sql.Tx, manga model.MangaID) (map[string]syncChapter, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, url, number, scanlator, missing_since IS NOT NULL, coalesce(missing_since, 0), name, source_order, uploaded_at
		FROM chapter WHERE manga_id = ?`, manga)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]syncChapter{}
	for rows.Next() {
		var c syncChapter
		var url string
		if err := rows.Scan(&c.id, &url, &c.number, &c.scanlator, &c.missing, &c.since, &c.name, &c.order, &c.uploaded); err != nil {
			return nil, err
		}
		out[url] = c
	}
	return out, rows.Err()
}

// successor reports whether chapter b could be chapter a under another URL.
func successor(a, b syncChapter) bool {
	return a.number >= 0 && a.number == b.number && (a.scanlator == "" || b.scanlator == "" || a.scanlator == b.scanlator)
}

func conflictingUploadDates(a, b sql.NullInt64) bool {
	return a.Valid && b.Valid && a.Int64 != b.Int64
}

// reconcile transfers user data or inherits metadata for uniquely matched
// replacements and returns the added chapters that took over no missing chapter.
// unused holds the chapters missing before this sync that carry no data.
func reconcile(ctx context.Context, tx *sql.Tx, listed []syncListing, gone, unused []syncChapter, res *SyncResult) ([]syncChapter, error) {
	goneByNumber := map[float64][]syncChapter{}
	for _, c := range gone {
		if c.number >= 0 {
			goneByNumber[c.number] = append(goneByNumber[c.number], c)
		}
	}
	listedByNumber := map[float64][]syncChapter{}
	for _, c := range listed {
		if len(goneByNumber[c.number]) > 0 {
			listedByNumber[c.number] = append(listedByNumber[c.number], c.syncChapter)
		}
	}
	var fresh []syncChapter
	for _, c := range listed {
		if !c.added && !c.stable {
			continue
		}
		var predecessor syncChapter
		matches, eligible, late := 0, false, false
		for _, g := range goneByNumber[c.number] {
			if !successor(c.syncChapter, g) {
				continue
			}
			predecessor = g
			matches++
			// A retained URL must have overlapped its predecessor. Newer IDs
			// keep older lists from moving progress back to a previous URL.
			agrees := g.id < c.id && c.name != "" && c.name == g.name && c.scanlator == g.scanlator &&
				!conflictingUploadDates(c.uploaded, g.uploaded)
			eligible = eligible || c.added || (!g.missing && agrees)
			late = late || (g.missing && agrees)
		}
		// A reader that opened the chapter under its previous URL keeps
		// writing to that ID after the list has moved on. A chapter that was
		// still listed until then made the pair ambiguous, and still does.
		if !eligible && late && matches == 1 && !slices.ContainsFunc(unused, func(other syncChapter) bool {
			return other.since >= predecessor.since && successor(other, c.syncChapter)
		}) {
			var err error
			if eligible, err = writtenSinceMissing(ctx, tx, predecessor.id); err != nil {
				return nil, err
			}
		}
		// Any plausible edition can make a pair ambiguous, regardless of
		// whether it carries data or can itself take over a missing chapter.
		switch {
		case !eligible:
		case matches > 1 || slices.ContainsFunc(listedByNumber[c.number], func(other syncChapter) bool {
			return other.id != c.id && successor(other, predecessor)
		}):
			res.Ambiguous++
		default:
			used, err := chapterReferenced(ctx, tx, predecessor.id)
			if err != nil {
				return nil, err
			}
			if used {
				if err := mergeChapterCollect(ctx, tx, predecessor.id, c.id, &res.AffectedDownloads); err != nil {
					return nil, err
				}
				res.Transferred++
			} else if err := inheritChapterMetadata(ctx, tx, predecessor.id, c.id); err != nil {
				return nil, err
			}
			continue
		}
		if c.added {
			fresh = append(fresh, c.syncChapter)
		}
	}
	res.AffectedDownloads = uniqueChapterIDs(res.AffectedDownloads)
	return fresh, nil
}

// writtenSinceMissing reports whether a user saved state or a page bookmark
// on a chapter after its source stopped listing it.
func writtenSinceMissing(ctx context.Context, tx *sql.Tx, id int64) (bool, error) {
	var late bool
	err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM chapter_state s WHERE s.chapter_id = c.id AND s.updated_at > c.missing_since) OR
		EXISTS (SELECT 1 FROM page_bookmark p WHERE p.chapter_id = c.id AND p.created_at > c.missing_since)
		FROM chapter c WHERE c.id = ?`, id).Scan(&late)
	return late, err
}

// Chapter returns one chapter.
func (db *DB) Chapter(ctx context.Context, id model.ChapterID) (model.Chapter, error) {
	var c model.Chapter
	err := scanChapter(db.chapterStmt.QueryRowContext(ctx, id), &c)
	if errors.Is(err, sql.ErrNoRows) {
		return c, fmt.Errorf("%w: chapter %d", model.ErrNotFound, id)
	}
	return c, err
}

// Chapters lists a manga's chapters in source order.
func (db *DB) Chapters(ctx context.Context, manga model.MangaID) ([]model.Chapter, error) {
	return listChapters(ctx, db.r, manga, true)
}

const chapterByID = `SELECT ` + chapterColumns + ` FROM chapter c WHERE c.id = ?`

// chapterColumns are the columns scanChapter reads, for a query aliasing
// chapter as c.
const chapterColumns = `c.id, c.manga_id, c.url, c.name, c.scanlator, c.number, c.source_order,
	c.uploaded_at, c.fetched_at, c.missing_since, coalesce(c.page_count, 0),
	EXISTS (SELECT 1 FROM download d WHERE d.chapter_id = c.id AND d.state = 'done')`

type chapterScan struct {
	c                 *model.Chapter
	uploaded, missing sql.NullInt64
	fetched           int64
}

func (s *chapterScan) dest() []any {
	c := s.c
	return []any{&c.ID, &c.MangaID, &c.URL, &c.Name, &c.Scanlator, &c.Number, &c.SourceOrder,
		&s.uploaded, &s.fetched, &s.missing, &c.PageCount, &c.Downloaded}
}

func (s *chapterScan) finish() {
	s.c.UploadedAt, s.c.FetchedAt, s.c.MissingSince = fromNullMillis(s.uploaded), fromMillis(s.fetched), fromNullMillis(s.missing)
}

func scanChapter(row interface{ Scan(...any) error }, c *model.Chapter, extra ...any) error {
	s := chapterScan{c: c}
	if err := row.Scan(append(s.dest(), extra...)...); err != nil {
		return err
	}
	s.finish()
	return nil
}

func listChapters(ctx context.Context, q querier, manga model.MangaID, includeMissing bool) ([]model.Chapter, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+chapterColumns+` FROM chapter c
		WHERE c.manga_id = ? AND (? OR c.missing_since IS NULL) ORDER BY c.source_order, c.id`, manga, includeMissing)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Chapter
	for rows.Next() {
		// Scanning into the slice keeps each row from escaping on its own.
		out = append(out, model.Chapter{})
		if err := scanChapter(rows, &out[len(out)-1]); err != nil {
			return nil, err
		}
	}
	return out, rows.Err()
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// SetChapterPageCount records how many pages a chapter has.
func (db *DB) SetChapterPageCount(ctx context.Context, id model.ChapterID, n int) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE chapter SET page_count = ? WHERE id = ? AND page_count IS NOT ?`, n, id, n)
		return err
	})
}

// SetChapterPageCounts records page counts for multiple chapters in a single
// write transaction.
func (db *DB) SetChapterPageCounts(ctx context.Context, counts map[model.ChapterID]int) error {
	if len(counts) == 0 {
		return nil
	}
	return db.tx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `UPDATE chapter SET page_count = ? WHERE id = ? AND page_count IS NOT ?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for id, n := range counts {
			if _, err := stmt.ExecContext(ctx, n, id, n); err != nil {
				return err
			}
		}
		return nil
	})
}

// ChapterManga groups the chapters that exist by the manga they belong to.
func (db *DB) ChapterManga(ctx context.Context, chapters []model.ChapterID) (map[model.MangaID][]model.ChapterID, error) {
	return chapterManga(ctx, db.r, chapters)
}

func chapterManga(ctx context.Context, q querier, chapters []model.ChapterID) (map[model.MangaID][]model.ChapterID, error) {
	list, err := json.Marshal(chapters)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT manga_id, id FROM chapter
		WHERE id IN (SELECT value FROM json_each(?)) ORDER BY manga_id, id`, string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.MangaID][]model.ChapterID{}
	for rows.Next() {
		var m model.MangaID
		var c model.ChapterID
		if err := rows.Scan(&m, &c); err != nil {
			return nil, err
		}
		out[m] = append(out[m], c)
	}
	return out, rows.Err()
}

// HasChaptersInSource reports whether any of the given chapter IDs belong to
// a manga in source.
func (db *DB) HasChaptersInSource(ctx context.Context, ids []model.ChapterID, source model.SourceID) (bool, error) {
	if len(ids) == 0 || source == 0 {
		return false, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return false, err
	}
	var found bool
	err = db.r.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1
		FROM json_each(?) j
		JOIN chapter c ON c.id = j.value
		JOIN manga m ON m.id = c.manga_id
		WHERE m.source_id = ?
	)`, string(list), source).Scan(&found)
	return found, err
}

// HasMangaInSource reports whether any of the given manga IDs belong to source.
func (db *DB) HasMangaInSource(ctx context.Context, ids []model.MangaID, source model.SourceID) (bool, error) {
	if len(ids) == 0 || source == 0 {
		return false, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return false, err
	}
	var found bool
	err = db.r.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1
		FROM json_each(?) j
		JOIN manga m ON m.id = j.value
		WHERE m.source_id = ?
	)`, string(list), source).Scan(&found)
	return found, err
}

// MangaInSource returns the subset of ids that belong to source.
func (db *DB) MangaInSource(ctx context.Context, ids []model.MangaID, source model.SourceID) (map[model.MangaID]bool, error) {
	if len(ids) == 0 || source == 0 {
		return nil, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := db.r.QueryContext(ctx, `SELECT DISTINCT m.id
		FROM json_each(?) j
		JOIN manga m ON m.id = j.value
		WHERE m.source_id = ?`, string(list), source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[model.MangaID]bool)
	for rows.Next() {
		var id model.MangaID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// WorksInSource returns the subset of work IDs for uid that have at least one
// member manga in source.
func (db *DB) WorksInSource(ctx context.Context, uid model.UserID, ids []model.WorkID, source model.SourceID) (map[model.WorkID]bool, error) {
	if len(ids) == 0 || source == 0 {
		return nil, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := db.r.QueryContext(ctx, `SELECT DISTINCT wm.work_id
		FROM json_each(?2) j
		JOIN work_member wm ON wm.user_id = ?1 AND wm.work_id = j.value
		JOIN manga m ON m.id = wm.manga_id
		WHERE m.source_id = ?3`, uid, string(list), source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[model.WorkID]bool)
	for rows.Next() {
		var id model.WorkID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// HasWorksInSource reports whether any of the given work IDs for uid has at
// least one member manga in source.
func (db *DB) HasWorksInSource(ctx context.Context, uid model.UserID, ids []model.WorkID, source model.SourceID) (bool, error) {
	if len(ids) == 0 || source == 0 {
		return false, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return false, err
	}
	var found bool
	err = db.r.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1
		FROM json_each(?2) j
		JOIN work_member wm ON wm.user_id = ?1 AND wm.work_id = j.value
		JOIN manga m ON m.id = wm.manga_id
		WHERE m.source_id = ?3
	)`, uid, string(list), source).Scan(&found)
	return found, err
}

// HasMangaOrWorkMembersInSource reports whether any manga in ids belongs to
// source or shares a work (for uid) with a manga in source.
func (db *DB) HasMangaOrWorkMembersInSource(ctx context.Context, uid model.UserID, ids []model.MangaID, source model.SourceID) (bool, error) {
	if len(ids) == 0 || source == 0 {
		return false, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return false, err
	}
	var found bool
	err = db.r.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1
		FROM json_each(?2) j
		JOIN manga m ON m.id = j.value
		WHERE m.source_id = ?3
	) OR EXISTS (
		SELECT 1
		FROM json_each(?2) j
		JOIN work_member wm1 ON wm1.user_id = ?1 AND wm1.manga_id = j.value
		JOIN work_member wm2 ON wm2.user_id = ?1 AND wm2.work_id = wm1.work_id
		JOIN manga m ON m.id = wm2.manga_id
		WHERE m.source_id = ?3
	)`, uid, string(list), source).Scan(&found)
	return found, err
}

// ActiveLocalBooks returns local comic manga that still have at least one
// chapter without a missing timestamp.
func (db *DB) ActiveLocalBooks(ctx context.Context) (map[string]model.MangaID, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT m.url, m.id FROM manga m
 JOIN source s ON s.id = m.source_id
 WHERE s.key = ? AND s.kind = ? AND s.plugin_id IS NULL
 AND EXISTS (SELECT 1 FROM chapter c WHERE c.manga_id = m.id AND c.missing_since IS NULL)`,
		model.LocalSourceKey, model.SourceForeign)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]model.MangaID)
	for rows.Next() {
		var url string
		var id model.MangaID
		if err := rows.Scan(&url, &id); err != nil {
			return nil, err
		}
		out[url] = id
	}
	return out, rows.Err()
}

// MarkLocalBooksMissing records confirmed absences from a complete local scan.
// Check both opaque URL and database identity at write time. Online sources
// still reject an empty response and existing missing dates remain unchanged.
func (db *DB) MarkLocalBooksMissing(ctx context.Context, books map[string]model.MangaID) error {
	if len(books) == 0 {
		return nil
	}
	data, err := json.Marshal(books)
	if err != nil {
		return err
	}
	_, err = db.w.ExecContext(ctx, `UPDATE chapter SET missing_since = ?
 WHERE missing_since IS NULL AND manga_id IN (
 SELECT m.id FROM json_each(?) b JOIN manga m ON m.id=b.value AND m.url=b.key
 JOIN source s ON s.id=m.source_id WHERE s.key=? AND s.kind=? AND s.plugin_id IS NULL)`, now(), string(data), model.LocalSourceKey, model.SourceForeign)
	return err
}
