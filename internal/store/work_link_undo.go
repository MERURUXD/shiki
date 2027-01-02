package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/MERURUXD/shiki/internal/model"
)

// Only the last association can be undone. Work mutations invalidate the
// record. Member legacy marks stay in place during linking and undo.
type workLinkUndo struct {
	Revision       int64
	Previous       Work
	Other          Work
	PreviousValues workMarkValues
	OtherValues    workMarkValues
}

func workLinkKey(id model.WorkID) string {
	return WorkMarkPrefix + "link." + strconv.FormatInt(int64(id), 10)
}

func parseWorkLinkKey(key string) (model.WorkID, bool) {
	raw, ok := strings.CutPrefix(key, WorkMarkPrefix+"link.")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != raw {
		return 0, false
	}
	return model.WorkID(n), true
}

func putWorkLinkUndo(ctx context.Context, tx *sql.Tx, uid model.UserID, id model.WorkID, record workLinkUndo) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return putGlobalMark(ctx, tx, uid, workLinkKey(id), string(data))
}

func (db *DB) UndoWorkLink(ctx context.Context, uid model.UserID, id model.WorkID, revision int64) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		current, err := getWork(ctx, tx, uid, "w.id = ?2", id)
		if err != nil {
			return err
		}
		var raw string
		err = tx.QueryRowContext(ctx, `SELECT value FROM user_meta WHERE user_id = ? AND scope = 'global' AND target_id = 0 AND key = ?`,
			uid, workLinkKey(id)).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrConflict
		}
		if err != nil {
			return err
		}
		var rec workLinkUndo
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return err
		}
		if revision != rec.Revision || revision != current.Revision {
			return model.ErrConflict
		}
		if rec.Previous.ID == 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM work WHERE user_id = ? AND id = ?`, uid, id); err != nil {
				return err
			}
			if err := deleteGlobalMark(ctx, tx, uid, workMarkKey(id)); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM work_member WHERE user_id = ? AND work_id = ?`, uid, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE work SET revision = revision + 1 WHERE user_id = ? AND id = ?`, uid, id); err != nil {
				return err
			}
			if err := restoreWorkLinkMembers(ctx, tx, uid, rec.Previous, rec.PreviousValues); err != nil {
				return err
			}
			if rec.Other.ID != 0 {
				if _, err := tx.ExecContext(ctx, `INSERT INTO work (id, user_id, revision) VALUES (?, ?, ?)`, rec.Other.ID, uid, rec.Other.Revision+1); err != nil {
					return err
				}
				if err := restoreWorkLinkMembers(ctx, tx, uid, rec.Other, rec.OtherValues); err != nil {
					return err
				}
			}
		}
		return deleteGlobalMark(ctx, tx, uid, workLinkKey(id))
	})
}

func restoreWorkLinkMembers(ctx context.Context, tx *sql.Tx, uid model.UserID, w Work, values workMarkValues) error {
	members, err := json.Marshal(w.MangaIDs)
	if err != nil {
		return err
	}
	if err := insertWorkMembers(ctx, tx, uid, w, members); err != nil {
		return err
	}
	return putWorkMarkValues(ctx, tx, uid, w.ID, values)
}
