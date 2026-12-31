package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/chapteralias"
	"github.com/MERURUXD/shiki/internal/model"
)

// Moving user data between catalog rows. Merges never drop personal data:
// read and bookmark are OR-ed, page and last-read time take the maximum,
// and where both sides have a value that cannot be combined (a meta key,
// backup residue) the destination's is kept.
//
// Every table that references a chapter or a manga must be handled here;
// TestMergeCoversEveryReference fails when a migration adds one.

func inheritChapterMetadata(ctx context.Context, tx *sql.Tx, from, to int64) error {
	// The successor chapter was known since the earlier of the two, so a
	// changed URL does not show as a new chapter. An active source chapter
	// clears a stale missing_since on the destination; when both are missing
	// the earlier timestamp is kept.
	_, err := tx.ExecContext(ctx, `UPDATE chapter SET
			fetched_at = min(chapter.fetched_at, f.fetched_at),
			page_count = coalesce(nullif(chapter.page_count, 0), f.page_count),
			missing_since = CASE
				WHEN chapter.missing_since IS NULL OR f.missing_since IS NULL THEN NULL
				ELSE min(chapter.missing_since, f.missing_since)
			END
			FROM (SELECT fetched_at, page_count, missing_since FROM chapter WHERE id = ?1) AS f
			WHERE chapter.id = ?2`, from, to)
	return err
}

func mergeChapter(ctx context.Context, tx *sql.Tx, from, to int64) error {
	return mergeChapterCollect(ctx, tx, from, to, nil)
}

func mergeChapterCollect(ctx context.Context, tx *sql.Tx, from, to int64, affected *[]model.ChapterID) error {
	if err := inheritChapterMetadata(ctx, tx, from, to); err != nil {
		return err
	}
	if err := copyBookmarkPages(ctx, tx, nil, from, to); err != nil {
		return err
	}
	if affected != nil {
		rows, err := tx.QueryContext(ctx, `SELECT chapter_id, state FROM download WHERE chapter_id IN (?1, ?2)`, from, to)
		if err != nil {
			return err
		}
		var fromState, toState DownloadState
		for rows.Next() {
			var cid int64
			var st DownloadState
			if err := rows.Scan(&cid, &st); err != nil {
				rows.Close()
				return err
			}
			switch cid {
			case from:
				fromState = st
			case to:
				toState = st
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		// Any non-done download on from is either moved/reset to queued or deleted.
		if fromState != "" && fromState != DownloadDone {
			*affected = append(*affected, model.ChapterID(from))
		}
		// A done download on from overwrites and deletes a non-done download on to.
		if fromState == DownloadDone && toState != "" && toState != DownloadDone {
			*affected = append(*affected, model.ChapterID(to))
		}
	}
	for _, q := range []string{
		`INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at, residue, history_residue)
			SELECT user_id, ?2, read, bookmarked, last_page, last_read_at, updated_at, residue, history_residue
			FROM chapter_state WHERE chapter_id = ?1
			ON CONFLICT (user_id, chapter_id) DO UPDATE SET
				read = max(read, excluded.read),
				bookmarked = max(bookmarked, excluded.bookmarked),
				last_page = max(last_page, excluded.last_page),
				last_read_at = coalesce(max(last_read_at, excluded.last_read_at), last_read_at, excluded.last_read_at),
				updated_at = max(updated_at, excluded.updated_at),
				residue = coalesce(residue, excluded.residue),
				history_residue = coalesce(history_residue, excluded.history_residue)`,
		`DELETE FROM page_bookmark WHERE chapter_id = ?1`,
		`DELETE FROM chapter_state WHERE chapter_id = ?1`,
		`UPDATE OR IGNORE user_meta SET target_id = ?2 WHERE scope = 'chapter' AND target_id = ?1`,
		`DELETE FROM user_meta WHERE scope = 'chapter' AND target_id = ?1`,
		// A finished download the destination's own finished one drops still
		// takes space until its file goes: the orphan ledger counts it, so
		// DownloadedBytes stays right without a restart. A file another
		// download row claims is already counted there and is left alone.
		`INSERT INTO download_orphan (file, size)
			SELECT f.file, f.size FROM download f
			JOIN download t ON t.chapter_id = ?2 AND t.state = 'done'
			WHERE f.chapter_id = ?1 AND f.state = 'done' AND f.file <> '' AND f.file <> t.file
				AND NOT EXISTS (SELECT 1 FROM download o WHERE o.chapter_id <> ?1 AND o.file = f.file)
			ON CONFLICT (file) DO NOTHING`,
		// When both downloads exist either row can win. Combine their claims
		// before deleting either one. A lone row takes its claims via CASCADE.
		`UPDATE download SET retention = (SELECT max(retention) FROM download WHERE chapter_id IN (?1, ?2))
			WHERE chapter_id IN (?1, ?2)`,
		`INSERT OR IGNORE INTO download_ahead (user_id, chapter_id)
			SELECT a.user_id, d.chapter_id FROM download_ahead a JOIN download d
				ON d.chapter_id IN (?1, ?2) AND d.chapter_id <> a.chapter_id
			WHERE a.chapter_id IN (?1, ?2)`,
		// Prefer finished over active over failed, keeping the destination
		// on ties. A dropped file is swept at the next start. A running download is queued again under
		// its new chapter, as if it had not started: the worker still holds
		// the old id and lets go.
		`DELETE FROM download WHERE chapter_id = ?2 AND state != 'done'
			AND EXISTS (SELECT 1 FROM download f WHERE f.chapter_id = ?1
				AND (f.state = 'done' OR (download.state = 'failed' AND f.state != 'failed')))`,
		`UPDATE OR IGNORE download SET chapter_id = ?2,
			state = CASE state WHEN 'downloading' THEN 'queued' ELSE state END,
			tries = CASE state WHEN 'downloading' THEN max(tries - 1, 0) ELSE tries END
			WHERE chapter_id = ?1`,
		`DELETE FROM download WHERE chapter_id = ?1`,
	} {
		if _, err := tx.ExecContext(ctx, q, from, to); err != nil {
			return err
		}
	}
	return moveReadingEvents(ctx, tx, nil, to, from)
}

// chapterReferenced reports whether anything still points at a chapter.
func chapterReferenced(ctx context.Context, tx *sql.Tx, id int64) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, chapterReferencedQuery, id).Scan(&n)
	return n != 0, err
}

