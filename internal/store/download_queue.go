package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/MERURUXD/shiki/internal/model"
)

// DownloadChoice names the preferred chapter and confirmed other versions
// of the same episode. Only the preferred chapter may start a new download.
type DownloadChoice struct {
	Chapter      model.ChapterID
	Alternatives []model.ChapterID
}

type downloadRetention int

const (
	aheadOnly downloadRetention = iota
	ordinaryDownload
	keptDownload
)

// DownloadTask identifies one admission to the shared queue. It survives
// automatic retries, but not cancellation and a subsequent new request.
type DownloadTask struct {
	Chapter model.ChapterID
	TaskID  string
}

// QueueDownloads returns receipts only for work started by this request.
func (db *DB) QueueDownloads(ctx context.Context, ids []model.ChapterID, keep bool) ([]DownloadTask, error) {
	retention := ordinaryDownload
	if keep {
		retention = keptDownload
	}
	tasks, _, err := db.enqueue(ctx, exactDownloads(ids), retention, 0, 0, nil)
	return tasks, err
}

// EnqueueDownloads appends available chapters and retries failed ones.
// Unknown chapters roll back the batch. Promotions do not count as new jobs.
func (db *DB) EnqueueDownloads(ctx context.Context, ids []model.ChapterID) (int, error) {
	tasks, err := db.QueueDownloads(ctx, ids, false)
	return len(tasks), err
}

// EnqueueKeptDownloads also protects existing downloads from delete-after-read.
func (db *DB) EnqueueKeptDownloads(ctx context.Context, ids []model.ChapterID) (int, error) {
	tasks, err := db.QueueDownloads(ctx, ids, true)
	return len(tasks), err
}

func exactDownloads(ids []model.ChapterID) []DownloadChoice {
	choices := make([]DownloadChoice, len(ids))
	for i, id := range ids {
		choices[i].Chapter = id
	}
	return choices
}

// EnqueueAutomatic shares files and active jobs across versions.
func (db *DB) EnqueueAutomatic(ctx context.Context, choices []DownloadChoice) (int, error) {
	tasks, _, err := db.enqueue(ctx, choices, ordinaryDownload, 0, 0, nil)
	return len(tasks), err
}

// DownloadAheadRelease reports speculative (retention = 0) downloads affected
// when download_ahead references are removed: Running lists in-flight
// downloads that lost their last reference and should be cancelled; Removed
// lists queued or failed downloads deleted by the download_ahead_release
// trigger.
type DownloadAheadRelease struct {
	Running []model.ChapterID
	Removed []model.ChapterID
}

// Affected returns all chapter IDs in Running and Removed.
func (r DownloadAheadRelease) Affected() []model.ChapterID {
	switch {
	case len(r.Running) == 0:
		return r.Removed
	case len(r.Removed) == 0:
		return r.Running
	default:
		out := make([]model.ChapterID, 0, len(r.Running)+len(r.Removed))
		out = append(out, r.Running...)
		out = append(out, r.Removed...)
		return out
	}
}

// SetDownloadAhead replaces one user's window. An empty window with anchor == 0
// releases it. When anchor > 0 is an in-flight speculative (retention = 0)
// download, its download_ahead reference is kept so the chapter the user just
// opened can finish downloading until the user moves the window again or closes
// the reader. It returns the number of newly queued chapters, the chapter
// chosen for each input choice, and any speculative (retention = 0) chapters
// that lost their last reference (in-flight ones to cancel and queued/failed
// ones deleted by the download_ahead_release trigger).
func (db *DB) SetDownloadAhead(ctx context.Context, uid model.UserID, anchor model.ChapterID, choices []DownloadChoice) (int, []model.ChapterID, DownloadAheadRelease, error) {
	selected := make([]model.ChapterID, len(choices))
	tasks, released, err := db.enqueue(ctx, choices, aheadOnly, uid, anchor, selected)
	if err != nil {
		return 0, nil, DownloadAheadRelease{}, err
	}
	return len(tasks), selected, released, nil
}

