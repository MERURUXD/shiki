package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/MERURUXD/shiki/internal/model"
)

const pageBookmarkMetaKey = "sukimi.pageBookmarks"

// Match Sukimi's ParsePageBookmarks, including Unicode whitespace and ASCII digits only.
func bookmarkPagesJSON(value string) string {
	pages := []int{}
	for part := range strings.SplitSeq(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" || strings.IndexFunc(part, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			continue
		}
		if p, err := strconv.Atoi(part); err == nil {
			pages = append(pages, p)
		}
	}
	slices.Sort(pages)
	data, _ := json.Marshal(slices.Compact(pages))
	return string(data)
}

func backfillPageBookmarks(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT user_id, target_id, value FROM user_meta WHERE scope = 'chapter' AND key = ?`, pageBookmarkMetaKey)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var uid model.UserID
		var cid int64
		var raw string
		if err := rows.Scan(&uid, &cid, &raw); err != nil {
			return err
		}
		if err := addBookmarkPages(ctx, tx, uid, cid, bookmarkPagesJSON(raw), 0); err != nil {
			return err
		}
	}
	return rows.Err()
}

func addBookmarkPages(ctx context.Context, tx *sql.Tx, uid model.UserID, cid int64, pages string, stamp int64) error {
	if pages == "[]" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO page_bookmark(user_id, chapter_id, page, created_at)
		SELECT ?1, ?2, value, ?3 FROM json_each(?4)
		WHERE value NOT IN (SELECT page FROM page_bookmark WHERE user_id = ?1 AND chapter_id = ?2)`, uid, cid, stamp, pages)
	return err
}

func replaceBookmarkPages(ctx context.Context, tx *sql.Tx, uid model.UserID, cid int64, raw string) error {
	pages := bookmarkPagesJSON(raw)
	if _, err := tx.ExecContext(ctx, `DELETE FROM page_bookmark WHERE user_id = ? AND chapter_id = ?
		AND page NOT IN (SELECT value FROM json_each(?))`, uid, cid, pages); err != nil {
		return err
	}
	return addBookmarkPages(ctx, tx, uid, cid, pages, now())
}

// Preserve the incoming CSV verbatim unless two different values need merging.
const mergeBookmarkCSV = ` ON CONFLICT(user_id, scope, target_id, key) DO UPDATE SET value = coalesce(
		(SELECT group_concat(page ORDER BY page) FROM page_bookmark
		WHERE user_id = excluded.user_id AND chapter_id = excluded.target_id), user_meta.value)
		WHERE user_meta.value <> excluded.value`

func restoreBookmarkPages(ctx context.Context, tx *sql.Tx, uid model.UserID, cid int64, raw string) error {
	if err := addBookmarkPages(ctx, tx, uid, cid, bookmarkPagesJSON(raw), 0); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO user_meta(user_id, scope, target_id, key, value)
		VALUES (?, 'chapter', ?, ?, ?)`+mergeBookmarkCSV, uid, cid, pageBookmarkMetaKey, raw)
	return err
}

// restoreNumberedBookmarks adds a backup's pages to one of Suwayomi's
// per-account bookmark keys. The bare key's pages add up on import, and this
// one must not fall behind it: an export hands it back to Suwayomi. It
// reports false, and writes nothing, when the user has a value and either is
// not a plain page list: merging would lose what it cannot read.
func restoreNumberedBookmarks(ctx context.Context, tx *sql.Tx, uid model.UserID, cid int64, key, raw string) (bool, error) {
	var stored string
	err := tx.QueryRowContext(ctx, `SELECT value FROM user_meta
		WHERE user_id = ? AND scope = 'chapter' AND target_id = ? AND key = ?`, uid, cid, key).Scan(&stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	default:
		both := stored + "," + raw
		if strings.IndexFunc(both, func(r rune) bool { return r != ',' && (r < '0' || r > '9') && !unicode.IsSpace(r) }) >= 0 {
			return false, nil
		}
		pages := bookmarkPagesJSON(both)
		if pages == bookmarkPagesJSON(stored) {
			return true, nil
		}
		raw = strings.Trim(pages, "[]")
	}
	_, err = tx.ExecContext(ctx, upsertMetaSQL, uid, model.MetaChapter, cid, key, raw)
	return true, err
}

// A source migration copies one user's rows. A catalog merge moves every user's rows.
func copyBookmarkPages(ctx context.Context, tx *sql.Tx, uid *model.UserID, from, to int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO page_bookmark(user_id, chapter_id, page, created_at)
		SELECT user_id, ?2, page, created_at FROM page_bookmark WHERE chapter_id = ?1 AND (?3 IS NULL OR user_id = ?3)
		ON CONFLICT(user_id, chapter_id, page) DO UPDATE SET created_at = excluded.created_at
		WHERE page_bookmark.created_at = 0 AND excluded.created_at > 0`, from, to, uid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO user_meta(user_id, scope, target_id, key, value)
		SELECT user_id, scope, ?2, key, value FROM user_meta
		WHERE target_id = ?1 AND scope = 'chapter' AND key = ?4 AND (?3 IS NULL OR user_id = ?3)`+mergeBookmarkCSV, from, to, uid, pageBookmarkMetaKey)
	return err
}
