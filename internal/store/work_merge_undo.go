package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/MERURUXD/shiki/internal/model"
)

// Merge undo is available while neither the combined membership nor its
// marks have changed. Restoring the original ID keeps pending revisions stale.
type workMergeUndo struct {
	Revision     int64
	Other        Work
	TargetValues workMarkValues
	OtherValues  workMarkValues
}

func workMergeKey(id model.WorkID) string {
	return WorkMarkPrefix + "merge." + strconv.FormatInt(int64(id), 10)
}

func (db *DB) UndoWorkMerge(ctx context.Context, uid model.UserID, id model.WorkID, revision int64) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		current, err := getWork(ctx, tx, uid, "w.id = ?2", id)
		if err != nil {
			return err
		}
		var raw string
		err = tx.QueryRowContext(ctx, `SELECT value FROM user_meta WHERE user_id = ? AND scope = 'global' AND target_id = 0 AND key = ?`,
			uid, workMergeKey(id)).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrConflict
		}
		if err != nil {
			return err
		}
		var record workMergeUndo
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			return err
		}
		if revision != record.Revision || revision != current.Revision {
			return model.ErrConflict
		}
		members, err := json.Marshal(record.Other.MangaIDs)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO work (id, user_id, revision) VALUES (?, ?, ?)`, record.Other.ID, uid, record.Other.Revision+1); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work_member SET work_id = ?1, is_primary = (manga_id = ?2)
			WHERE user_id = ?3 AND work_id = ?4 AND manga_id IN (SELECT value FROM json_each(?5))`,
			record.Other.ID, record.Other.PrimaryMangaID, uid, id, string(members)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work SET revision = revision + 1 WHERE user_id = ? AND id = ?`, uid, id); err != nil {
			return err
		}
		if err := putWorkMarkValues(ctx, tx, uid, id, record.TargetValues); err != nil {
			return err
		}
		if err := putWorkMarkValues(ctx, tx, uid, record.Other.ID, record.OtherValues); err != nil {
			return err
		}
		return deleteGlobalMark(ctx, tx, uid, workMergeKey(id))
	})
}