// chapterReferencedQuery finds anything of a chapter by index (see
// migration 0022): every chapter a site moved runs it.
const chapterReferencedQuery = `SELECT
	EXISTS (SELECT 1 FROM chapter_state WHERE chapter_id = ?1) OR
	EXISTS (SELECT 1 FROM read_event WHERE chapter_id = ?1) OR
	EXISTS (SELECT 1 FROM user_meta WHERE scope = 'chapter' AND target_id = ?1) OR
	EXISTS (SELECT 1 FROM download WHERE chapter_id = ?1)`

// mergedJoinTime keeps a membership's earliest join time, except in the
// favorite and later presets, where it is the mark time and the latest wins
// as merged marks always did.
const mergedJoinTime = `CASE WHEN EXISTS (SELECT 1 FROM category k WHERE k.id = excluded.category_id
	AND k.preset_key IN ('favorite', 'later')) THEN max(added_at, excluded.added_at)
	ELSE min(added_at, excluded.added_at) END`

// mergeManga moves everything of manga from onto manga to and deletes from.
// Chapters with the same URL are merged; the rest move over with their ids.
func mergeManga(ctx context.Context, tx *sql.Tx, from, to int64) error {
	return mergeMangaCollect(ctx, tx, from, to, nil)
}

func mergeMangaCollect(ctx context.Context, tx *sql.Tx, from, to int64, affected *[]model.ChapterID) error {
	rows, err := tx.QueryContext(ctx, `SELECT f.id, t.id FROM chapter f
		LEFT JOIN chapter t ON t.manga_id = ?2 AND t.url = f.url WHERE f.manga_id = ?1`, from, to)
	if err != nil {
		return err
	}
	type pair struct {
		from int64
		to   sql.NullInt64
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.from, &p.to); err != nil {
			rows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, p := range pairs {
		if !p.to.Valid {
			if _, err := tx.ExecContext(ctx, `UPDATE chapter SET manga_id = ? WHERE id = ?`, to, p.from); err != nil {
				return err
			}
			continue
		}
		if err := mergeChapterCollect(ctx, tx, p.from, p.to.Int64, affected); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM chapter WHERE id = ?`, p.from); err != nil {
			return err
		}
	}
	grouped, err := userIDSet(ctx, tx, `SELECT user_id FROM work_member WHERE manga_id = ?`, from)
	if err != nil {
		return err
	}
	if err := mergeWorkMembers(ctx, tx, from, to); err != nil {
		return err
	}
	if err := mergeLegacyWorkMarks(ctx, tx, model.MangaID(from), model.MangaID(to), grouped); err != nil {
		return err
	}
	for _, q := range []string{
		`INSERT INTO library_entry (user_id, manga_id, added_at)
			SELECT user_id, ?2, added_at FROM library_entry WHERE manga_id = ?1
			ON CONFLICT (user_id, manga_id) DO UPDATE SET added_at = min(added_at, excluded.added_at)`,
		`INSERT INTO category_manga (user_id, category_id, manga_id, added_at)
			SELECT user_id, category_id, ?2, added_at FROM category_manga WHERE manga_id = ?1
			ON CONFLICT (user_id, category_id, manga_id) DO UPDATE SET added_at = ` + mergedJoinTime,
		`DELETE FROM category_manga WHERE manga_id = ?1`,
		// An outside-library membership joins the library table for a user
		// who already has the target in the library.
		`INSERT INTO category_manga (user_id, category_id, manga_id, added_at)
			SELECT e.user_id, e.category_id, ?2, e.added_at FROM category_external_manga e
			WHERE e.manga_id = ?1 AND EXISTS (SELECT 1 FROM library_entry l WHERE l.user_id = e.user_id AND l.manga_id = ?2)
			ON CONFLICT (user_id, category_id, manga_id) DO UPDATE SET added_at = ` + mergedJoinTime,
		`INSERT INTO category_external_manga (user_id, category_id, manga_id, added_at)
			SELECT e.user_id, e.category_id, ?2, e.added_at FROM category_external_manga e
			WHERE e.manga_id = ?1 AND NOT EXISTS (SELECT 1 FROM library_entry l WHERE l.user_id = e.user_id AND l.manga_id = ?2)
			ON CONFLICT (user_id, category_id, manga_id) DO UPDATE SET added_at = ` + mergedJoinTime,
		`DELETE FROM category_external_manga WHERE manga_id = ?1`,
		// An exclude on either side wins, as it does within a work.
		`INSERT INTO smart_shelf_override (user_id, shelf_id, manga_id, mode, added_at)
			SELECT user_id, shelf_id, ?2, mode, added_at FROM smart_shelf_override WHERE manga_id = ?1
			ON CONFLICT (user_id, shelf_id, manga_id) DO UPDATE SET
				mode = CASE WHEN 'exclude' IN (mode, excluded.mode) THEN 'exclude' ELSE mode END`,
		`DELETE FROM smart_shelf_override WHERE manga_id = ?1`,
	} {
		if _, err := tx.ExecContext(ctx, q, from, to); err != nil {
			return err
		}
	}
	if err := deleteMergedLibraryEntries(ctx, tx, from); err != nil {
		return err
	}
	for _, q := range []string{
		`INSERT OR IGNORE INTO manga_residue (user_id, manga_id, data)
			SELECT user_id, ?2, data FROM manga_residue WHERE manga_id = ?1`,
		`DELETE FROM manga_residue WHERE manga_id = ?1`,
		`INSERT OR IGNORE INTO mihon_orphan_history (user_id, manga_id, url, data)
			SELECT user_id, ?2, url, data FROM mihon_orphan_history WHERE manga_id = ?1`,
		`DELETE FROM mihon_orphan_history WHERE manga_id = ?1`,
		// The destination's own record on a tracker wins.
		`UPDATE OR IGNORE track SET manga_id = ?2 WHERE manga_id = ?1`,
		`DELETE FROM track WHERE manga_id = ?1`,
		`UPDATE OR IGNORE user_meta SET target_id = ?2 WHERE scope = 'manga' AND target_id = ?1`,
		`DELETE FROM user_meta WHERE scope = 'manga' AND target_id = ?1`,
		// Shared metadata: keep the destination's, fill its gaps.
		`UPDATE manga SET
			author = CASE WHEN manga.author = '' THEN f.author ELSE manga.author END,
			artist = CASE WHEN manga.artist = '' THEN f.artist ELSE manga.artist END,
			description = CASE WHEN manga.description = '' THEN f.description ELSE manga.description END,
			genres = CASE WHEN manga.genres = '[]' THEN f.genres ELSE manga.genres END,
			status = CASE WHEN manga.status = 0 THEN f.status ELSE manga.status END,
			thumbnail_url = CASE WHEN manga.thumbnail_url = '' THEN f.thumbnail_url ELSE manga.thumbnail_url END,
			web_url = CASE WHEN manga.web_url = '' THEN f.web_url ELSE manga.web_url END,
			initialized = max(manga.initialized, f.initialized),
			fetched_at = coalesce(max(manga.fetched_at, f.fetched_at), manga.fetched_at, f.fetched_at)
			FROM (SELECT * FROM manga WHERE id = ?1) AS f WHERE manga.id = ?2`,
		`DELETE FROM manga WHERE id = ?1`,
	} {
		if _, err := tx.ExecContext(ctx, q, from, to); err != nil {
			return err
		}
	}
	return nil
}

// deleteMergedLibraryEntries removes the merged source manga's library_entry
// rows without firing the syncyomi_unfavorite trigger. Temporarily clearing
// syncyomi.active for affected users inside the caller's writer transaction
// matches CommitSync and rolls back atomically on any error.
func deleteMergedLibraryEntries(ctx context.Context, tx *sql.Tx, mangaID int64) error {
	rows, err := tx.QueryContext(ctx, `UPDATE syncyomi SET active = 0
		WHERE active = 1 AND user_id IN (SELECT user_id FROM library_entry WHERE manga_id = ?)
		RETURNING user_id, scope`, mangaID)
	if err != nil {
		return err
	}
	type activeSync struct {
		userID int64
		scope  []byte
	}
	var suppressed []activeSync
	for rows.Next() {
		var s activeSync
		if err := rows.Scan(&s.userID, &s.scope); err != nil {
			rows.Close()
			return err
		}
		s.scope = bytes.Clone(s.scope)
		suppressed = append(suppressed, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM library_entry WHERE manga_id = ?`, mangaID); err != nil {
		return err
	}
	for _, s := range suppressed {
		if _, err := tx.ExecContext(ctx, `UPDATE syncyomi SET active = 1 WHERE user_id = ? AND scope = ?`, s.userID, s.scope); err != nil {
			return err
		}
	}
	return nil
}

// mergeWorkMembers folds work memberships for the same catalog manga.
// When both rows belong to works for a user, the destination's work wins.
func mergeWorkMembers(ctx context.Context, tx *sql.Tx, from, to int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT f.user_id, f.work_id, f.is_primary, coalesce(t.work_id, 0)
		FROM work_member f LEFT JOIN work_member t ON t.user_id = f.user_id AND t.manga_id = ?2
		WHERE f.manga_id = ?1`, from, to)
	if err != nil {
		return err
	}
	type membership struct {
		uid              model.UserID
		fromWork, toWork model.WorkID
		primary          bool
	}
	var members []membership
	for rows.Next() {
		var m membership
		if err := rows.Scan(&m.uid, &m.fromWork, &m.primary, &m.toWork); err != nil {
			rows.Close()
			return err
		}
		members = append(members, m)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, m := range members {
		if err := preserveCatalogMergeWorkMarks(ctx, tx, m.uid, model.MangaID(from), m.fromWork, m.toWork); err != nil {
			return err
		}
		if m.toWork == 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE work_member SET manga_id = ? WHERE user_id = ? AND manga_id = ?`,
				to, m.uid, from); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM work_member WHERE user_id = ? AND manga_id = ?`,
				m.uid, from); err != nil {
				return err
			}
			if m.primary {
				if m.fromWork == m.toWork {
					if _, err := tx.ExecContext(ctx, `UPDATE work_member SET is_primary = 1 WHERE user_id = ? AND manga_id = ?`,
						m.uid, to); err != nil {
						return err
					}
				} else {
					// Choose a deterministic replacement if the losing work retains members.
					if _, err := tx.ExecContext(ctx, `UPDATE work_member SET is_primary = 1
						WHERE user_id = ?1 AND manga_id = (
							SELECT min(manga_id) FROM work_member WHERE user_id = ?1 AND work_id = ?2)`,
						m.uid, m.fromWork); err != nil {
						return err
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM work WHERE user_id = ?1 AND id = ?2
				AND NOT EXISTS (SELECT 1 FROM work_member WHERE user_id = ?1 AND work_id = ?2)`,
				m.uid, m.fromWork); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work SET revision = revision + 1 WHERE user_id = ? AND id = ?`,
			m.uid, m.fromWork); err != nil {
			return err
		}
	}
	return nil
}

// remapSource moves every manga, Mihon alias and setting of source from to
// source to, merging manga whose URL to already has and keeping the
// settings to has, then deletes from. Only a source of the claiming plugin
// has settings to move: a released or foreign source has none.
// affected reports every active download chapter affected by chapter merges
// or whose in-flight download moved from source from to source to.
func remapSource(ctx context.Context, tx *sql.Tx, from, to int64) (moved, merged int, affected []model.ChapterID, err error) {
	inflightRows, err := tx.QueryContext(ctx, `SELECT d.chapter_id FROM download d
		JOIN chapter c ON c.id = d.chapter_id
		JOIN manga m ON m.id = c.manga_id
		WHERE m.source_id = ? AND d.state = 'downloading'`, from)
	if err != nil {
		return 0, 0, nil, err
	}
	for inflightRows.Next() {
		var cid model.ChapterID
		if err := inflightRows.Scan(&cid); err != nil {
			inflightRows.Close()
			return 0, 0, nil, err
		}
		affected = append(affected, cid)
	}
	if err := errors.Join(inflightRows.Err(), inflightRows.Close()); err != nil {
		return 0, 0, nil, err
	}

	rows, err := tx.QueryContext(ctx, `SELECT f.id, t.id FROM manga f
		LEFT JOIN manga t ON t.source_id = ?2 AND t.url = f.url WHERE f.source_id = ?1`, from, to)
	if err != nil {
		return 0, 0, nil, err
	}
	type pair struct {
		from int64
		to   sql.NullInt64
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.from, &p.to); err != nil {
			rows.Close()
			return 0, 0, nil, err
		}
		pairs = append(pairs, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, 0, nil, err
	}
	for _, p := range pairs {
		if p.to.Valid {
			if err := mergeMangaCollect(ctx, tx, p.from, p.to.Int64, &affected); err != nil {
				return 0, 0, nil, err
			}
			merged++
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE manga SET source_id = ? WHERE id = ?`, to, p.from); err != nil {
			return 0, 0, nil, err
		}
		moved++
	}
	for _, q := range []string{
		`UPDATE source_alias SET source_id = ?2 WHERE source_id = ?1`,
		`UPDATE OR IGNORE source_setting SET source_id = ?2 WHERE source_id = ?1`,
		`DELETE FROM source_setting WHERE source_id = ?1`,
		`DELETE FROM source WHERE id = ?1`,
	} {
		if _, err := tx.ExecContext(ctx, q, from, to); err != nil {
			return 0, 0, nil, err
		}
	}
	return moved, merged, uniqueChapterIDs(affected), nil
}

