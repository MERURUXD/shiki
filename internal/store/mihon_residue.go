package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/MERURUXD/shiki/internal/model"
)

type MihonSourceResidue struct {
	ID   int64
	Name string
	Data []byte
}

// ImportMihonSourceResidue replaces nonempty records by their original Mihon
// IDs, leaving other sources in the user's previous imports in place.
func (db *DB) ImportMihonSourceResidue(ctx context.Context, uid model.UserID, sources []MihonSourceResidue, limit int) error {
	if len(sources) == 0 {
		return nil
	}
	return db.tx(ctx, func(tx *sql.Tx) error {
		for _, s := range sources {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mihon_source_residue (user_id, mihon_id, name, data) VALUES (?, ?, ?, ?)
				ON CONFLICT DO UPDATE SET name = excluded.name, data = excluded.data`, uid, s.ID, s.Name, s.Data); err != nil {
				return err
			}
		}
		// Charge the decoded entry as well as its variable-length data.
		var size int64
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(length(data) + length(CAST(name AS BLOB)) + 64), 0)
			FROM mihon_source_residue WHERE user_id = ?`, uid).Scan(&size); err != nil {
			return err
		}
		if size > int64(limit) {
			return fmt.Errorf("%w: retained Mihon source entries exceed %d bytes", model.ErrInvalid, limit)
		}
		return nil
	})
}

func exportMihonSourceResidue(ctx context.Context, q querier, uid model.UserID) ([]MihonSourceResidue, error) {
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
		out = append(out, source)
	}
	return out, rows.Err()
}

func exportMihonOrphanHistory(ctx context.Context, q querier, uid model.UserID) (map[model.MangaID]map[string][]byte, error) {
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
		if out[mid] == nil {
			out[mid] = map[string][]byte{}
		}
		out[mid][url] = data
	}
	return out, rows.Err()
}
