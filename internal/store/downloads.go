package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

type DownloadState string

const (
	DownloadQueued      DownloadState = "queued"
	DownloadDownloading DownloadState = "downloading"
	DownloadDone        DownloadState = "done"
	DownloadFailed      DownloadState = "failed"
)

// Download is one queued or finished chapter download, with enough of the
// chapter to show it.
type Download struct {
	ChapterID   model.ChapterID
	MangaID     model.MangaID
	SourceID    model.SourceID
	MangaTitle  string
	ChapterName string
	State       DownloadState
	Position    int64
	File        string // set once done
	Pages       int
	Size        int64
	Tries       int
	Error       string
	// RetryAt is when a queued download that failed may try again.
	RetryAt     time.Time
	QueuedAt    time.Time
	CompletedAt time.Time
}

const downloadColumns = `d.chapter_id, c.manga_id, m.source_id, m.title, c.name, d.state, d.position, d.file,
	d.pages, d.size, d.tries, d.error, d.retry_at, d.queued_at, d.completed_at`

const downloadFrom = ` FROM download d JOIN chapter c ON c.id = d.chapter_id JOIN manga m ON m.id = c.manga_id`

func scanDownload(row interface{ Scan(...any) error }) (Download, error) {
	var d Download
	var queued int64
	var retry, completed sql.NullInt64
	err := row.Scan(&d.ChapterID, &d.MangaID, &d.SourceID, &d.MangaTitle, &d.ChapterName, &d.State, &d.Position, &d.File,
		&d.Pages, &d.Size, &d.Tries, &d.Error, &retry, &queued, &completed)
	d.RetryAt, d.QueuedAt, d.CompletedAt = fromNullMillis(retry), fromMillis(queued), fromNullMillis(completed)
	return d, err
}

// Downloads lists downloads in the given states, or all, in queue order.
func (db *DB) Downloads(ctx context.Context, states ...DownloadState) ([]Download, error) {
	q := `SELECT ` + downloadColumns + downloadFrom
	var args []any
	if len(states) > 0 {
		q += ` WHERE d.state IN (?` + strings.Repeat(",?", len(states)-1) + `)`
		for _, s := range states {
			args = append(args, string(s))
		}
	}
	rows, err := db.r.QueryContext(ctx, q+` ORDER BY d.position, d.chapter_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Download
	for rows.Next() {
		d, err := scanDownload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Download returns the download of a chapter.
func (db *DB) Download(ctx context.Context, id model.ChapterID) (Download, error) {
	d, err := scanDownload(db.downloadStmt.QueryRowContext(ctx, id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, fmt.Errorf("%w: no download of chapter %d", model.ErrNotFound, id)
	}
	return d, err
}

const downloadByChapter = `SELECT ` + downloadColumns + downloadFrom + ` WHERE d.chapter_id = ?`

// DownloadTransition reports the outcome of returning a running download to
// the queue or failed state.
type DownloadTransition int

const (
	// DownloadUnchanged means no matching download row was updated (for
	// example, it was already cancelled or not downloading) or the write
	// failed.
	DownloadUnchanged DownloadTransition = iota
	// DownloadUpdated means the row was updated and remains in the queue.
	DownloadUpdated
	// DownloadRemoved means the row was updated and then deleted in the same
	// transaction by the download_ahead_return trigger.
	DownloadRemoved
)

// setDownload changes a download that is in state from; it reports false
// when the row is gone or in another state, such as after a cancel, and
// when the change was not stored.
func (db *DB) setDownload(ctx context.Context, id model.ChapterID, from DownloadState, set string, args ...any) (bool, error) {
	var ok bool
	err := db.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE download SET `+set+` WHERE chapter_id = ? AND state = ?`,
			append(args, id, string(from))...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		ok = n > 0
		return err
	})
	return ok && err == nil, err
}