type syncAliasTarget struct {
	sourceID int64
	canonID  int64
	rule     string
}

// normalizeSyncStateForSources normalizes SyncYomi removal tombstones and
// persisted state keys referencing any non-canonical mihon_id across sourceIDs
// in a single pass over syncyomi_removal and syncyomi.state.
// For manga and history keys it is additive: old alias keys in syncyomi.state
// (and non-live removals) are retained alongside canonical keys so unfavoriting
// or clearing history on a claimed source still propagates deletions to old IDs
// on other devices, while stale removals for live library entries or live
// history are cleared.
func normalizeSyncStateForSources(ctx context.Context, tx *sql.Tx, sourceIDs []int64, droppedAliases map[int64]map[int64]string) error {
	if len(sourceIDs) == 0 {
		return nil
	}
	sourceSet := make(map[int64]struct{}, len(sourceIDs))
	for _, id := range sourceIDs {
		sourceSet[id] = struct{}{}
	}
	type aliasEntry struct {
		mihonID int64
		rule    string
	}
	bySource := make(map[int64][]aliasEntry, len(sourceIDs))
	aliasRows, err := tx.QueryContext(ctx, `SELECT source_id, mihon_id, chapter_url_rule FROM source_alias`)
	if err != nil {
		return err
	}
	for aliasRows.Next() {
		var srcID, mihonID int64
		var rule string
		if err := aliasRows.Scan(&srcID, &mihonID, &rule); err != nil {
			aliasRows.Close()
			return err
		}
		if _, ok := sourceSet[srcID]; ok {
			bySource[srcID] = append(bySource[srcID], aliasEntry{mihonID: mihonID, rule: rule})
		}
	}
	if err := errors.Join(aliasRows.Err(), aliasRows.Close()); err != nil {
		return err
	}

	canonToSource := map[int64]int64{}
	nonCanon := map[int64]syncAliasTarget{}
	for _, srcID := range sourceIDs {
		entries := bySource[srcID]
		var canonID int64
		hasCanon := false
		for _, e := range entries {
			if e.rule == "" && (!hasCanon || e.mihonID < canonID) {
				canonID = e.mihonID
				hasCanon = true
			}
		}
		if !hasCanon {
			continue
		}
		hasNonCanon := false
		for _, e := range entries {
			if e.mihonID != canonID {
				nonCanon[e.mihonID] = syncAliasTarget{sourceID: srcID, canonID: canonID, rule: e.rule}
				hasNonCanon = true
			}
		}
		for id, rule := range droppedAliases[srcID] {
			if id != canonID {
				if _, exists := nonCanon[id]; !exists {
					nonCanon[id] = syncAliasTarget{sourceID: srcID, canonID: canonID, rule: rule}
				}
				hasNonCanon = true
			}
		}
		if hasNonCanon {
			canonToSource[canonID] = srcID
		}
	}
	if len(nonCanon) == 0 {
		return nil
	}

	if err := normalizeSyncRemovals(ctx, tx, canonToSource, nonCanon); err != nil {
		return err
	}
	return normalizeSyncIndex(ctx, tx, nonCanon)
}

