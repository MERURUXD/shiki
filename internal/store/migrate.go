package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/MERURUXD/shiki/internal/model"
)

// MigrateResult reports a migration of one user's data between manga.
type MigrateResult struct {
	// Matched counts target chapters that took over the data of an old
	// chapter with the same number.
	Matched int
	// MarkedRead counts target chapters without a match that were marked
	// read because an old chapter with a higher number was read.
	MarkedRead int
	// Unmatched counts old chapters with data that no active target chapter
	// has the number of.
	Unmatched int
}

// CheckWorkMigration checks work membership before the caller refreshes
// the target. MigrateManga repeats the same check inside its transaction.
func (db *DB) CheckWorkMigration(ctx context.Context, uid model.UserID, from, to model.MangaID) error {
	return checkWorkMigration(ctx, db.r, uid, from, to)
}

func checkWorkMigration(ctx context.Context, q querier, uid model.UserID, from, to model.MangaID) error {
	var grouped bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM work_member WHERE user_id = ? AND manga_id IN (?, ?))`, uid, from, to).Scan(&grouped)
	if err == nil && grouped {
		return fmt.Errorf("%w: switch the work's primary manga or unlink the manga before migrating", model.ErrConflict)
	}
	return err
}

// MigrateManga copies a user's data on manga from to manga to, as when
// the user moves a series to another source. The old manga keeps its state
// for the user, so a migration can be redone or undone by hand. Only with
// removeOld does from leave the library, and its matched chapters leave
// history, which would otherwise list them twice: their last read times,
// now on the target, are forgotten. Read, page, bookmarks and backup fields
// stay, and unmatched chapters keep their history.
//
// Only active target chapters are eligible for matching or marking read.
// Chapters match by number, never by an unknown (negative) one. A matched
// target chapter takes read and bookmark (or), page and last read time
// (max), chapter meta and backup residue it does not have yet; unmatched
// target chapters up to the highest number read are marked read, unless
// the old manga has that number too and the user left it unread. Reading
// events move to the matched chapter so that statistics count them once.
// The target joins the library, in from's categories, with the date of the
// migration, so its chapters do not show as updates. Running it twice
// changes nothing more.
func (db *DB) MigrateManga(ctx context.Context, uid model.UserID, from, to model.MangaID, removeOld bool) (MigrateResult, error) {
	if from == to {
		return MigrateResult{}, fmt.Errorf("%w: migrating a manga to itself", model.ErrInvalid)
	}
	var res MigrateResult
	err := db.tx(ctx, func(tx *sql.Tx) error {
		res = MigrateResult{}
		if err := checkWorkMigration(ctx, tx, uid, from, to); err != nil {
			return err
		}
		old, err := numberedChapters(ctx, tx, uid, from, false)
		if err != nil {
			return err
		}
		target, err := numberedChapters(ctx, tx, uid, to, true)
		if err != nil {
			return err
		}
		if len(target) == 0 {
			return fmt.Errorf("%w: manga %d has no chapters to migrate to", model.ErrInvalid, to)
		}
		byNumber := map[float64][]migrChapter{} // old chapters with data
		known := map[float64]bool{}             // every old number, with data or not
		maxRead := -1.0
		for _, c := range old {
			known[c.number] = true
			if c.number >= 0 && c.hasData {
				byNumber[c.number] = append(byNumber[c.number], c)
			}
			if c.read && c.number > maxRead {
				maxRead = c.number
			}
		}
		t := now()
		taken := map[float64]bool{}
		type move struct{ from, to int64 }
		var moved []move // old chapters and the target chapter that took their data
		for _, c := range target {
			if c.number < 0 {
				continue
			}
			matches := byNumber[c.number]
			if len(matches) == 0 {
				// A chapter the old manga has but the user skipped stays
				// unread; only chapters it never had are filled in.
				if !known[c.number] && c.number <= maxRead && !c.read {
					if _, err := tx.ExecContext(ctx, `INSERT INTO chapter_state (user_id, chapter_id, read, updated_at) VALUES (?1, ?2, 1, ?3)
						ON CONFLICT (user_id, chapter_id) DO UPDATE SET read = 1, updated_at = ?3`, uid, c.id, t); err != nil {
						return err
					}
					res.MarkedRead++
				}
				continue
			}
			taken[c.number] = true
			var otherSources []int64
			for _, o := range matches[1:] {
				otherSources = append(otherSources, o.id)
			}
			if err := copyChapterData(ctx, tx, uid, matches[0].id, c.id, otherSources...); err != nil {
				return err
			}
			for _, o := range matches {
				moved = append(moved, move{o.id, c.id})
			}
			res.Matched++
		}
		for _, o := range old {
			if o.hasData && !taken[o.number] {
				res.Unmatched++
			}
		}
		for _, q := range []string{
			`INSERT OR IGNORE INTO user_meta (user_id, scope, target_id, key, value)
				SELECT user_id, scope, ?3, key, value FROM user_meta WHERE user_id = ?1 AND scope = 'manga' AND target_id = ?2`,
			`INSERT OR IGNORE INTO manga_residue (user_id, manga_id, data)
				SELECT user_id, ?3, data FROM manga_residue WHERE user_id = ?1 AND manga_id = ?2`,
			`INSERT OR IGNORE INTO mihon_orphan_history (user_id, manga_id, url, data)
				SELECT user_id, ?3, url, data FROM mihon_orphan_history WHERE user_id = ?1 AND manga_id = ?2`,
			copyTracks,
			`INSERT INTO library_entry (user_id, manga_id, added_at) VALUES (?1, ?3, ?4) ON CONFLICT DO NOTHING`,
			`INSERT INTO category_manga (user_id, category_id, manga_id, added_at)
				SELECT user_id, category_id, ?3, added_at FROM category_manga WHERE user_id = ?1 AND manga_id = ?2
				ON CONFLICT (user_id, category_id, manga_id) DO UPDATE SET added_at = ` + mergedJoinTime,
			`INSERT INTO category_manga (user_id, category_id, manga_id, added_at)
				SELECT user_id, category_id, ?3, added_at FROM category_external_manga WHERE user_id = ?1 AND manga_id = ?2
				ON CONFLICT (user_id, category_id, manga_id) DO UPDATE SET added_at = ` + mergedJoinTime,
			// An exclude on either side wins, as it does within a work.
			`INSERT INTO smart_shelf_override (user_id, shelf_id, manga_id, mode, added_at)
				SELECT user_id, shelf_id, ?3, mode, added_at FROM smart_shelf_override WHERE user_id = ?1 AND manga_id = ?2
				ON CONFLICT (user_id, shelf_id, manga_id) DO UPDATE SET
					mode = CASE WHEN 'exclude' IN (mode, excluded.mode) THEN 'exclude' ELSE mode END`,
		} {
			if _, err := tx.ExecContext(ctx, q, uid, from, to, t); err != nil {
				return err
			}
		}
		if err := migrateLegacyWorkMarks(ctx, tx, uid, from, to, removeOld); err != nil {
			return err
		}
		if removeOld {
			if _, err := tx.ExecContext(ctx, `DELETE FROM library_entry WHERE user_id = ? AND manga_id = ?`, uid, from); err != nil {
				return err
			}
			// Clear both pre-existing outside-library memberships and any rows
			// category_internal_to_external just wrote back when library_entry was deleted.
			if _, err := tx.ExecContext(ctx, `DELETE FROM category_external_manga WHERE user_id = ? AND manga_id = ?`, uid, from); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM smart_shelf_override WHERE user_id = ? AND manga_id = ?`, uid, from); err != nil {
				return err
			}
			cleared := map[int64]bool{}
			for _, m := range moved {
				if cleared[m.from] {
					continue
				}
				res, err := tx.ExecContext(ctx, `UPDATE chapter_state SET last_read_at = NULL, updated_at = ?3
					WHERE user_id = ?1 AND chapter_id = ?2 AND last_read_at IS NOT NULL`, uid, m.from, t)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				cleared[m.from] = n > 0
			}
			// Every target an old chapter went to takes the same time
			// (one old chapter may go to several, such as scanlator
			// versions), so a repeated migration copying the old state
			// over changes nothing.
			for _, m := range moved {
				if !cleared[m.from] {
					continue
				}
				if _, err := tx.ExecContext(ctx, `UPDATE chapter_state SET updated_at = max(updated_at, ?3)
					WHERE user_id = ?1 AND chapter_id = ?2`, uid, m.to, t); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return res, err
}

