package store

import (
	"context"
	"database/sql"
	"errors"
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

	rows, err := tx.QueryContext(ctx, `SELECT id, name, sort, flags, residue FROM category WHERE user_id = ? ORDER BY sort, id`, uid)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c ExportCategory
		if err := rows.Scan(&c.ID, &c.Name, &c.Sort, &c.Flags, &c.Residue); err != nil {
			rows.Close()
			return nil, err
		}
		c.Meta = meta[metaTarget{model.MetaCategory, int64(c.ID)}]
		out.Categories = append(out.Categories, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	ids, err := exportedMangaIDs(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		m, err := exportManga(ctx, tx, uid, id, meta)
		if err != nil {
			return nil, err
		}
		m.OrphanHistory = orphanHistory[id]
		out.Manga = append(out.Manga, m)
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
	Skipped          int
	SkippedTitles    []string
	WorksOmitted     int
	WorkMarksOmitted int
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

func exportedMangaIDs(ctx context.Context, q querier, uid model.UserID) ([]model.MangaID, error) {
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

func exportManga(ctx context.Context, tx *sql.Tx, uid model.UserID, id model.MangaID, meta map[metaTarget]map[string]string) (ExportManga, error) {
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
	if m.Tracks, err = exportTracks(ctx, tx, uid, id); err != nil {
		return m, err
	}

	chapters, err := listChapters(ctx, tx, id, true)
	if err != nil {
		return m, err
	}
	states, err := exportStates(ctx, tx, uid, id)
	if err != nil {
		return m, err
	}
	m.Chapters = slices.Grow(m.Chapters, len(chapters))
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

func exportTracks(ctx context.Context, q querier, uid model.UserID, manga model.MangaID) ([]ExportTrack, error) {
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

type exportState struct {
	model.ChapterState
	duration       time.Duration
	residue        []byte
	historyResidue []byte
}

const exportStatesQuery = `SELECT s.chapter_id, s.read, s.bookmarked, s.last_page,
			nullif(max(coalesce(s.last_read_at, 0), coalesce((SELECT max(read_at) FROM read_event e
				WHERE e.user_id = s.user_id AND e.chapter_id = s.chapter_id), 0)), 0),
			s.updated_at, s.residue, s.history_residue,
			(SELECT total(duration_ms) FROM counted_read_event e WHERE e.user_id = s.user_id AND e.chapter_id = s.chapter_id)
		FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id
		WHERE s.user_id = ? AND c.manga_id = ?`

func exportStates(ctx context.Context, q querier, uid model.UserID, manga model.MangaID) (map[model.ChapterID]exportState, error) {
	rows, err := q.QueryContext(ctx, exportStatesQuery, uid, manga)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.ChapterID]exportState{}
	for rows.Next() {
		var s exportState
		var readAt sql.NullInt64
		var updated int64
		var dur float64
		if err := rows.Scan(&s.ChapterID, &s.Read, &s.Bookmarked, &s.LastPage, &readAt, &updated, &s.residue, &s.historyResidue, &dur); err != nil {
			return nil, err
		}
		s.LastReadAt, s.UpdatedAt, s.duration = fromNullMillis(readAt), fromMillis(updated), millisDuration(dur)
		out[s.ChapterID] = s
	}
	return out, rows.Err()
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