// returnDownload transitions a running download to queued or failed and
// distinguishes whether the row stayed in the queue or was deleted in the
// same transaction by the download_ahead_return trigger.
func (db *DB) returnDownload(ctx context.Context, id model.ChapterID, set string, args ...any) (DownloadTransition, error) {
	tr := DownloadUnchanged
	err := db.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE download SET `+set+` WHERE chapter_id = ? AND state = ?`,
			append(args, id, string(DownloadDownloading))...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM download WHERE chapter_id = ?)`, id).Scan(&exists); err != nil {
			return err
		}
		if exists {
			tr = DownloadUpdated
		} else {
			tr = DownloadRemoved
		}
		return nil
	})
	if err != nil {
		return DownloadUnchanged, err
	}
	return tr, nil
}

// StartDownload marks a queued download as running.
func (db *DB) StartDownload(ctx context.Context, id model.ChapterID) (bool, error) {
	return db.setDownload(ctx, id, DownloadQueued, `state = 'downloading', tries = tries + 1, retry_at = NULL`)
}

// FinishDownload records a running download as done in file.
func (db *DB) FinishDownload(ctx context.Context, id model.ChapterID, file string, pages int, size int64) (bool, error) {
	return db.setDownload(ctx, id, DownloadDownloading, `state = 'done', file = ?, pages = ?, size = ?, error = '', completed_at = ?`,
		file, pages, size, now())
}

// FailDownload records why a running download failed. With a retry time
// it goes back to its place in the queue to try again then; without one
// it has failed for good.
func (db *DB) FailDownload(ctx context.Context, id model.ChapterID, msg string, retry time.Time) (DownloadTransition, error) {
	at := nullMillis(retry)
	return db.returnDownload(ctx, id,
		`state = CASE WHEN ?1 IS NULL THEN 'failed' ELSE 'queued' END, retry_at = ?1, error = ?2`, at, msg)
}

// PostponeDownload puts a running download back in its place in the
// queue to try again at retry, recording why, without counting the try
// that failed.
func (db *DB) PostponeDownload(ctx context.Context, id model.ChapterID, msg string, retry time.Time) (DownloadTransition, error) {
	return db.returnDownload(ctx, id,
		`state = 'queued', tries = max(tries - 1, 0), retry_at = ?, error = ?`, nullMillis(retry), msg)
}

// RemoveDownloads deletes the downloads of chapters, finished ones only
// when withDone is set, and returns what it deleted. Files are the
// caller's to remove.
func (db *DB) RemoveDownloads(ctx context.Context, ids []model.ChapterID, withDone bool) ([]Download, error) {
	var out []Download
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = removeDownloads(ctx, tx, ids, withDone)
		return err
	})
	return out, err
}

