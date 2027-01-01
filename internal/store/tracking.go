package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

const loginColumns = `tracker, remote_user, username, access_token, refresh_token, expires_at, expired, score_format`

func scanLogin(sc interface{ Scan(...any) error }) (model.TrackerLogin, error) {
	var l model.TrackerLogin
	var expires sql.NullInt64
	err := sc.Scan(&l.Tracker, &l.RemoteUser, &l.Username, &l.AccessToken, &l.RefreshToken, &expires, &l.Expired, &l.ScoreFormat)
	l.ExpiresAt = fromNullMillis(expires)
	return l, err
}

// TrackerLogins returns the user's tracker logins.
func (db *DB) TrackerLogins(ctx context.Context, uid model.UserID) ([]model.TrackerLogin, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT `+loginColumns+` FROM tracker_login WHERE user_id = ? ORDER BY tracker`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TrackerLogin
	for rows.Next() {
		l, err := scanLogin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// TrackerLogin returns the user's login to tracker, or ErrNotFound.
func (db *DB) TrackerLogin(ctx context.Context, uid model.UserID, tracker model.TrackerID) (model.TrackerLogin, error) {
	l, err := scanLogin(db.r.QueryRowContext(ctx, `SELECT `+loginColumns+` FROM tracker_login WHERE user_id = ? AND tracker = ?`, uid, tracker))
	if errors.Is(err, sql.ErrNoRows) {
		return l, fmt.Errorf("%w: not logged in to tracker %d", model.ErrNotFound, tracker)
	}
	return l, err
}

// SaveTrackerLogin stores the user's login, replacing any earlier one.
func (db *DB) SaveTrackerLogin(ctx context.Context, uid model.UserID, l model.TrackerLogin) error {
	_, err := db.w.ExecContext(ctx, `INSERT INTO tracker_login (user_id, `+loginColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, tracker) DO UPDATE SET remote_user = excluded.remote_user,
			username = excluded.username, access_token = excluded.access_token,
			refresh_token = excluded.refresh_token, expires_at = excluded.expires_at,
			expired = excluded.expired, score_format = excluded.score_format`,
		uid, l.Tracker, l.RemoteUser, l.Username, l.AccessToken, l.RefreshToken, nullMillis(l.ExpiresAt), l.Expired, l.ScoreFormat)
	return err
}

