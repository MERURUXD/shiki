package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/MERURUXD/shiki/internal/model"
)

const MaxWorkMembers = 50

// Work is a user's grouping of catalog manga. MangaIDs are sorted by ID.
type Work struct {
	ID             model.WorkID
	Revision       int64
	PrimaryMangaID model.MangaID
	MangaIDs       []model.MangaID
}

func (db *DB) Work(ctx context.Context, uid model.UserID, id model.WorkID) (Work, error) {
	return getWork(ctx, db.r, uid, "w.id = ?2", id)
}

func (db *DB) WorkForManga(ctx context.Context, uid model.UserID, mid model.MangaID) (Work, error) {
	return workForManga(ctx, db.r, uid, mid)
}

func workForManga(ctx context.Context, q querier, uid model.UserID, mid model.MangaID) (Work, error) {
	return getWork(ctx, q, uid, `w.id = (SELECT work_id FROM work_member WHERE user_id = ?1 AND manga_id = ?2)`, mid)
}

func getWork(ctx context.Context, q querier, uid model.UserID, filter string, id any) (Work, error) {
	rows, err := q.QueryContext(ctx, `SELECT w.id, w.revision, wm.manga_id, wm.is_primary
		FROM work w JOIN work_member wm ON wm.user_id = w.user_id AND wm.work_id = w.id
		WHERE w.user_id = ?1 AND `+filter+` ORDER BY wm.manga_id`, uid, id)
	if err != nil {
		return Work{}, err
	}
	defer rows.Close()
	var work Work
	for rows.Next() {
		var mid model.MangaID
		var primary bool
		if err := rows.Scan(&work.ID, &work.Revision, &mid, &primary); err != nil {
			return Work{}, err
		}
		work.MangaIDs = append(work.MangaIDs, mid)
		if primary {
			work.PrimaryMangaID = mid
		}
	}
	if err := rows.Err(); err != nil {
		return Work{}, err
	}
	if work.ID == 0 {
		return Work{}, model.ErrNotFound
	}
	return work, nil
}

// SaveWork creates a work or replaces its entire membership. An exact retry
// succeeds at the current revision even if the supplied revision is stale.
func (db *DB) SaveWork(ctx context.Context, uid model.UserID, id model.WorkID, revision int64, primary model.MangaID, mangaIDs []model.MangaID) (Work, bool, error) {
	var work Work
	var changed bool
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var current Work
		var err error
		if id != 0 {
			current, err = getWork(ctx, tx, uid, "w.id = ?2", id)
			if err != nil {
				return err
			}
		}
		if len(mangaIDs) > MaxWorkMembers {
			return fmt.Errorf("%w: a work can have at most %d members", model.ErrInvalid, MaxWorkMembers)
		}
		members := slices.Clone(mangaIDs)
		slices.Sort(members)
		members = slices.Compact(members)
		if id == 0 && (revision != 0 || len(members) < 2) {
			return fmt.Errorf("%w: creating a work requires revision zero and at least two members", model.ErrInvalid)
		}
		if len(members) == 0 || members[0] <= 0 || !slices.Contains(members, primary) {
			return fmt.Errorf("%w: a work needs valid members including its primary manga", model.ErrInvalid)
		}

		if id == 0 {
			current, err = workForManga(ctx, tx, uid, primary)
			if err != nil && !errors.Is(err, model.ErrNotFound) {
				return err
			}
		}
		if current.PrimaryMangaID == primary && slices.Equal(current.MangaIDs, members) {
			work = current
			return nil
		}
		if id != 0 && current.Revision != revision {
			return fmt.Errorf("%w: work revision is now %d", model.ErrConflict, current.Revision)
		}

		list, err := json.Marshal(members)
		if err != nil {
			return err
		}
		var occupied bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM json_each(?3) j
			JOIN work_member wm ON wm.user_id = ?1 AND wm.manga_id = j.value
			WHERE wm.work_id <> ?2)`, uid, id, string(list)).Scan(&occupied)
		if err != nil {
			return err
		}
		if occupied {
			return fmt.Errorf("%w: a manga already belongs to another work", model.ErrConflict)
		}

		work = Work{ID: id, Revision: current.Revision + 1, PrimaryMangaID: primary, MangaIDs: members}
		if id == 0 {
			err = tx.QueryRowContext(ctx, `INSERT INTO work (user_id, revision) VALUES (?, 1) RETURNING id`, uid).Scan(&work.ID)
			if isForeignKeyViolation(err) {
				return model.ErrNotFound
			}
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE work SET revision = ? WHERE user_id = ? AND id = ?`, work.Revision, uid, id)
		}
		if err != nil {
			return err
		}
		if id != 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM work_member WHERE user_id = ? AND work_id = ?`, uid, id); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO work_member (user_id, work_id, manga_id, is_primary)
			SELECT ?1, ?2, value, value = ?3 FROM json_each(?4)`, uid, work.ID, primary, string(list))
		if isForeignKeyViolation(err) {
			return fmt.Errorf("%w: a manga does not exist", model.ErrNotFound)
		}
		changed = err == nil
		return err
	})
	if err != nil {
		return Work{}, false, err
	}
	return work, changed, nil
}

func (db *DB) DeleteWork(ctx context.Context, uid model.UserID, id model.WorkID, revision int64) (bool, error) {
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var current int64
		err := tx.QueryRowContext(ctx, `SELECT revision FROM work WHERE user_id = ? AND id = ?`, uid, id).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		if current != revision {
			return fmt.Errorf("%w: work revision is now %d", model.ErrConflict, current)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM work WHERE user_id = ? AND id = ?`, uid, id)
		return err
	})
	return err == nil, err
}