// migrateLegacyWorkMarks merges the user's standalone work marks from from
// onto to inside the migration transaction. When removeOld is set, it clears
// from's favorite, later, and tags marks while preserving from's nsfw mark so
// that browse/search results still mask its cover.
func migrateLegacyWorkMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, from, to model.MangaID, removeOld bool) error {
	meta, err := globalMarks(ctx, tx, uid)
	if err != nil {
		return err
	}
	moved := fuseLegacyWorkMarks([]model.MangaID{from}, meta)
	kept := fuseLegacyWorkMarks([]model.MangaID{to}, meta)
	for _, feature := range workMarkFeatures {
		if value, ok := moved[feature]; ok {
			if current, ok := kept[feature]; ok {
				both := workMarkValues{feature: current}
				mergeWorkMarkValues(both, workMarkValues{feature: value})
				value = both[feature]
			}
			if err := setLegacyWorkMark(ctx, tx, uid, to, feature, value, meta); err != nil {
				return err
			}
		}
		if removeOld && feature != "nsfw" {
			if err := setLegacyWorkMark(ctx, tx, uid, from, feature, "", meta); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyChapterData merges one user's data from the matching chapters into to.
func copyChapterData(ctx context.Context, tx *sql.Tx, uid model.UserID, from, to int64, otherSources ...int64) error {
	chapters := append([]int64{from}, otherSources...)
	for _, chapter := range chapters {
		if err := copyBookmarkPages(ctx, tx, &uid, chapter, to); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`INSERT INTO chapter_state (user_id, chapter_id, read, bookmarked, last_page, last_read_at, updated_at, residue, history_residue)
			SELECT user_id, ?3, read, bookmarked, last_page, last_read_at, updated_at, residue, history_residue
			FROM chapter_state WHERE user_id = ?1 AND chapter_id = ?2
			ON CONFLICT (user_id, chapter_id) DO UPDATE SET
				read = max(read, excluded.read),
				bookmarked = max(bookmarked, excluded.bookmarked),
				last_page = max(last_page, excluded.last_page),
				last_read_at = coalesce(max(last_read_at, excluded.last_read_at), last_read_at, excluded.last_read_at),
				residue = coalesce(residue, excluded.residue),
				history_residue = coalesce(history_residue, excluded.history_residue),
				updated_at = max(updated_at, excluded.updated_at)`,
		`INSERT OR IGNORE INTO user_meta (user_id, scope, target_id, key, value)
			SELECT user_id, scope, ?3, key, value FROM user_meta WHERE user_id = ?1 AND scope = 'chapter' AND target_id = ?2`,
	} {
		for _, chapter := range chapters {
			if _, err := tx.ExecContext(ctx, q, uid, chapter, to); err != nil {
				return err
			}
		}
	}
	return moveReadingEvents(ctx, tx, &uid, to, chapters...)
}

type migrChapter struct {
	id      int64
	number  float64
	read    bool
	hasData bool // the user's state, chapter meta or reading events
}

// numberedChapters lists a manga's chapters with the user's read flag. It
// fails with ErrNotFound for an unknown manga.
func numberedChapters(ctx context.Context, tx *sql.Tx, uid model.UserID, manga model.MangaID, activeOnly bool) ([]migrChapter, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM manga WHERE id = ?)`, manga).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: manga %d", model.ErrNotFound, manga)
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.number, coalesce(s.read, 0),
			s.chapter_id IS NOT NULL
			OR EXISTS (SELECT 1 FROM user_meta u WHERE u.user_id = ?1 AND u.scope = 'chapter' AND u.target_id = c.id)
			OR EXISTS (SELECT 1 FROM read_event e WHERE e.user_id = ?1 AND e.chapter_id = c.id)
		FROM chapter c LEFT JOIN chapter_state s ON s.user_id = ?1 AND s.chapter_id = c.id
		WHERE c.manga_id = ?2 AND (NOT ?3 OR c.missing_since IS NULL)
		ORDER BY c.id`, uid, manga, activeOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []migrChapter
	for rows.Next() {
		var c migrChapter
		if err := rows.Scan(&c.id, &c.number, &c.read, &c.hasData); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
