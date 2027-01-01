package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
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

const exportRowOverhead = 1024

// exportBudget tracks the estimated memory footprint of an export while
// streaming rows. Each row pays for the Go objects, slice growth, maps and
// protobuf framing; strings and blobs are counted in bytes with room for
// decoding and encoding copies. Records are counted even when eventually
// skipped by the encoder, since the export snapshot still loads them.
type exportBudget struct {
	limit int64
	used  int64
}

func (b *exportBudget) add(bytes int) error {
	if b == nil || b.limit <= 0 {
		return nil
	}
	b.used += exportRowOverhead + 8*int64(bytes)
	if b.used > b.limit {
		return ErrExportTooLarge
	}
	return nil
}

// ExportUserWithin enforces a positive budget while streaming the backup from
// a single read transaction, aborting immediately if the estimated footprint
// exceeds budget.
func (db *DB) ExportUserWithin(ctx context.Context, uid model.UserID, budget int64) (*UserExport, error) {
	return db.ExportUserWithinExcludingSource(ctx, uid, budget, 0)
}

// ExportUserWithinExcludingSource behaves like ExportUserWithin while excluding
// any manga belonging to excludeSource (and its legacy global meta) when
// excludeSource is non-zero.
func (db *DB) ExportUserWithinExcludingSource(ctx context.Context, uid model.UserID, budget int64, excludeSource model.SourceID) (*UserExport, error) {
	tx, err := db.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	b := &exportBudget{limit: budget}
	out := &UserExport{}
	meta, err := userMetaWithin(ctx, tx, uid, b)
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
	if excludeSource != 0 && len(out.GlobalMeta) > 0 {
		if err := filterExcludedGlobalMetaMap(ctx, tx, uid, excludeSource, out.GlobalMeta); err != nil {
			return nil, err
		}
	}

	err = tx.QueryRowContext(ctx, `SELECT data FROM backup_residue WHERE user_id = ?`, uid).Scan(&out.BackupResidue)
	if err == nil {
		if err := b.add(len(out.BackupResidue)); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if out.SourceResidue, err = exportMihonSourceResidueWithin(ctx, tx, uid, b); err != nil {
		return nil, err
	}
	orphanHistory, err := exportMihonOrphanHistoryWithin(ctx, tx, uid, b)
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
		if err := b.add(len(c.Name) + len(c.Residue)); err != nil {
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

	if out.Manga, err = exportLibrary(ctx, tx, uid, excludeSource, meta, orphanHistory, b); err != nil {
		return nil, err
	}
	return out, nil
}

func filterExcludedGlobalMetaMap(ctx context.Context, q querier, uid model.UserID, excludeSource model.SourceID, global map[string]string) error {
	if excludeSource == 0 || len(global) == 0 {
		return nil
	}
	keyed := make(map[model.MetaKey]string, len(global))
	for k, v := range global {
		keyed[model.MetaKey{Scope: model.MetaGlobal, Key: k}] = v
	}
	if err := filterExcludedGlobalMeta(ctx, q, uid, excludeSource, keyed); err != nil {
		return err
	}
	for k := range global {
		if _, ok := keyed[model.MetaKey{Scope: model.MetaGlobal, Key: k}]; !ok {
			delete(global, k)
		}
	}
	return nil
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
const omittedWorksExcludingSourceQuery = `SELECT count(*) FROM work w
	WHERE w.user_id = ?1
		AND (
			EXISTS (
				SELECT 1 FROM work_member wm JOIN manga m ON m.id = wm.manga_id
				WHERE wm.user_id = w.user_id AND wm.work_id = w.id AND m.source_id <> ?2
			)
			OR NOT EXISTS (
				SELECT 1 FROM work_member wm
				WHERE wm.user_id = w.user_id AND wm.work_id = w.id
			)
		)`

// exportPreviewQuery counts the candidate manga the export would skip and
// lists the first ones by manga id. A source maps to Mihon when it has any
// alias, so a Mihon id of zero still counts as mapped.
const exportPreviewQuery = `WITH manga_ids(id) AS (` + exportedMangaQuery + `)
	SELECT count(*) OVER (), m.title FROM manga m JOIN manga_ids x ON x.id = m.id
	WHERE NOT EXISTS (SELECT 1 FROM source_alias WHERE source_id = m.source_id AND chapter_url_rule = '')
	ORDER BY m.id LIMIT ?2`

const exportPreviewExcludingSourceQuery = `WITH manga_ids(id) AS (` + exportedMangaQuery + `)
	SELECT count(*) OVER (), m.title FROM manga m JOIN manga_ids x ON x.id = m.id
	WHERE m.source_id <> ?3
		AND NOT EXISTS (SELECT 1 FROM source_alias WHERE source_id = m.source_id AND chapter_url_rule = '')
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
	return db.MihonExportPreviewExcludingSource(ctx, uid, 0)
}

// MihonExportPreviewExcludingSource behaves like MihonExportPreview while
// excluding manga belonging to excludeSource and works whose members all belong
// to excludeSource when excludeSource is non-zero.
func (db *DB) MihonExportPreviewExcludingSource(ctx context.Context, uid model.UserID, excludeSource model.SourceID) (MihonExportEstimate, error) {
	tx, err := db.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MihonExportEstimate{}, err
	}
	defer tx.Rollback()
	out := MihonExportEstimate{SkippedTitles: make([]string, 0, exportPreviewLimit)}
	if excludeSource == 0 {
		if err := tx.QueryRowContext(ctx, omittedWorksQuery, uid).Scan(&out.WorksOmitted); err != nil {
			return MihonExportEstimate{}, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM category_external_manga WHERE user_id = ?`, uid).Scan(&out.OutsideLibraryOmitted); err != nil {
			return MihonExportEstimate{}, err
		}
	} else {
		if err := tx.QueryRowContext(ctx, omittedWorksExcludingSourceQuery, uid, excludeSource).Scan(&out.WorksOmitted); err != nil {
			return MihonExportEstimate{}, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM category_external_manga cem JOIN manga m ON m.id = cem.manga_id WHERE cem.user_id = ?1 AND m.source_id <> ?2`, uid, excludeSource).Scan(&out.OutsideLibraryOmitted); err != nil {
			return MihonExportEstimate{}, err
		}
	}
	if out.WorksOmitted > 0 {
		out.WorkMarksOmitted, err = countOmittedWorkMarks(ctx, tx, uid, excludeSource)
		if err != nil {
			return MihonExportEstimate{}, err
		}
	}
	var rows *sql.Rows
	if excludeSource == 0 {
		rows, err = tx.QueryContext(ctx, exportPreviewQuery, uid, exportPreviewLimit)
	} else {
		rows, err = tx.QueryContext(ctx, exportPreviewExcludingSourceQuery, uid, exportPreviewLimit, excludeSource)
	}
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

func countOmittedWorkMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, excludeSource model.SourceID) (int, error) {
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
		if excludeSource != 0 && len(group.SourceIDs) > 0 && !slices.ContainsFunc(group.SourceIDs, func(src model.SourceID) bool { return src != excludeSource }) {
			continue
		}
		var values workMarkValues
		if raw, ok := meta[workMarkKey(group.ID)]; ok {
			values, err = decodeWorkMarks(raw)
			if err != nil {
				return 0, err
			}
		} else {
			legacy := make(map[string]string)
			for i, id := range group.MangaIDs {
				if excludeSource != 0 && group.SourceIDs[i] == excludeSource {
					continue
				}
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

// The export reads each table once for the whole library, in manga id
// order, instead of running a set of queries for every manga.
const exportMangaQuery = `WITH manga_ids(id) AS MATERIALIZED (` + exportedMangaQuery + `),
	mihon_sources(source_id, mihon_id) AS (
		SELECT source_id, min(mihon_id) FROM source_alias WHERE chapter_url_rule = '' GROUP BY source_id
	)
	SELECT ` + mangaColumns + `, s.name,
		ms.mihon_id,
		l.added_at, r.manga_id IS NOT NULL, r.data, (SELECT count(*) FROM chapter WHERE manga_id = m.id)
	FROM manga_ids x JOIN manga m ON m.id = x.id JOIN source s ON s.id = m.source_id
	LEFT JOIN mihon_sources ms ON ms.source_id = s.id
	LEFT JOIN library_entry l ON l.user_id = ?1 AND l.manga_id = m.id
	LEFT JOIN manga_residue r ON r.user_id = ?1 AND r.manga_id = m.id
	ORDER BY m.id`

const exportMangaExcludingSourceQuery = `WITH manga_ids(id) AS MATERIALIZED (` + exportedMangaQuery + `),
	mihon_sources(source_id, mihon_id) AS (
		SELECT source_id, min(mihon_id) FROM source_alias WHERE chapter_url_rule = '' GROUP BY source_id
	)
	SELECT ` + mangaColumns + `, s.name,
		ms.mihon_id,
		l.added_at, r.manga_id IS NOT NULL, r.data, (SELECT count(*) FROM chapter WHERE manga_id = m.id)
	FROM manga_ids x JOIN manga m ON m.id = x.id JOIN source s ON s.id = m.source_id
	LEFT JOIN mihon_sources ms ON ms.source_id = s.id
	LEFT JOIN library_entry l ON l.user_id = ?1 AND l.manga_id = m.id
	LEFT JOIN manga_residue r ON r.user_id = ?1 AND r.manga_id = m.id
	WHERE m.source_id <> ?2
	ORDER BY m.id`

// Mihon categories need a library entry, so outside-library shelf members are
// not exported; MihonExportPreview reports the omitted later entries.
const exportCategoriesQuery = `SELECT cm.manga_id, cm.category_id FROM category_manga cm JOIN category c ON c.id = cm.category_id
	WHERE cm.user_id = ? ORDER BY cm.manga_id, c.sort`

const exportCategoriesExcludingSourceQuery = `SELECT cm.manga_id, cm.category_id FROM category_manga cm
	JOIN category c ON c.id = cm.category_id
	JOIN manga m ON m.id = cm.manga_id
	WHERE cm.user_id = ?1 AND m.source_id <> ?2 ORDER BY cm.manga_id, c.sort`

const exportTracksQuery = `SELECT ` + trackColumns + `, backup FROM track WHERE user_id = ? ORDER BY manga_id, tracker`

var exportTracksExcludingSourceQuery = `SELECT ` + qualifiedTrackColumns + `, t.backup FROM track t
	JOIN manga m ON m.id = t.manga_id
	WHERE t.user_id = ?1 AND m.source_id <> ?2 ORDER BY t.manga_id, t.tracker`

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

// exportChapterColumns omits the correlated download lookup from
// chapterColumns; completed downloads are loaded once via download_queue.
const exportChapterColumns = `c.id, c.manga_id, c.url, c.name, c.scanlator, c.number, c.source_order,
	c.uploaded_at, c.fetched_at, c.missing_since, coalesce(c.page_count, 0)`

const exportDownloadedChaptersQuery = `SELECT chapter_id FROM download WHERE state = 'done'`

// exportChaptersQuery lists the chapters of every exported manga (passed as a
// JSON array of manga IDs in ?2) with the user's state of each. Reading event
// timestamps/durations and downloaded flags are joined in Go, and each manga's
// chapters are sorted in Go.
const exportChaptersQuery = `SELECT ` + exportChapterColumns + `, s.chapter_id IS NOT NULL, coalesce(s.read, 0), coalesce(s.bookmarked, 0), coalesce(s.last_page, 0),
		s.last_read_at, coalesce(s.updated_at, 0), s.residue, s.history_residue
	FROM json_each(?2) x
	JOIN chapter c ON c.manga_id = x.value
	LEFT JOIN chapter_state s ON s.user_id = ?1 AND s.chapter_id = c.id`

func exportDownloadedChapters(ctx context.Context, q querier) (map[model.ChapterID]struct{}, error) {
	rows, err := q.QueryContext(ctx, exportDownloadedChaptersQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out map[model.ChapterID]struct{}
	var id int64
	for rows.Next() {
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[model.ChapterID]struct{}{}
		}
		out[model.ChapterID(id)] = struct{}{}
	}
	return out, rows.Err()
}

func encodeMangaIDsJSON(manga []ExportManga) string {
	buf := make([]byte, 0, 2+len(manga)*8)
	buf = append(buf, '[')
	for i := range manga {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = strconv.AppendInt(buf, int64(manga[i].ID), 10)
	}
	buf = append(buf, ']')
	return string(buf)
}

// exportLibrary loads every manga the export covers, sorted by id.
func exportLibrary(ctx context.Context, tx *sql.Tx, uid model.UserID, excludeSource model.SourceID, meta map[metaTarget]map[string]string,
	orphanHistory map[model.MangaID]map[string][]byte, b *exportBudget) ([]ExportManga, error) {
	var rows *sql.Rows
	var err error
	if excludeSource == 0 {
		rows, err = tx.QueryContext(ctx, exportMangaQuery, uid)
	} else {
		rows, err = tx.QueryContext(ctx, exportMangaExcludingSourceQuery, uid, excludeSource)
	}
	if err != nil {
		return nil, err
	}
	var out []ExportManga
	var ms mangaScan
	var mihon, added sql.NullInt64
	var hasResidue bool
	var chapters int
	for rows.Next() {
		out = append(out, ExportManga{})
		m := &out[len(out)-1]
		ms.m = &m.Manga
		if err := rows.Scan(append(ms.dest(), &m.SourceName, &mihon, &added, &hasResidue, &m.Residue, &chapters)...); err != nil {
			rows.Close()
			return nil, err
		}
		if err := ms.finish(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := b.add(len(m.URL) + len(m.Title) + len(m.Author) + len(m.Artist) +
			len(m.Description) + len(ms.genres) + len(m.ThumbnailURL) + len(m.WebURL) + len(m.SourceName)); err != nil {
			rows.Close()
			return nil, err
		}
		if hasResidue {
			if err := b.add(len(m.Residue)); err != nil {
				rows.Close()
				return nil, err
			}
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
	if len(out) == 0 {
		return out, nil
	}

	cur := exportCursor{manga: out}
	if excludeSource == 0 {
		rows, err = tx.QueryContext(ctx, exportCategoriesQuery, uid)
	} else {
		rows, err = tx.QueryContext(ctx, exportCategoriesExcludingSourceQuery, uid, excludeSource)
	}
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
		if err := b.add(0); err != nil {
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
	if excludeSource == 0 {
		rows, err = tx.QueryContext(ctx, exportTracksQuery, uid)
	} else {
		rows, err = tx.QueryContext(ctx, exportTracksExcludingSourceQuery, uid, excludeSource)
	}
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
		if err := b.add(len(t.Title) + len(t.URL) + len(t.Backup)); err != nil {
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

	readEvents, err := userReadEvents(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	downloaded, err := exportDownloadedChapters(ctx, tx)
	if err != nil {
		return nil, err
	}
	mangaByID := make(map[model.MangaID]*ExportManga, len(out))
	for i := range out {
		mangaByID[out[i].ID] = &out[i]
	}

	rows, err = tx.QueryContext(ctx, exportChaptersQuery, uid, encodeMangaIDsJSON(out))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var (
		c        ExportChapter
		cid, mid int64
		uploaded sql.NullInt64
		fetched  int64
		missing  sql.NullInt64
		readAt   sql.NullInt64
		updated  int64
	)
	dest := []any{
		&cid, &mid, &c.URL, &c.Name, &c.Scanlator, &c.Number, &c.SourceOrder,
		&uploaded, &fetched, &missing, &c.PageCount,
		&c.HasState, &c.State.Read, &c.State.Bookmarked, &c.State.LastPage,
		&readAt, &updated, &c.Residue, &c.HistoryResidue,
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if err := b.add(len(c.URL) + len(c.Name) + len(c.Scanlator)); err != nil {
			return nil, err
		}
		c.ID, c.MangaID = model.ChapterID(cid), model.MangaID(mid)
		c.UploadedAt, c.FetchedAt, c.MissingSince = fromNullMillis(uploaded), fromMillis(fetched), fromNullMillis(missing)
		_, c.Downloaded = downloaded[c.ID]
		c.State.ChapterID = 0
		c.State.LastReadAt = time.Time{}
		c.State.UpdatedAt = time.Time{}
		c.ReadDuration = 0
		if c.HasState {
			if err := b.add(len(c.Residue) + len(c.HistoryResidue)); err != nil {
				return nil, err
			}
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
		c.Meta = meta[metaTarget{model.MetaChapter, cid}]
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
	return userMetaWithin(ctx, q, uid, nil)
}

func userMetaWithin(ctx context.Context, q querier, uid model.UserID, b *exportBudget) (map[metaTarget]map[string]string, error) {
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
		if err := b.add(len(k) + len(v)); err != nil {
			return nil, err
		}
		if out[t] == nil {
			out[t] = map[string]string{}
		}
		out[t][k] = v
	}
	return out, rows.Err()
}

func exportMihonSourceResidueWithin(ctx context.Context, q querier, uid model.UserID, b *exportBudget) ([]MihonSourceResidue, error) {
	rows, err := q.QueryContext(ctx, `SELECT mihon_id, name, data FROM mihon_source_residue WHERE user_id = ? ORDER BY mihon_id`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MihonSourceResidue
	for rows.Next() {
		var source MihonSourceResidue
		if err := rows.Scan(&source.ID, &source.Name, &source.Data); err != nil {
			return nil, err
		}
		if err := b.add(len(source.Name) + len(source.Data)); err != nil {
			return nil, err
		}
		out = append(out, source)
	}
	return out, rows.Err()
}

func exportMihonOrphanHistoryWithin(ctx context.Context, q querier, uid model.UserID, b *exportBudget) (map[model.MangaID]map[string][]byte, error) {
	rows, err := q.QueryContext(ctx, `SELECT manga_id, url, data FROM mihon_orphan_history WHERE user_id = ?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.MangaID]map[string][]byte{}
	for rows.Next() {
		var mid model.MangaID
		var url string
		var data []byte
		if err := rows.Scan(&mid, &url, &data); err != nil {
			return nil, err
		}
		if err := b.add(len(url) + len(data)); err != nil {
			return nil, err
		}
		if out[mid] == nil {
			out[mid] = map[string][]byte{}
		}
		out[mid][url] = data
	}
	return out, rows.Err()
}