func parseSyncEntityKey(rawKey string, hasChild bool) (srcID int64, mangaURL, chapterURL string, ok bool) {
	mPart := rawKey
	if hasChild {
		var found bool
		mPart, chapterURL, found = strings.Cut(rawKey, "\x1f")
		if !found {
			return 0, "", "", false
		}
	}
	srcStr, mURL, found := strings.Cut(mPart, "|")
	if !found {
		return 0, "", "", false
	}
	id, err := strconv.ParseInt(srcStr, 10, 64)
	if err != nil {
		return 0, "", "", false
	}
	return id, mURL, chapterURL, true
}

func parseSyncEntitySourceID(rawKey string, hasChild bool) (int64, bool) {
	srcStr, rest, found := strings.Cut(rawKey, "|")
	if !found {
		return 0, false
	}
	id, err := strconv.ParseInt(srcStr, 10, 64)
	if err != nil {
		return 0, false
	}
	if hasChild && !strings.Contains(rest, "\x1f") {
		return 0, false
	}
	return id, true
}

func normalizeSyncRemovals(ctx context.Context, tx *sql.Tx, canonToSource map[int64]int64, nonCanon map[int64]syncAliasTarget) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, user_id, scope, kind, key, at FROM syncyomi_removal WHERE kind IN ('manga', 'history') ORDER BY id`)
	if err != nil {
		return err
	}
	type removalRow struct {
		id     int64
		userID model.UserID
		scope  []byte
		kind   string
		key    string
		at     int64
	}
	var pending []removalRow
	for rows.Next() {
		var r removalRow
		if err := rows.Scan(&r.id, &r.userID, &r.scope, &r.kind, &r.key, &r.at); err != nil {
			rows.Close()
			return err
		}
		r.scope = bytes.Clone(r.scope)
		pending = append(pending, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}

	type groupKey struct {
		userID model.UserID
		scope  string
		kind   string
		key    string
	}
	type keepRow struct {
		id        int64
		origKey   string
		targetKey string
		origAt    int64
		maxAt     int64
	}
	type supplementRow struct {
		userID model.UserID
		scope  []byte
		kind   string
		key    string
		at     int64
	}
	kept := map[groupKey]*keepRow{}
	var keepOrder []groupKey
	var deleteIDs []int64
	canonNeed := map[groupKey]*supplementRow{}
	var canonNeedOrder []groupKey

	for _, r := range pending {
		hasChild := r.kind == "history"
		srcID, mURL, cURL, ok := parseSyncEntityKey(r.key, hasChild)
		if !ok {
			continue
		}
		target, isNonCanon := nonCanon[srcID]
		if !isNonCanon {
			sourceID, isCanon := canonToSource[srcID]
			if !isCanon {
				continue
			}
			target = syncAliasTarget{sourceID: sourceID, canonID: srcID}
		}
		canonKey := r.key
		canonChapterURL := cURL
		if isNonCanon {
			mk := mangaKey(mihon.Manga{Source: target.canonID, URL: mURL})
			if hasChild {
				canonChapterURL = chapteralias.Canonical(target.rule, mURL, cURL)
				canonKey = childKey(mk, canonChapterURL)
			} else {
				canonKey = mk
			}
		}

		var live bool
		if r.kind == "manga" {
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM library_entry l
				JOIN manga m ON m.id = l.manga_id
				WHERE l.user_id = ? AND m.source_id = ? AND m.url = ?
			)`, r.userID, target.sourceID, mURL).Scan(&live)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM chapter_state s
				JOIN chapter c ON c.id = s.chapter_id
				JOIN manga m ON m.id = c.manga_id
				WHERE s.user_id = ? AND m.source_id = ? AND m.url = ? AND c.url = ? AND s.last_read_at IS NOT NULL
			)`, r.userID, target.sourceID, mURL, canonChapterURL).Scan(&live)
		}
		if err != nil {
			return err
		}
		if live {
			deleteIDs = append(deleteIDs, r.id)
			continue
		}

		// For manga and history removals where the item is no longer live,
		// keep the old alias removal so other devices still receive deletions
		// for the old ID, and also ensure a canonical removal exists.
		targetKey := r.key
		if isNonCanon {
			cgk := groupKey{userID: r.userID, scope: string(r.scope), kind: r.kind, key: canonKey}
			if need, exists := canonNeed[cgk]; exists {
				if r.at > need.at {
					need.at = r.at
				}
			} else {
				canonNeed[cgk] = &supplementRow{
					userID: r.userID,
					scope:  r.scope,
					kind:   r.kind,
					key:    canonKey,
					at:     r.at,
				}
				canonNeedOrder = append(canonNeedOrder, cgk)
			}
		}

		gk := groupKey{userID: r.userID, scope: string(r.scope), kind: r.kind, key: targetKey}
		if cur, exists := kept[gk]; exists {
			if r.at > cur.maxAt {
				cur.maxAt = r.at
			}
			deleteIDs = append(deleteIDs, r.id)
			continue
		}
		kept[gk] = &keepRow{
			id:        r.id,
			origKey:   r.key,
			targetKey: targetKey,
			origAt:    r.at,
			maxAt:     r.at,
		}
		keepOrder = append(keepOrder, gk)
	}

	var inserts []*supplementRow
	for _, cgk := range canonNeedOrder {
		need := canonNeed[cgk]
		if cur, exists := kept[cgk]; exists {
			if need.at > cur.maxAt {
				cur.maxAt = need.at
			}
			continue
		}
		inserts = append(inserts, need)
	}

	for _, id := range deleteIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM syncyomi_removal WHERE id = ?`, id); err != nil {
			return err
		}
	}
	for _, gk := range keepOrder {
		cur := kept[gk]
		if cur.targetKey == cur.origKey && cur.maxAt == cur.origAt {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE syncyomi_removal SET key = ?, at = ? WHERE id = ?`, cur.targetKey, cur.maxAt, cur.id); err != nil {
			return err
		}
	}
	for _, ins := range inserts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO syncyomi_removal(user_id, scope, kind, key, at) VALUES(?, ?, ?, ?, ?)`, ins.userID, ins.scope, ins.kind, ins.key, ins.at); err != nil {
			return err
		}
	}
	return nil
}

