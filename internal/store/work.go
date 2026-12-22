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

		meta, err := globalMarks(ctx, tx, uid)
		if err != nil {
			return err
		}
		var previous workMarkValues
		if id != 0 {
			previous, err = ensureWorkMarks(ctx, tx, uid, current, meta)
			if err != nil {
				return err
			}
			if err := detachWorkMarks(ctx, tx, uid, current, members, meta, previous); err != nil {
				return err
			}
			kept := slices.DeleteFunc(slices.Clone(members), func(id model.MangaID) bool {
				return !slices.Contains(current.MangaIDs, id)
			})
			if err := keepWorkPresetMarks(ctx, tx, uid, kept, previous); err != nil {
				return err
			}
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
		err = insertWorkMembers(ctx, tx, uid, work, list)
		if isForeignKeyViolation(err) {
			return fmt.Errorf("%w: a manga does not exist", model.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if err := preserveWorkLibrary(ctx, tx, uid, current, work); err != nil {
			return err
		}
		if err := saveLinkMarks(ctx, tx, uid, current, work, previous, meta); err != nil {
			return err
		}

		changed = true
		return nil
	})
	if err != nil {
		return Work{}, false, err
	}
	return work, changed, nil
}

func insertWorkMembers(ctx context.Context, tx *sql.Tx, uid model.UserID, w Work, members []byte) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO work_member (user_id, work_id, manga_id, is_primary)
		SELECT ?1, ?2, value, value = ?3 FROM json_each(?4)`, uid, w.ID, w.PrimaryMangaID, string(members))
	return err
}

func saveLinkMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, before, after Work, previous workMarkValues, meta map[string]string) error {
	if before.ID == 0 {
		if _, err := ensureWorkMarks(ctx, tx, uid, after, meta); err != nil {
			return err
		}
		return putWorkLinkUndo(ctx, tx, uid, after.ID, workLinkUndo{Revision: after.Revision})
	}
	added := slices.DeleteFunc(slices.Clone(after.MangaIDs), func(id model.MangaID) bool {
		return slices.Contains(before.MangaIDs, id)
	})
	onlyAdded := len(added) > 0 && len(after.MangaIDs)-len(added) == len(before.MangaIDs)
	if onlyAdded {
		rec := workLinkUndo{Revision: after.Revision, Previous: before, PreviousValues: previous}
		if err := putWorkLinkUndo(ctx, tx, uid, after.ID, rec); err != nil {
			return err
		}
	} else if err := deleteGlobalMark(ctx, tx, uid, workLinkKey(after.ID)); err != nil {
		return err
	}
	if len(added) == 0 {
		return nil
	}
	addedMarks := fuseLegacyWorkMarks(added, meta)
	// As in MergeWorks, a hidden member hides the work, an allow only
	// survives when every added member also allows, and an added member's
	// allow cannot override the existing work's inheritance.
	switch {
	case addedMarks["nsfw"] == "1":
		previous["nsfw"] = "1"
	case previous["nsfw"] == "0" && addedMarks["nsfw"] != "0":
		previous["nsfw"] = ""
	}
	for feature, value := range addedMarks {
		if feature == "nsfw" {
			continue
		}
		if _, set := previous[feature]; !set {
			previous[feature] = value
		}
	}
	return putWorkMarkValues(ctx, tx, uid, after.ID, previous)
}

func (db *DB) DeleteWork(ctx context.Context, uid model.UserID, id model.WorkID, revision int64) (bool, error) {
	err := db.tx(ctx, func(tx *sql.Tx) error {
		current, err := getWork(ctx, tx, uid, "w.id = ?2", id)
		if err != nil {
			return err
		}
		if current.Revision != revision {
			return fmt.Errorf("%w: work revision is now %d", model.ErrConflict, current.Revision)
		}
		meta, err := globalMarks(ctx, tx, uid)
		if err != nil {
			return err
		}
		values, err := ensureWorkMarks(ctx, tx, uid, current, meta)
		if err != nil {
			return err
		}
		if err := detachWorkMarks(ctx, tx, uid, current, nil, meta, values); err != nil {
			return err
		}
		for _, key := range []string{workMarkKey(id), workLinkKey(id)} {
			if err := deleteGlobalMark(ctx, tx, uid, key); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM work WHERE user_id = ? AND id = ?`, uid, id)
		return err
	})
	return err == nil, err
}

func (db *DB) MergeWorks(ctx context.Context, uid model.UserID, id model.WorkID, revision int64, otherID model.WorkID, otherRevision int64) (Work, error) {
	if id == otherID {
		return Work{}, model.ErrInvalid
	}
	var merged Work
	err := db.tx(ctx, func(tx *sql.Tx) error {
		target, err := getWork(ctx, tx, uid, "w.id = ?2", id)
		if err != nil {
			return err
		}
		other, err := getWork(ctx, tx, uid, "w.id = ?2", otherID)
		if err != nil {
			return err
		}
		if target.Revision != revision || other.Revision != otherRevision {
			return fmt.Errorf("%w: work membership changed", model.ErrConflict)
		}
		if len(target.MangaIDs)+len(other.MangaIDs) > MaxWorkMembers {
			return fmt.Errorf("%w: a work can have at most %d members", model.ErrInvalid, MaxWorkMembers)
		}
		if err := mergeWorkMarks(ctx, tx, uid, target, other, true); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work_member SET work_id = ?, is_primary = 0 WHERE user_id = ? AND work_id = ?`, id, uid, otherID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM work WHERE user_id = ? AND id = ?`, uid, otherID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE work SET revision = revision + 1 WHERE user_id = ? AND id = ?`, uid, id); err != nil {
			return err
		}
		merged, err = getWork(ctx, tx, uid, "w.id = ?2", id)
		return err
	})
	return merged, err
}

func mergeWorkMarks(ctx context.Context, tx *sql.Tx, uid model.UserID, target, other Work, undoable bool) error {
	meta, err := globalMarks(ctx, tx, uid)
	if err != nil {
		return err
	}
	values, err := ensureWorkMarks(ctx, tx, uid, target, meta)
	if err != nil {
		return err
	}
	discarded, err := ensureWorkMarks(ctx, tx, uid, other, meta)
	if err != nil {
		return err
	}
	if undoable {
		rec := workLinkUndo{Revision: target.Revision + 1, Previous: target, Other: other, PreviousValues: values, OtherValues: discarded}
		if err := putWorkLinkUndo(ctx, tx, uid, target.ID, rec); err != nil {
			return err
		}
	} else if err := deleteGlobalMark(ctx, tx, uid, workLinkKey(target.ID)); err != nil {
		return err
	}
	if err := deleteGlobalMark(ctx, tx, uid, workLinkKey(other.ID)); err != nil {
		return err
	}
	mergeWorkMarkValues(values, discarded)
	if err := putWorkMarkValues(ctx, tx, uid, target.ID, values); err != nil {
		return err
	}
	return deleteGlobalMark(ctx, tx, uid, workMarkKey(other.ID))
}