func removeDownloads(ctx context.Context, tx *sql.Tx, ids []model.ChapterID, withDone bool) ([]Download, error) {
	var out []Download
	for _, id := range ids {
		d, err := scanDownload(tx.QueryRowContext(ctx, `SELECT `+downloadColumns+downloadFrom+` WHERE d.chapter_id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if d.State == DownloadDone && !withDone {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM download WHERE chapter_id = ?`, id); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// MangaDownloads names the requested chapters and counts the manga's
// remaining downloads of chapters the source still lists.
type MangaDownloads struct {
	ID         model.MangaID
	Chapters   []model.ChapterID
	Downloaded int
}

// DeleteDownloads removes downloads and reads the response before committing.
func (db *DB) DeleteDownloads(ctx context.Context, ids []model.ChapterID) (removed []Download, manga []MangaDownloads, err error) {
	err = db.tx(ctx, func(tx *sql.Tx) error {
		removed, err = removeDownloads(ctx, tx, ids, true)
		if err != nil {
			return err
		}
		byManga, err := chapterManga(ctx, tx, ids)
		if err != nil {
			return err
		}
		mangaIDs := slices.Sorted(maps.Keys(byManga))
		list, err := json.Marshal(mangaIDs)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT m.id,
			`+downloadedCount+`
			FROM manga m WHERE m.id IN (SELECT value FROM json_each(?)) ORDER BY m.id`, string(list))
		if err != nil {
			return err
		}
		defer rows.Close()
		manga = manga[:0]
		for rows.Next() {
			var m MangaDownloads
			if err := rows.Scan(&m.ID, &m.Downloaded); err != nil {
				return err
			}
			m.Chapters = byManga[m.ID]
			manga = append(manga, m)
		}
		return rows.Err()
	})
	return removed, manga, err
}

// RequeueDamagedDownload puts a finished download whose file is damaged
// at the end of the queue to download again, if it is still done in that
// file and the source still lists the chapter. It reports whether it did;
// the old file is the caller's to remove.
func (db *DB) RequeueDamagedDownload(ctx context.Context, id model.ChapterID, file string) (bool, error) {
	var ok bool
	err := db.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE download SET state = 'queued',
				position = (SELECT coalesce(max(position), 0) + 1 FROM download), file = '', pages = 0, size = 0,
				tries = 0, error = '', retry_at = NULL, queued_at = ?3, completed_at = NULL
			WHERE chapter_id = ?1 AND state = 'done' AND file = ?2
				AND EXISTS (SELECT 1 FROM chapter WHERE id = ?1 AND missing_since IS NULL)`, id, file, now())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		ok = n > 0
		return err
	})
	return ok && err == nil, err
}

// RequeueInterrupted puts downloads that were running when Shiki stopped
// back in the queue, in their old places, as if they had not started: a
// try counts only when it fails.
func (db *DB) RequeueInterrupted(ctx context.Context) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE download SET state = 'queued', tries = max(tries - 1, 0) WHERE state = 'downloading'`)
		return err
	})
}

// RequeueDownload puts a running download back in the queue, in its old
// place, as if it had not started.
func (db *DB) RequeueDownload(ctx context.Context, id model.ChapterID) (DownloadTransition, error) {
	return db.returnDownload(ctx, id, `state = 'queued', tries = max(tries - 1, 0)`)
}

// MoveDownload moves a download that is not done to index to of the
// queue as Downloads lists it (queued, downloading and failed ones),
// clamped to the queue. The others keep their order.
func (db *DB) MoveDownload(ctx context.Context, id model.ChapterID, to int) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT chapter_id, position FROM download WHERE state != 'done' ORDER BY position, chapter_id`)
		if err != nil {
			return err
		}
		var order []model.ChapterID
		var positions []int64
		for rows.Next() {
			var c model.ChapterID
			var p int64
			if err := rows.Scan(&c, &p); err != nil {
				rows.Close()
				return err
			}
			order, positions = append(order, c), append(positions, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		from := slices.Index(order, id)
		if from < 0 {
			return fmt.Errorf("%w: chapter %d is not in the download queue", model.ErrNotFound, id)
		}
		to = min(max(to, 0), len(order)-1)
		if to == from {
			return nil
		}
		order = slices.Insert(slices.Delete(order, from, from+1), to, id)
		// The queue's own positions are handed out again in the new order,
		// so finished downloads and later enqueues keep their places.
		for i := min(from, to); i <= max(from, to); i++ {
			if _, err := tx.ExecContext(ctx, `UPDATE download SET position = ? WHERE chapter_id = ?`, positions[i], order[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// DownloadedBytes is the size of all finished downloads and of finished
// ones an ordinary merge dropped whose files are still there.
func (db *DB) DownloadedBytes(ctx context.Context) (int64, error) {
	var n int64
	err := db.r.QueryRowContext(ctx, `SELECT
		(SELECT coalesce(sum(size), 0) FROM download WHERE state = 'done')
		+ (SELECT coalesce(sum(size), 0) FROM download_orphan)`).Scan(&n)
	return n, err
}

// DownloadOrphans lists the files of dropped finished downloads, with their
// sizes, whose rows a merge left behind. A startup sweep clears each once
// the file is gone or found again, so they count until then.
func (db *DB) DownloadOrphans(ctx context.Context) (map[string]int64, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT file, size FROM download_orphan`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var file string
		var size int64
		if err := rows.Scan(&file, &size); err != nil {
			return nil, err
		}
		out[file] = size
	}
	return out, rows.Err()
}

// ClearDownloadOrphan drops a ledger row, whether the file was confirmed
// removed, is not there, or is claimed again by a done download.
func (db *DB) ClearDownloadOrphan(ctx context.Context, file string) error {
	_, err := db.w.ExecContext(ctx, `DELETE FROM download_orphan WHERE file = ?`, file)
	return err
}

// readDownloadsQuery selects the downloads among chapters ?1 that ?3 and
// every follower of the manga, with it in their library or as an edition of
// a work in their library, can lose under setting ?2.
const readDownloadsQuery = `SELECT d.chapter_id FROM download d JOIN chapter c ON c.id = d.chapter_id
	WHERE d.chapter_id IN (SELECT value FROM json_each(?1)) AND c.missing_since IS NULL
	AND d.retention < 2
	AND NOT EXISTS (SELECT 1 FROM download_ahead a WHERE a.chapter_id = c.id AND a.user_id <> ?3)
	AND NOT EXISTS (SELECT 1 FROM page_bookmark p WHERE p.chapter_id = c.id)
	AND NOT EXISTS (SELECT 1 FROM chapter_state s WHERE s.chapter_id = c.id AND s.bookmarked)
	AND NOT EXISTS (
		SELECT 1 FROM (SELECT user_id FROM library_entry WHERE manga_id = c.manga_id
			UNION SELECT wm.user_id FROM work_member wm WHERE wm.manga_id = c.manga_id AND EXISTS (
				SELECT 1 FROM work_member wo JOIN library_entry e ON e.user_id = wo.user_id AND e.manga_id = wo.manga_id
				WHERE wo.user_id = wm.user_id AND wo.work_id = wm.work_id)
			UNION SELECT ?3) u
		WHERE NOT EXISTS (SELECT 1 FROM user_setting o WHERE o.user_id = u.user_id AND o.key = ?2 AND o.value = 'true')
		OR NOT EXISTS (SELECT 1 FROM chapter_state s WHERE s.user_id = u.user_id AND s.chapter_id = c.id AND s.read))
	ORDER BY d.chapter_id`

// DeleteReadDownloads deletes the downloads of chapters that reader has
// just read and nobody wants kept, and returns them; files are the
// caller's to remove. Queued and running downloads go too, or the file
// would arrive after the read and stay. Downloads are shared, so a
// download goes only when the reader and everyone with the manga in their
// library, directly or through a work, have the user setting optIn stored
// as true and have read the chapter, no user bookmarked it, and the source
// still lists it: a chapter it withdrew may exist nowhere else. Settings
// are read in the deleting transaction, so a follower who has just turned
// optIn off is heard.
func (db *DB) DeleteReadDownloads(ctx context.Context, reader model.UserID, chapters []model.ChapterID, optIn string) ([]Download, error) {
	chapterList, err := json.Marshal(chapters)
	if err != nil {
		return nil, err
	}
	// Most finished chapters were never downloaded: spare them the write
	// lock.
	var found bool
	if err := db.r.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM download WHERE chapter_id IN (SELECT value FROM json_each(?)))`,
		string(chapterList)).Scan(&found); err != nil || !found {
		return nil, err
	}
	var out []Download
	err = db.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, readDownloadsQuery, string(chapterList), optIn, reader)
		if err != nil {
			return err
		}
		var ids []model.ChapterID
		for rows.Next() {
			var id model.ChapterID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		out, err = removeDownloads(ctx, tx, ids, true)
		return err
	})
	return out, err
}
