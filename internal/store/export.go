package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// UserExport is everything a backup needs about one user, read from a single
// snapshot.
type UserExport struct {
	Categories    []ExportCategory
	Manga         []ExportManga
	GlobalMeta    map[string]string
	BackupResidue []byte
	SourceResidue []MihonSourceResidue
}

type ExportCategory struct {
	model.Category
	Meta    map[string]string
	Residue []byte
}

type ExportManga struct {
	model.Manga
	SourceName     string
	MihonSource    int64
	HasMihonSource bool
	InLibrary      bool
	AddedAt        time.Time
	Categories     []model.CategoryID
	Chapters       []ExportChapter
	Tracks         []ExportTrack // by tracker
	Meta           map[string]string
	Residue        []byte
	OrphanHistory  map[string][]byte
}

// ExportTrack is a track record with the backup entry it was imported
// from, if any.
type ExportTrack struct {
	model.Track
	Backup []byte
}

type ExportChapter struct {
	model.Chapter
	State          model.ChapterState
	HasState       bool
	ReadDuration   time.Duration
	Meta           map[string]string
	Residue        []byte
	HistoryResidue []byte
}

// ExportUser collects the user's library, the manga they have read, track,
// keep meta or imported data for, and all of their categories and meta.
func (db *DB) ExportUser(ctx context.Context, uid model.UserID) (*UserExport, error) {
	return db.ExportUserWithin(ctx, uid, 0)
}

// ErrExportTooLarge means the user's export would exceed its memory budget.
var ErrExportTooLarge = errors.New("backup export exceeds its memory budget")

