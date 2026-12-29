package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/MERURUXD/shiki/internal/chapteralias"
	"github.com/MERURUXD/shiki/internal/model"
)

// ResolveMihonBackupSource returns the backup dialect in the same transaction
// that resolves or creates the source. A foreign source has no rule.
func (db *DB) ResolveMihonBackupSource(ctx context.Context, mihonID int64, name string) (model.SourceID, string, error) {
	var id model.SourceID
	var rule string
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if id, err = resolveMihonSource(ctx, tx, mihonID, name); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT chapter_url_rule FROM source_alias WHERE mihon_id = ?`, mihonID).Scan(&rule)
	})
	return id, rule, err
}

func normalizeLegacyChapterURLs(ctx context.Context, tx *sql.Tx, sourceID int64, rule string) ([]model.ChapterID, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.id, m.id, m.url, c.url, c.missing_since IS NULL
		FROM manga m JOIN chapter c ON c.manga_id = m.id
		WHERE m.source_id = ? AND c.url LIKE '/comic/%' ORDER BY c.id`, sourceID)
	if err != nil {
		return nil, err
	}
	type rewrite struct {
		chapter, manga int64
		url            string
		active         bool
	}
	var rewrites []rewrite
	for rows.Next() {
		var r rewrite
		var mangaURL, chapterURL string
		if err := rows.Scan(&r.chapter, &r.manga, &mangaURL, &chapterURL, &r.active); err != nil {
			rows.Close()
			return nil, err
		}
		if r.url = chapteralias.Canonical(rule, mangaURL, chapterURL); r.url != chapterURL {
			rewrites = append(rewrites, r)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var affected []model.ChapterID
	for _, r := range rewrites {
		var dest int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM chapter WHERE manga_id = ? AND url = ?`, r.manga, r.url).Scan(&dest)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `UPDATE chapter SET url = ? WHERE id = ?`, r.url, r.chapter)
		case err == nil:
			if err = mergeChapterCollect(ctx, tx, r.chapter, dest, &affected); err != nil {
				return nil, err
			}
			if r.active {
				if _, err = tx.ExecContext(ctx, `UPDATE chapter SET missing_since = NULL WHERE id = ?`, dest); err != nil {
					return nil, err
				}
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM chapter WHERE id = ?`, r.chapter)
		}
		if err != nil {
			return nil, err
		}
	}
	return uniqueChapterIDs(affected), nil
}
