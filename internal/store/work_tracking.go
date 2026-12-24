package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/MERURUXD/shiki/internal/model"
)

// A work's binding on a tracker is the entry its members' records point
// at. Records stay per manga, so the manga API, Mihon export and member
// detachment keep working, and work writes copy one result to every
// member. Members bound to different entries are a conflict the user
// resolves by unbinding one; nothing picks a side for them.

// WorkTracks returns the work and its members' track records, read
// together, ordered by tracker, entry and manga.
func (db *DB) WorkTracks(ctx context.Context, uid model.UserID, id model.WorkID) (Work, []model.Track, error) {
	var work Work
	var tracks []model.Track
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		if work, err = getWork(ctx, tx, uid, "w.id = ?2", id); err != nil {
			return err
		}
		tracks, err = memberTracks(ctx, tx, uid, id, 0)
		return err
	})
	return work, tracks, err
}

// memberTracks lists the records of the work's members, on one tracker or
// on all when tracker is zero.
func memberTracks(ctx context.Context, q querier, uid model.UserID, id model.WorkID, tracker model.TrackerID) ([]model.Track, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+trackColumns+` FROM track
		WHERE user_id = ?1 AND (?3 = 0 OR tracker = ?3)
			AND manga_id IN (SELECT manga_id FROM work_member WHERE user_id = ?1 AND work_id = ?2)
		ORDER BY tracker, remote_id, manga_id`, uid, id, tracker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Track{}
	for rows.Next() {
		t, err := scanTrack(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SaveWorkTrack stores t, an entry on t.Tracker, as the record of every
// member of the work, all in one transaction, and returns the members.
// It fails with ErrConflict when a member is bound to another entry on the
// tracker, so a binding is never overwritten behind the user's back.
func (db *DB) SaveWorkTrack(ctx context.Context, uid model.UserID, id model.WorkID, t model.Track) ([]model.MangaID, error) {
	var members []model.MangaID
	err := db.tx(ctx, func(tx *sql.Tx) error {
		work, err := getWork(ctx, tx, uid, "w.id = ?2", id)
		if err != nil {
			return err
		}
		if err := saveWorkTracks(ctx, tx, uid, work, t); err != nil {
			return err
		}
		members = work.MangaIDs
		return nil
	})
	return members, err
}

func saveWorkTracks(ctx context.Context, tx *sql.Tx, uid model.UserID, work Work, t model.Track) error {
	current, err := memberTracks(ctx, tx, uid, work.ID, t.Tracker)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(current, func(c model.Track) bool { return c.RemoteID != t.RemoteID }) {
		return fmt.Errorf("%w: the work is bound to another entry on tracker %d", model.ErrConflict, t.Tracker)
	}
	for _, mid := range work.MangaIDs {
		_, err := tx.ExecContext(ctx, `INSERT INTO track (user_id, manga_id, tracker, remote_id, library_id, title, url,
				status, last_chapter_read, total_chapters, score, started_at, finished_at, private)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (user_id, manga_id, tracker) DO UPDATE SET library_id = excluded.library_id,
				title = excluded.title, url = excluded.url, status = excluded.status,
				last_chapter_read = excluded.last_chapter_read, total_chapters = excluded.total_chapters,
				score = excluded.score, started_at = excluded.started_at, finished_at = excluded.finished_at,
				private = excluded.private`,
			uid, mid, t.Tracker, t.RemoteID, t.LibraryID, t.Title, t.URL, t.Status, t.LastChapterRead,
			t.TotalChapters, t.Score, nullMillis(t.StartedAt), nullMillis(t.FinishedAt), t.Private)
		if err != nil {
			return err
		}
	}
	if len(current) < len(work.MangaIDs) {
		if err := deleteGlobalMark(ctx, tx, uid, workLinkKey(work.ID)); err != nil {
			return err
		}
	}
	return nil
}

// SaveMangaTrack stores t according to manga's current work membership in one
// transaction and returns the stored record for manga. When manga belongs to a
// work, t is stored for every member of that work and fails with ErrConflict
// if any member is bound to another entry on t.Tracker. When manga is
// standalone, only its own record is saved.
func (db *DB) SaveMangaTrack(ctx context.Context, uid model.UserID, manga model.MangaID, t model.Track) (model.Track, error) {
	t.UserID, t.MangaID = uid, manga
	var saved model.Track
	err := db.tx(ctx, func(tx *sql.Tx) error {
		work, err := workForManga(ctx, tx, uid, manga)
		if err != nil {
			if !errors.Is(err, model.ErrNotFound) {
				return err
			}
			saved, err = saveTrack(ctx, tx, t)
			return err
		}
		if err := saveWorkTracks(ctx, tx, uid, work, t); err != nil {
			return err
		}
		saved, err = scanTrack(tx.QueryRowContext(ctx, `SELECT `+trackColumns+` FROM track
			WHERE user_id = ? AND manga_id = ? AND tracker = ?`, uid, manga, t.Tracker))
		return err
	})
	return saved, err
}

// DeleteWorkTrack removes the work members' records of remote on tracker
// and returns the work's members.
func (db *DB) DeleteWorkTrack(ctx context.Context, uid model.UserID, id model.WorkID, tracker model.TrackerID, remote int64) ([]model.MangaID, error) {
	var members []model.MangaID
	err := db.tx(ctx, func(tx *sql.Tx) error {
		work, err := getWork(ctx, tx, uid, "w.id = ?2", id)
		if err != nil {
			return err
		}
		if err := deleteWorkTracks(ctx, tx, uid, id, tracker, remote); err != nil {
			return err
		}
		members = work.MangaIDs
		return nil
	})
	return members, err
}

func deleteWorkTracks(ctx context.Context, tx *sql.Tx, uid model.UserID, id model.WorkID, tracker model.TrackerID, remote int64) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM track WHERE user_id = ?1 AND tracker = ?3 AND remote_id = ?4
		AND manga_id IN (SELECT manga_id FROM work_member WHERE user_id = ?1 AND work_id = ?2)`, uid, id, tracker, remote)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: the work is not bound to entry %d on tracker %d", model.ErrNotFound, remote, tracker)
	}
	return deleteGlobalMark(ctx, tx, uid, workLinkKey(id))
}

// DeleteMangaTrack removes the record of remote on tracker according to
// manga's current work membership in one transaction. When manga belongs to a
// work, all members' records for that entry are removed; when standalone, only
// manga's own record is removed.
func (db *DB) DeleteMangaTrack(ctx context.Context, uid model.UserID, manga model.MangaID, tracker model.TrackerID, remote int64) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		work, err := workForManga(ctx, tx, uid, manga)
		if err != nil {
			if !errors.Is(err, model.ErrNotFound) {
				return err
			}
			res, err := tx.ExecContext(ctx, `DELETE FROM track WHERE user_id = ? AND manga_id = ? AND tracker = ? AND remote_id = ?`,
				uid, manga, tracker, remote)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return fmt.Errorf("%w: manga %d is not bound to entry %d on tracker %d", model.ErrNotFound, manga, remote, tracker)
			}
			return nil
		}
		return deleteWorkTracks(ctx, tx, uid, work.ID, tracker, remote)
	})
}

// WorkReadProgress reports how far the user has read the work's members
// together. Highest is left zero: chapter numbers of different sources are
// not comparable, so the client works progress out from chapter names.
func (db *DB) WorkReadProgress(ctx context.Context, uid model.UserID, id model.WorkID) (ReadProgress, error) {
	var p ReadProgress
	var first sql.NullInt64
	err := db.r.QueryRowContext(ctx, `SELECT count(*) > 0, min(s.last_read_at)
		FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id
		WHERE s.user_id = ?1 AND s.read
			AND c.manga_id IN (SELECT manga_id FROM work_member WHERE user_id = ?1 AND work_id = ?2)`, uid, id).Scan(&p.Any, &first)
	p.First = fromNullMillis(first)
	return p, err
}