// ExportUserWithin checks a positive budget in the same read transaction
// that loads the backup, before allocating the export object graph.
func (db *DB) ExportUserWithin(ctx context.Context, uid model.UserID, budget int64) (*UserExport, error) {
	tx, err := db.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if budget > 0 {
		var size int64
		if err := tx.QueryRowContext(ctx, exportSizeQuery, uid).Scan(&size); err != nil {
			return nil, err
		}
		if size > budget {
			return nil, ErrExportTooLarge
		}
	}

	out := &UserExport{}
	meta, err := userMeta(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	out.GlobalMeta = meta[metaTarget{model.MetaGlobal, 0}]
	// Legacy keys carry marks of exported manga outside the library.
	global := map[string]string{}
	maps.Copy(global, out.GlobalMeta)
	if err := overlayPresetMarks(ctx, tx, uid, global, nil); err != nil {
		return nil, err
	}
	if out.GlobalMeta != nil || len(global) > 0 {
		out.GlobalMeta = global
	}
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
		// The name is the user's; the key tells an import which preset this is.
		if c.Preset != "" {
			c.Meta = maps.Clone(c.Meta)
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

	if out.Manga, err = exportLibrary(ctx, tx, uid, meta, orphanHistory); err != nil {
		return nil, err
	}
	return out, nil
}

const exportedMangaQuery = `SELECT manga_id FROM library_entry WHERE user_id = ?1
		UNION SELECT c.manga_id FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id WHERE s.user_id = ?1
		UNION SELECT manga_id FROM manga_residue WHERE user_id = ?1
		UNION SELECT manga_id FROM mihon_orphan_history WHERE user_id = ?1
		UNION SELECT manga_id FROM track WHERE user_id = ?1
		UNION SELECT m.id FROM user_meta u JOIN manga m ON m.id = u.target_id WHERE u.user_id = ?1 AND u.scope = 'manga'
		UNION SELECT c.manga_id FROM user_meta u JOIN chapter c ON c.id = u.target_id WHERE u.user_id = ?1 AND u.scope = 'chapter'`

const exportPreviewLimit = 100
const omittedWorksQuery = `SELECT count(*) FROM work WHERE user_id = ?`

// exportPreviewQuery counts the candidate manga the export would skip and
// lists the first ones by manga id. A source maps to Mihon when it has any
// alias, so a Mihon id of zero still counts as mapped.
const exportPreviewQuery = `WITH manga_ids(id) AS (` + exportedMangaQuery + `)
	SELECT count(*) OVER (), m.title FROM manga m JOIN manga_ids x ON x.id = m.id
	WHERE NOT EXISTS (SELECT 1 FROM source_alias WHERE source_id = m.source_id AND chapter_url_rule = '')
	ORDER BY m.id LIMIT ?2`

type MihonExportEstimate struct {
	Skipped               int
	SkippedTitles         []string
	WorksOmitted          int
	WorkMarksOmitted      int
	OutsideLibraryOmitted int
}

// MihonExportPreview counts the user's omitted work groupings and manga
// without a Mihon source, with up to exportPreviewLimit of those manga titles.
func (db *DB) MihonExportPreview(ctx context.Context, uid model.UserID) (MihonExportEstimate, error) {
	tx, err := db.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MihonExportEstimate{}, err
	}
	defer tx.Rollback()
	out := MihonExportEstimate{SkippedTitles: make([]string, 0, exportPreviewLimit)}
	if err := tx.QueryRowContext(ctx, omittedWorksQuery, uid).Scan(&out.WorksOmitted); err != nil {
		return MihonExportEstimate{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM category_external_manga WHERE user_id = ?`, uid).Scan(&out.OutsideLibraryOmitted); err != nil {
		return MihonExportEstimate{}, err
	}
	if out.WorksOmitted > 0 {
		out.WorkMarksOmitted, err = countOmittedWorkMarks(ctx, tx, uid)
		if err != nil {
			return MihonExportEstimate{}, err
		}
	}
	rows, err := tx.QueryContext(ctx, exportPreviewQuery, uid, exportPreviewLimit)
	if err != nil {
		return MihonExportEstimate{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var title string
		if err := rows.Scan(&out.Skipped, &title); err != nil {
			return MihonExportEstimate{}, err
		}
		out.SkippedTitles = append(out.SkippedTitles, title)
	}
	return out, rows.Err()
}

func countOmittedWorkMarks(ctx context.Context, tx *sql.Tx, uid model.UserID) (int, error) {
	groups, err := readWorkMarkGroups(ctx, tx, uid)
	if err != nil {
		return 0, err
	}
	meta, err := globalMarks(ctx, tx, uid)
	if err != nil {
		return 0, err
	}
	legacyByManga := make(map[model.MangaID]map[string]string)
	for key, value := range meta {
		if _, id, ok := parseLegacyWorkMarkKey(key); ok {
			if legacyByManga[id] == nil {
				legacyByManga[id] = make(map[string]string)
			}
			legacyByManga[id][key] = value
		}
	}
	n := 0
	for _, group := range groups {
		var values workMarkValues
		if raw, ok := meta[workMarkKey(group.ID)]; ok {
			values, err = decodeWorkMarks(raw)
			if err != nil {
				return 0, err
			}
		} else {
			legacy := make(map[string]string)
			for _, id := range group.MangaIDs {
				maps.Copy(legacy, legacyByManga[id])
			}
			values = fuseLegacyWorkMarks(group.MangaIDs, legacy)
		}
		if len(values) > 0 {
			n++
		}
	}
	return n, nil
}

// Each row pays for the Go objects, slice growth, maps and protobuf framing.
// Strings and blobs are counted in bytes with room for decoding and encoding
// copies. Count records even when they are eventually skipped by the encoder,
// since the export snapshot still loads them.
const exportSizeQuery = `WITH manga_ids(id) AS MATERIALIZED (` + exportedMangaQuery + `), payload(bytes) AS (
	SELECT length(CAST(m.url AS BLOB)) + length(CAST(m.title AS BLOB)) + length(CAST(m.author AS BLOB)) +
		length(CAST(m.artist AS BLOB)) + length(CAST(m.description AS BLOB)) + length(CAST(m.genres AS BLOB)) +
		length(CAST(m.thumbnail_url AS BLOB)) + length(CAST(m.web_url AS BLOB)) + length(CAST(s.name AS BLOB))
		FROM manga m JOIN manga_ids x ON x.id = m.id JOIN source s ON s.id = m.source_id
	UNION ALL SELECT length(CAST(c.url AS BLOB)) + length(CAST(c.name AS BLOB)) + length(CAST(c.scanlator AS BLOB))
		FROM chapter c JOIN manga_ids x ON x.id = c.manga_id
	UNION ALL SELECT coalesce(length(residue), 0) + coalesce(length(history_residue), 0) FROM chapter_state WHERE user_id = ?1
	UNION ALL SELECT length(CAST(name AS BLOB)) + coalesce(length(residue), 0) FROM category WHERE user_id = ?1
	UNION ALL SELECT 0 FROM category_manga WHERE user_id = ?1
	UNION ALL SELECT length(CAST(key AS BLOB)) + length(CAST(value AS BLOB)) FROM user_meta WHERE user_id = ?1
	UNION ALL SELECT length(CAST(title AS BLOB)) + length(CAST(url AS BLOB)) + coalesce(length(backup), 0) FROM track WHERE user_id = ?1
	UNION ALL SELECT length(data) FROM manga_residue WHERE user_id = ?1
	UNION ALL SELECT length(data) FROM backup_residue WHERE user_id = ?1
	UNION ALL SELECT length(CAST(name AS BLOB)) + length(data) FROM mihon_source_residue WHERE user_id = ?1
	UNION ALL SELECT length(CAST(url AS BLOB)) + length(data) FROM mihon_orphan_history WHERE user_id = ?1
) SELECT coalesce(sum(1024 + 8 * bytes), 0) FROM payload`

// The export reads each table once for the whole library, in manga id
// order, instead of running a set of queries for every manga.
const exportMangaQuery = `WITH manga_ids(id) AS MATERIALIZED (` + exportedMangaQuery + `)
	SELECT ` + mangaColumns + `, s.name,
		(SELECT min(mihon_id) FROM source_alias WHERE source_id = s.id AND chapter_url_rule = ''),
		l.added_at, r.data, (SELECT count(*) FROM chapter WHERE manga_id = m.id)
	FROM manga_ids x JOIN manga m ON m.id = x.id JOIN source s ON s.id = m.source_id
	LEFT JOIN library_entry l ON l.user_id = ?1 AND l.manga_id = m.id
	LEFT JOIN manga_residue r ON r.user_id = ?1 AND r.manga_id = m.id
	ORDER BY m.id`

// Mihon categories need a library entry, so outside-library shelf members are
// not exported; MihonExportPreview reports the omitted later entries.
const exportCategoriesQuery = `SELECT cm.manga_id, cm.category_id FROM category_manga cm JOIN category c ON c.id = cm.category_id
	WHERE cm.user_id = ? ORDER BY cm.manga_id, c.sort`

const exportTracksQuery = `SELECT ` + trackColumns + `, backup FROM track WHERE user_id = ? ORDER BY manga_id, tracker`

// userReadEventsQuery walks every read event of one user through the
// read_event_chapter covering index in (chapter_id, read_at, imported) order,
// so local sessions at or before an imported snapshot are always seen before
// that snapshot.
const userReadEventsQuery = `SELECT chapter_id, read_at, imported, duration_ms
	FROM read_event WHERE user_id = ? ORDER BY chapter_id, read_at, imported`

type chapterReadSummary struct {
	maxReadAt  int64
	durationMs float64
}

// userReadEvents pre-aggregates each chapter's max(read_at) and exact
// counted_read_event duration for one user in a single covering-index pass.
func userReadEvents(ctx context.Context, q querier, uid model.UserID) (map[model.ChapterID]chapterReadSummary, error) {
	rows, err := q.QueryContext(ctx, userReadEventsQuery, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.ChapterID]chapterReadSummary{}
	var cur model.ChapterID
	var hasCur bool
	var maxReadAt int64
	var localTotal, importedExtra float64
	flush := func() {
		if hasCur {
			out[cur] = chapterReadSummary{
				maxReadAt:  maxReadAt,
				durationMs: localTotal + importedExtra,
			}
		}
	}
	var (
		cid        model.ChapterID
		readAt     int64
		durationMs int64
		imported   int
	)
	for rows.Next() {
		if err := rows.Scan(&cid, &readAt, &imported, &durationMs); err != nil {
			return nil, err
		}
		if !hasCur || cid != cur {
			flush()
			cur = cid
			hasCur = true
			maxReadAt = readAt
			localTotal = 0
			importedExtra = 0
		} else if readAt > maxReadAt {
			maxReadAt = readAt
		}
		if imported == 0 {
			localTotal += float64(durationMs)
		} else if extra := float64(durationMs) - localTotal; extra > 0 {
			importedExtra += extra
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	flush()
	return out, nil
}

// exportChaptersQuery lists the chapters of every exported manga with the
// user's state of each. Reading event timestamps and durations are joined in
// Go from userReadEvents, and each manga's chapters are sorted in Go.
const exportChaptersQuery = `WITH manga_ids(id) AS MATERIALIZED (` + exportedMangaQuery + `)
	SELECT ` + chapterColumns + `, s.chapter_id IS NOT NULL, coalesce(s.read, 0), coalesce(s.bookmarked, 0), coalesce(s.last_page, 0),
		s.last_read_at, coalesce(s.updated_at, 0), s.residue, s.history_residue
	FROM chapter c LEFT JOIN chapter_state s ON s.user_id = ?1 AND s.chapter_id = c.id
	WHERE c.manga_id IN (SELECT id FROM manga_ids)`

// exportLibrary loads every manga the export covers, sorted by id.
func exportLibrary(ctx context.Context, tx *sql.Tx, uid model.UserID, meta map[metaTarget]map[string]string,
	orphanHistory map[model.MangaID]map[string][]byte) ([]ExportManga, error) {
	rows, err := tx.QueryContext(ctx, exportMangaQuery, uid)
	if err != nil {
		return nil, err
	}
	var out []ExportManga
	for rows.Next() {
		out = append(out, ExportManga{})
		m := &out[len(out)-1]
		var mihon, added sql.NullInt64
		var chapters int
		if err := scanManga(rows, &m.Manga, &m.SourceName, &mihon, &added, &m.Residue, &chapters); err != nil {
			rows.Close()
			return nil, err
		}
		m.MihonSource, m.HasMihonSource = mihon.Int64, mihon.Valid
		m.InLibrary, m.AddedAt = added.Valid, fromNullMillis(added)
		m.Meta = meta[metaTarget{model.MetaManga, int64(m.ID)}]
		m.OrphanHistory = orphanHistory[m.ID]
		if chapters > 0 {
			m.Chapters = make([]ExportChapter, 0, chapters)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	cur := exportCursor{manga: out}
	rows, err = tx.QueryContext(ctx, exportCategoriesQuery, uid)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id model.MangaID
		var c model.CategoryID
		if err := rows.Scan(&id, &c); err != nil {
			rows.Close()
			return nil, err
		}
		m, err := cur.find(id)
		if err != nil {
			rows.Close()
			return nil, err
		}
		m.Categories = append(m.Categories, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	cur = exportCursor{manga: out}
	rows, err = tx.QueryContext(ctx, exportTracksQuery, uid)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t ExportTrack
		var started, finished sql.NullInt64
		if err := rows.Scan(&t.ID, &t.UserID, &t.MangaID, &t.Tracker, &t.RemoteID, &t.LibraryID, &t.Title, &t.URL, &t.Status,
			&t.LastChapterRead, &t.TotalChapters, &t.Score, &started, &finished, &t.Private, &t.Backup); err != nil {
			rows.Close()
			return nil, err
		}
		t.StartedAt, t.FinishedAt = fromNullMillis(started), fromNullMillis(finished)
		m, err := cur.find(t.MangaID)
		if err != nil {
			rows.Close()
			return nil, err
		}
		m.Tracks = append(m.Tracks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(out) == 0 {
		return out, nil
	}

	readEvents, err := userReadEvents(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	mangaByID := make(map[model.MangaID]*ExportManga, len(out))
	for i := range out {
		mangaByID[out[i].ID] = &out[i]
	}

	rows, err = tx.QueryContext(ctx, exportChaptersQuery, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var readAt sql.NullInt64
	var updated int64
	for rows.Next() {
		var c ExportChapter
		if err := scanChapter(rows, &c.Chapter, &c.HasState, &c.State.Read, &c.State.Bookmarked, &c.State.LastPage,
			&readAt, &updated, &c.Residue, &c.HistoryResidue); err != nil {
			return nil, err
		}
		if c.HasState {
			c.State.ChapterID, c.State.UpdatedAt = c.ID, fromMillis(updated)
			// Gate history export on chapter_state.last_read_at IS NOT NULL so
			// SyncYomi history tombstones (which preserve read_event for local
			// statistics) are not resurrected into exported backups.
			if readAt.Valid {
				lastRead := readAt.Int64
				if agg, ok := readEvents[c.ID]; ok {
					lastRead = max(lastRead, agg.maxReadAt)
					c.ReadDuration = millisDuration(agg.durationMs)
				}
				if lastRead != 0 {
					c.State.LastReadAt = fromMillis(lastRead)
				}
			}
		}
		c.Meta = meta[metaTarget{model.MetaChapter, int64(c.ID)}]
		m, ok := mangaByID[c.MangaID]
		if !ok {
			return nil, fmt.Errorf("export: manga %d is not in the exported set", c.MangaID)
		}
		m.Chapters = append(m.Chapters, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		slices.SortFunc(out[i].Chapters, func(a, b ExportChapter) int {
			return cmp.Or(cmp.Compare(a.SourceOrder, b.SourceOrder), cmp.Compare(a.ID, b.ID))
		})
	}
	return out, nil
}

// exportCursor walks the exported manga along rows sorted by manga id.
type exportCursor struct {
	manga []ExportManga
	i     int
}

func (c *exportCursor) find(id model.MangaID) (*ExportManga, error) {
	for c.i < len(c.manga) && c.manga[c.i].ID < id {
		c.i++
	}
	if c.i == len(c.manga) || c.manga[c.i].ID != id {
		return nil, fmt.Errorf("export: manga %d is not in the exported set", id)
	}
	return &c.manga[c.i], nil
}

type metaTarget struct {
	scope  model.MetaScope
	target int64
}

func userMeta(ctx context.Context, q querier, uid model.UserID) (map[metaTarget]map[string]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT scope, target_id, key, value FROM user_meta WHERE user_id = ?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[metaTarget]map[string]string{}
	for rows.Next() {
		var t metaTarget
		var k, v string
		if err := rows.Scan(&t.scope, &t.target, &k, &v); err != nil {
			return nil, err
		}
		if out[t] == nil {
			out[t] = map[string]string{}
		}
		out[t][k] = v
	}
	return out, rows.Err()
}