func normalizeSyncIndex(ctx context.Context, tx *sql.Tx, nonCanon map[int64]syncAliasTarget) error {
	rows, err := tx.QueryContext(ctx, `SELECT user_id, scope, state FROM syncyomi WHERE state IS NOT NULL AND length(state) > 0`)
	if err != nil {
		return err
	}
	type stateUpdate struct {
		userID model.UserID
		scope  []byte
		data   []byte
	}
	var updates []stateUpdate
	for rows.Next() {
		var userID model.UserID
		var scope, rawState []byte
		if err := rows.Scan(&userID, &scope, &rawState); err != nil {
			rows.Close()
			return err
		}
		var idx syncIndex
		if err := json.Unmarshal(rawState, &idx); err != nil {
			rows.Close()
			return err
		}
		var affected []string
		for k := range idx {
			if len(k) < 2 || (k[0] != 'm' && k[0] != 'c' && k[0] != 'h') {
				continue
			}
			srcID, ok := parseSyncEntitySourceID(k[1:], k[0] != 'm')
			if !ok {
				continue
			}
			if _, isNonCanon := nonCanon[srcID]; isNonCanon {
				affected = append(affected, k)
			}
		}
		if len(affected) == 0 {
			continue
		}
		slices.Sort(affected)
		changed := false
		for _, oldKey := range affected {
			prefix := oldKey[0]
			hasChild := prefix != 'm'
			srcID, mURL, cURL, _ := parseSyncEntityKey(oldKey[1:], hasChild)
			target := nonCanon[srcID]
			incoming := idx[oldKey]
			if prefix == 'c' {
				delete(idx, oldKey)
				changed = true
				if incoming.Version == 0 && incoming.Modified == 0 && !incoming.Deleted {
					// An untouched catalog chapter under an old alias has no personal
					// state; omit it so SyncRound.build treats it as unknown (Version 0)
					// and it never disturbs an existing canonical stamp.
					continue
				}
			}
			mk := mangaKey(mihon.Manga{Source: target.canonID, URL: mURL})
			var newKey string
			if hasChild {
				newKey = string(prefix) + childKey(mk, chapteralias.Canonical(target.rule, mURL, cURL))
			} else {
				newKey = string(prefix) + mk
			}
			if existing, exists := idx[newKey]; exists {
				merged := mergeSyncStamp(existing, incoming)
				if merged != existing {
					idx[newKey] = merged
					changed = true
				}
			} else {
				// The remote server has not acknowledged newKey yet. Keep its
				// Value, Version, and Modified intact so an unmodified local
				// entity does not spuriously bump Version/Modified and overwrite
				// winning remote state, while marking Emit so the next sync
				// still publishes newKey.
				incoming.Emit = true
				idx[newKey] = incoming
				changed = true
			}
		}
		if !changed {
			continue
		}
		data, err := json.Marshal(idx)
		if err != nil {
			rows.Close()
			return err
		}
		if bytes.Equal(data, rawState) {
			continue
		}
		updates = append(updates, stateUpdate{
			userID: userID,
			scope:  bytes.Clone(scope),
			data:   data,
		})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE syncyomi SET state = ? WHERE user_id = ? AND scope = ?`, u.data, u.userID, u.scope); err != nil {
			return err
		}
	}
	return nil
}

func mergeSyncStamp(existing, incoming syncStamp) syncStamp {
	if existing.Deleted != incoming.Deleted {
		// Preserve the higher version/modified floor from both sides and clear
		// Value so the next sync round re-emits the surviving local state.
		return syncStamp{
			Version:  max(existing.Version, incoming.Version),
			Modified: max(existing.Modified, incoming.Modified),
		}
	}
	if c := cmp.Or(cmp.Compare(existing.Version, incoming.Version), cmp.Compare(existing.Modified, incoming.Modified)); c != 0 {
		if c > 0 {
			existing.Modified = max(existing.Modified, incoming.Modified)
			return existing
		}
		// Incoming alias has a higher version/modified than the canonical key:
		// adopt the version floor and clear Value so the next sync emits newKey.
		return syncStamp{
			Version:  max(existing.Version, incoming.Version),
			Modified: max(existing.Modified, incoming.Modified),
			Deleted:  incoming.Deleted,
		}
	}
	if existing.Value == incoming.Value {
		return existing
	}
	return syncStamp{
		Version:  existing.Version,
		Modified: existing.Modified,
		Deleted:  existing.Deleted,
	}
}

func uniqueChapterIDs(ids []model.ChapterID) []model.ChapterID {
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func preserveCatalogMergeWorkMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, manga model.MangaID, from, to model.WorkID) error {
	work, err := getWork(ctx, tx, uid, "w.id = ?2", from)
	if err != nil {
		return err
	}
	if to != 0 && from != to && len(work.MangaIDs) == 1 {
		target, err := getWork(ctx, tx, uid, "w.id = ?2", to)
		if err != nil {
			return err
		}
		return mergeWorkMarks(ctx, tx, uid, target, work, false)
	}
	if err := deleteGlobalMark(ctx, tx, uid, workLinkKey(from)); err != nil {
		return err
	}
	meta, err := globalMarks(ctx, tx, uid)
	if err != nil {
		return err
	}
	values, err := ensureWorkMarks(ctx, tx, uid, work, meta)
	if err != nil || to == 0 || from == to {
		return err
	}
	// The manga leaves for another work and takes its preset memberships
	// along; the rest of this work keeps the marks.
	remaining := slices.DeleteFunc(slices.Clone(work.MangaIDs), func(id model.MangaID) bool { return id == manga })
	return keepWorkPresetMarks(ctx, tx, uid, remaining, values)
}

func userIDSet(ctx context.Context, tx *sql.Tx, query string, args ...any) (map[model.UserID]bool, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[model.UserID]bool{}
	for rows.Next() {
		var uid model.UserID
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out[uid] = true
	}
	return out, rows.Err()
}

// mergeLegacyWorkMarks moves the personal marks clients keep in global
// meta under from's ID onto to, combined with to's own as works combine
// them. grouped holds the users with from in a work before the merge:
// that work's record already holds its marks. For the others, a to in a
// work takes from's marks the way SaveWork takes an added member's.
func mergeLegacyWorkMarks(ctx context.Context, tx *sql.Tx, from, to model.MangaID, grouped map[model.UserID]bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT user_id, key FROM user_meta
		WHERE scope = 'global' AND target_id = 0 AND key GLOB 'sukimi.*' AND key NOT GLOB 'sukimi.work.*'`)
	if err != nil {
		return err
	}
	users := map[model.UserID]bool{}
	for rows.Next() {
		var uid model.UserID
		var key string
		if err := rows.Scan(&uid, &key); err != nil {
			rows.Close()
			return err
		}
		if _, id, ok := parseLegacyWorkMarkKey(key); ok && id == from {
			users[uid] = true
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for uid := range users {
		meta, err := globalMarks(ctx, tx, uid)
		if err != nil {
			return err
		}
		moved := fuseLegacyWorkMarks([]model.MangaID{from}, meta)
		kept := fuseLegacyWorkMarks([]model.MangaID{to}, meta)
		// A work without a record takes its marks from its members; read
		// them before from's keys land on to.
		var work Work
		var values workMarkValues
		if !grouped[uid] {
			work, err = workForManga(ctx, tx, uid, to)
			switch {
			case errors.Is(err, model.ErrNotFound):
				work = Work{}
			case err != nil:
				return err
			default:
				if values, err = ensureWorkMarks(ctx, tx, uid, work, meta); err != nil {
					return err
				}
			}
		}
		for _, feature := range workMarkFeatures {
			// Favorite and later are preset memberships, which the category
			// merge below moves; only a stray legacy key of from goes here.
			if isPresetMark(feature) {
				if err := deleteGlobalMark(ctx, tx, uid, legacyWorkMarkKey(feature, from)); err != nil {
					return err
				}
				continue
			}
			if err := setLegacyWorkMark(ctx, tx, uid, from, feature, "", meta); err != nil {
				return err
			}
			value, ok := moved[feature]
			if !ok {
				continue
			}
			if current, ok := kept[feature]; ok {
				both := workMarkValues{feature: current}
				mergeWorkMarkValues(both, workMarkValues{feature: value})
				value = both[feature]
			}
			if err := setLegacyWorkMark(ctx, tx, uid, to, feature, value, meta); err != nil {
				return err
			}
		}
		if work.ID == 0 {
			continue
		}
		changed := false
		for feature, value := range moved {
			if isPresetMark(feature) {
				continue
			}
			if feature == "nsfw" {
				if value == "1" && values["nsfw"] != "1" {
					values["nsfw"] = "1"
					changed = true
				}
				continue
			}
			if _, set := values[feature]; !set {
				values[feature] = value
				changed = true
			}
		}
		if !changed {
			continue
		}
		if err := deleteGlobalMark(ctx, tx, uid, workLinkKey(work.ID)); err != nil {
			return err
		}
		if err := putWorkMarkValues(ctx, tx, uid, work.ID, values); err != nil {
			return err
		}
	}
	return nil
}