// RenewTrackerLogin puts renewed tokens on the login, but only if it is
// still the one whose access token was renewed: a logout or a new login
// while the renewal ran wins. ok reports whether the tokens were stored.
func (db *DB) RenewTrackerLogin(ctx context.Context, uid model.UserID, tracker model.TrackerID, oldAccess string, fresh model.TrackerLogin) (ok bool, err error) {
	res, err := db.w.ExecContext(ctx, `UPDATE tracker_login SET access_token = ?, refresh_token = ?, expires_at = ?
		WHERE user_id = ? AND tracker = ? AND access_token = ? AND NOT expired`,
		fresh.AccessToken, fresh.RefreshToken, nullMillis(fresh.ExpiresAt), uid, tracker, oldAccess)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MarkTrackerLoginExpired flags the login as refused by the tracker, unless
// it has been replaced since accessToken was read.
// It reports whether the login was usable until now.
func (db *DB) MarkTrackerLoginExpired(ctx context.Context, uid model.UserID, tracker model.TrackerID, accessToken string) (bool, error) {
	res, err := db.w.ExecContext(ctx, `UPDATE tracker_login SET expired = 1
		WHERE user_id = ? AND tracker = ? AND access_token = ? AND NOT expired`, uid, tracker, accessToken)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteTrackerLogin logs the user out of tracker. Track records stay.
func (db *DB) DeleteTrackerLogin(ctx context.Context, uid model.UserID, tracker model.TrackerID) error {
	_, err := db.w.ExecContext(ctx, `DELETE FROM tracker_login WHERE user_id = ? AND tracker = ?`, uid, tracker)
	return err
}

const trackColumns = `id, user_id, manga_id, tracker, remote_id, library_id, title, url, status,
	last_chapter_read, total_chapters, score, started_at, finished_at, private`

func qualifyColumns(cols, alias string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

var qualifiedTrackColumns = qualifyColumns(trackColumns, "t")

func scanTrack(sc interface{ Scan(...any) error }) (model.Track, error) {
	var t model.Track
	var started, finished sql.NullInt64
	err := sc.Scan(&t.ID, &t.UserID, &t.MangaID, &t.Tracker, &t.RemoteID, &t.LibraryID, &t.Title, &t.URL, &t.Status,
		&t.LastChapterRead, &t.TotalChapters, &t.Score, &started, &finished, &t.Private)
	t.StartedAt, t.FinishedAt = fromNullMillis(started), fromNullMillis(finished)
	return t, err
}

// Tracks returns the user's track records of the given manga, or of all
// manga when none are given.
func (db *DB) Tracks(ctx context.Context, uid model.UserID, manga ...model.MangaID) ([]model.Track, error) {
	return db.TracksExcludingSource(ctx, uid, 0, manga...)
}

// TracksExcludingSource behaves like Tracks while excluding any manga
// belonging to excludeSource, or belonging to a user work that contains a
// member in excludeSource, when excludeSource is non-zero.
func (db *DB) TracksExcludingSource(ctx context.Context, uid model.UserID, excludeSource model.SourceID, manga ...model.MangaID) ([]model.Track, error) {
	var q string
	var args []any
	if excludeSource == 0 {
		q = `SELECT ` + trackColumns + ` FROM track WHERE user_id = ?`
		args = []any{uid}
		if len(manga) > 0 {
			q += ` AND manga_id IN (` + placeholders(len(manga)) + `)`
			args = append(args, anySlice(manga)...)
		}
		q += ` ORDER BY manga_id, tracker`
	} else {
		q = `SELECT ` + qualifiedTrackColumns + ` FROM track t JOIN manga m ON m.id = t.manga_id
			WHERE t.user_id = ? AND m.source_id <> ?
			AND NOT EXISTS (
				SELECT 1 FROM work_member wm
				JOIN work_member wm2 ON wm2.user_id = wm.user_id AND wm2.work_id = wm.work_id
				JOIN manga m2 ON m2.id = wm2.manga_id
				WHERE wm.user_id = t.user_id AND wm.manga_id = t.manga_id AND m2.source_id = ?
			)`
		args = []any{uid, excludeSource, excludeSource}
		if len(manga) > 0 {
			q += ` AND t.manga_id IN (` + placeholders(len(manga)) + `)`
			args = append(args, anySlice(manga)...)
		}
		q += ` ORDER BY t.manga_id, t.tracker`
	}
	rows, err := db.r.QueryContext(ctx, q, args...)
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

// Track returns one of the user's track records, or ErrNotFound.
func (db *DB) Track(ctx context.Context, uid model.UserID, id model.TrackID) (model.Track, error) {
	t, err := scanTrack(db.r.QueryRowContext(ctx, `SELECT `+trackColumns+` FROM track WHERE user_id = ? AND id = ?`, uid, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, fmt.Errorf("%w: track %d", model.ErrNotFound, id)
	}
	return t, err
}

// SaveTrack stores t as the user's only record of its manga on its
// tracker, replacing an earlier one, and returns it with its id. The
// imported backup entry is kept unless t is bound to another entry.
func (db *DB) SaveTrack(ctx context.Context, t model.Track) (model.Track, error) {
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var err error
		t, err = saveTrack(ctx, tx, t)
		return err
	})
	return t, err
}

func saveTrack(ctx context.Context, tx *sql.Tx, t model.Track) (model.Track, error) {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM manga WHERE id = ?`, t.MangaID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Track{}, fmt.Errorf("%w: manga %d", model.ErrNotFound, t.MangaID)
	}
	if err != nil {
		return model.Track{}, err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO track (user_id, manga_id, tracker, remote_id, library_id, title, url,
			status, last_chapter_read, total_chapters, score, started_at, finished_at, private)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, manga_id, tracker) DO UPDATE SET remote_id = excluded.remote_id,
			library_id = excluded.library_id, title = excluded.title, url = excluded.url,
			status = excluded.status, last_chapter_read = excluded.last_chapter_read,
			total_chapters = excluded.total_chapters, score = excluded.score,
			started_at = excluded.started_at, finished_at = excluded.finished_at, private = excluded.private,
			backup = iif(remote_id = excluded.remote_id, backup, NULL)
		RETURNING id`,
		t.UserID, t.MangaID, t.Tracker, t.RemoteID, t.LibraryID, t.Title, t.URL, t.Status, t.LastChapterRead,
		t.TotalChapters, t.Score, nullMillis(t.StartedAt), nullMillis(t.FinishedAt), t.Private).Scan(&t.ID)
	return t, err
}

// copyTracks gives manga to the user's records of manga from on trackers
// to has none on yet.
const copyTracks = `INSERT OR IGNORE INTO track (user_id, manga_id, tracker, remote_id, library_id, title, url,
		status, last_chapter_read, total_chapters, score, started_at, finished_at, private, backup)
	SELECT user_id, ?3, tracker, remote_id, library_id, title, url,
		status, last_chapter_read, total_chapters, score, started_at, finished_at, private, backup
	FROM track WHERE user_id = ?1 AND manga_id = ?2`

// ReadProgress is how far a user has read a manga.
type ReadProgress struct {
	Any     bool      // some chapter is read
	Highest float64   // the highest chapter number read, 0 if none is known
	First   time.Time // the earliest last-read time of a read chapter, zero if unknown
}

// ReadProgress reports how far the user has read the manga.
func (db *DB) ReadProgress(ctx context.Context, uid model.UserID, manga model.MangaID) (ReadProgress, error) {
	var p ReadProgress
	var highest sql.NullFloat64
	var first sql.NullInt64
	err := db.r.QueryRowContext(ctx, `SELECT count(*) > 0, max(CASE WHEN c.number > 0 THEN c.number END), min(s.last_read_at)
		FROM chapter_state s JOIN chapter c ON c.id = s.chapter_id
		WHERE s.user_id = ? AND c.manga_id = ? AND s.read`, uid, manga).Scan(&p.Any, &highest, &first)
	p.Highest, p.First = highest.Float64, fromNullMillis(first)
	return p, err
}
