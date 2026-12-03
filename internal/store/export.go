package store

import (
	"context"
	"database/sql"
	"errors"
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

func exportedMangaIDs(ctx context.Context, q querier, uid model.UserID) ([]model.MangaID, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT manga_id FROM library_entry WHERE user_id = ?1
		UNION SELECT c.manga_id FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id WHERE s.user_id = ?1
		UNION SELECT manga_id FROM manga_residue WHERE user_id = ?1
		UNION SELECT manga_id FROM mihon_orphan_history WHERE user_id = ?1
		UNION SELECT manga_id FROM track WHERE user_id = ?1
		UNION SELECT m.id FROM user_meta u JOIN manga m ON m.id = u.target_id WHERE u.user_id = ?1 AND u.scope = 'manga'
		UNION SELECT c.manga_id FROM user_meta u JOIN chapter c ON c.id = u.target_id WHERE u.user_id = ?1 AND u.scope = 'chapter'
		ORDER BY 1`, uid)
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
	if err := tx.QueryRowContext(ctx, `SELECT s.name, (SELECT min(mihon_id) FROM source_alias WHERE source_id = s.id)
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

	chapters, err := listChapters(ctx, tx, id)
	if err != nil {
		return m, err
	}
	states, err := exportStates(ctx, tx, uid, id)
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

func exportStates(ctx context.Context, q querier, uid model.UserID, manga model.MangaID) (map[model.ChapterID]exportState, error) {
	rows, err := q.QueryContext(ctx, `SELECT s.chapter_id, s.read, s.bookmarked, s.last_page, s.last_read_at, s.updated_at, s.residue, s.history_residue,
			(SELECT coalesce(sum(duration_ms), 0) FROM read_event e WHERE e.user_id = s.user_id AND e.chapter_id = s.chapter_id)
		FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id
		WHERE s.user_id = ? AND c.manga_id = ?`, uid, manga)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.ChapterID]exportState{}
	for rows.Next() {
		var s exportState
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