func (db *DB) enqueue(ctx context.Context, choices []DownloadChoice, retention downloadRetention, uid model.UserID, anchor model.ChapterID, selected []model.ChapterID) ([]DownloadTask, DownloadAheadRelease, error) {
	var tasks []DownloadTask
	var released DownloadAheadRelease
	err := db.tx(ctx, func(tx *sql.Tx) error {
		tasks = tasks[:0]
		released = DownloadAheadRelease{}
		clear(selected)
		var pos int64
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(position), 0) FROM download`).Scan(&pos); err != nil {
			return err
		}
		at := now()
		window := []model.ChapterID{}
		for i, choice := range choices {
			id, task, err := queueChoice(ctx, tx, choice, retention, pos+1, at)
			if err != nil {
				return err
			}
			if task != "" {
				tasks = append(tasks, DownloadTask{Chapter: id, TaskID: task})
				pos++
			}
			if retention == aheadOnly {
				selected[i] = id
				if id == 0 {
					continue
				}
				window = append(window, id)
				if _, err := tx.ExecContext(ctx, `INSERT INTO download_ahead (user_id, chapter_id)
					VALUES (?, ?) ON CONFLICT DO NOTHING`, uid, id); err != nil {
					return err
				}
			}
		}
		if retention != aheadOnly {
			return nil
		}
		if anchor > 0 {
			// Keep an in-flight speculative download of the chapter the user
			// just opened referenced until the window moves again or closes.
			if _, err := tx.ExecContext(ctx, `INSERT INTO download_ahead (user_id, chapter_id)
				SELECT ?, chapter_id FROM download
				WHERE chapter_id = ? AND state = 'downloading' AND retention = 0
				ON CONFLICT DO NOTHING`, uid, anchor); err != nil {
				return err
			}
		}
		// Release only after claiming replacements so overlapping jobs keep their position and retry time.
		ids, err := json.Marshal(window)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `DELETE FROM download_ahead WHERE user_id = ?
			AND chapter_id NOT IN (SELECT value FROM json_each(?))
			AND NOT (chapter_id = ? AND EXISTS (
				SELECT 1 FROM download d
				WHERE d.chapter_id = download_ahead.chapter_id
					AND d.state = 'downloading' AND d.retention = 0
			))
			RETURNING chapter_id`, uid, string(ids), anchor)
		if err != nil {
			return err
		}
		var dropped []model.ChapterID
		for rows.Next() {
			var id model.ChapterID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			dropped = append(dropped, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		released.Running, err = unreferencedRunningDownloads(ctx, tx)
		if err != nil {
			return err
		}
		released.Removed, err = removedAheadDownloads(ctx, tx, dropped)
		return err
	})
	if err != nil {
		return nil, DownloadAheadRelease{}, err
	}
	return tasks, released, nil
}

// unreferencedRunningDownloads lists running speculative (retention = 0)
// downloads that no longer have any download_ahead reference.
func unreferencedRunningDownloads(ctx context.Context, tx *sql.Tx) ([]model.ChapterID, error) {
	rows, err := tx.QueryContext(ctx, `SELECT d.chapter_id
		FROM download d
		WHERE d.state = 'downloading' AND d.retention = 0
			AND NOT EXISTS (SELECT 1 FROM download_ahead a WHERE a.chapter_id = d.chapter_id)
		ORDER BY d.chapter_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []model.ChapterID
	for rows.Next() {
		var id model.ChapterID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// removedAheadDownloads returns the subset of dropped download_ahead chapter
// IDs whose download rows were deleted by the download_ahead_release trigger.
func removedAheadDownloads(ctx context.Context, tx *sql.Tx, dropped []model.ChapterID) ([]model.ChapterID, error) {
	if len(dropped) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(dropped)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT value
		FROM json_each(?)
		WHERE NOT EXISTS (SELECT 1 FROM download d WHERE d.chapter_id = value)
		ORDER BY value`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []model.ChapterID
	for rows.Next() {
		var id model.ChapterID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

func userDownloadAheadChapters(ctx context.Context, tx *sql.Tx, uid model.UserID) ([]model.ChapterID, error) {
	rows, err := tx.QueryContext(ctx, `SELECT chapter_id FROM download_ahead WHERE user_id = ?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []model.ChapterID
	for rows.Next() {
		var id model.ChapterID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

func queueChoice(ctx context.Context, tx *sql.Tx, choice DownloadChoice, retention downloadRetention, pos, at int64) (model.ChapterID, string, error) {
	versions, err := json.Marshal(append([]model.ChapterID{choice.Chapter}, choice.Alternatives...))
	if err != nil {
		return 0, "", err
	}
	var id model.ChapterID
	var available bool
	var state DownloadState
	var current downloadRetention
	// Local originals are never plugin downloads. Enforce this for manual,
	// retained, speculative and automatic jobs, including alternate editions.
	err = tx.QueryRowContext(ctx, `SELECT c.id, c.missing_since IS NULL, coalesce(d.state, ''), coalesce(d.retention, 0)
		FROM chapter c JOIN manga m ON m.id = c.manga_id JOIN source s ON s.id = m.source_id
		LEFT JOIN download d ON d.chapter_id = c.id
		WHERE c.id IN (SELECT value FROM json_each(?1)) AND s.key <> ?3
		AND (c.id = ?2 OR d.state IN ('done','downloading','queued'))
		ORDER BY CASE d.state WHEN 'done' THEN 0 WHEN 'downloading' THEN 1 WHEN 'queued' THEN 2 ELSE 3 END,
			c.id = ?2 DESC, d.position, c.id LIMIT 1`, string(versions), choice.Chapter, model.LocalSourceKey).Scan(&id, &available, &state, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", fmt.Errorf("%w: chapter %d", model.ErrNotFound, choice.Chapter)
	}
	if err != nil {
		return 0, "", err
	}
	if state != "" && retention > current {
		if _, err := tx.ExecContext(ctx, `UPDATE download SET retention = ? WHERE chapter_id = ?`, retention, id); err != nil {
			return 0, "", err
		}
	}
	if state != "" && state != DownloadFailed {
		return id, "", nil
	}
	if !available {
		return 0, "", nil
	}
	task := rand.Text()
	_, err = tx.ExecContext(ctx, `INSERT INTO download (chapter_id, state, position, queued_at, retention, task_id) VALUES (?, 'queued', ?, ?, ?, ?)
		ON CONFLICT (chapter_id) DO UPDATE SET state = 'queued', position = excluded.position, queued_at = excluded.queued_at,
			error = '', tries = 0, retry_at = NULL, task_id = excluded.task_id`, id, pos, at, retention, task)
	return id, task, err
}
