package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/MERURUXD/shiki/internal/model"
)

// LocalUserName is the name of the implicit user of embedded mode.
const LocalUserName = "local"

const userColumns = `id, name, role, is_local, created_at`

func scanUser(row interface{ Scan(...any) error }, extra ...any) (model.User, error) {
	var u model.User
	var created int64
	err := row.Scan(append([]any{&u.ID, &u.Name, &u.Role, &u.IsLocal, &created}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return u, model.ErrNotFound
	}
	u.CreatedAt = fromMillis(created)
	return u, err
}

// CreateUser adds an account. passwordHash is stored as given; hashing is
// the caller's job so this package never sees a plain password.
func (db *DB) CreateUser(ctx context.Context, name string, role model.Role, passwordHash string) (model.User, error) {
	name = strings.TrimSpace(name)
	if name == "" || !role.Valid() {
		return model.User{}, fmt.Errorf("%w: user name and role are required", model.ErrInvalid)
	}
	if err := checkName(name); err != nil {
		return model.User{}, err
	}
	row := db.w.QueryRowContext(ctx, `INSERT INTO users (id, name, role, password_hash, created_at) VALUES (`+nextUserID+`, ?, ?, ?, ?)
		RETURNING `+userColumns, name, role, passwordHash, now())
	u, err := scanUser(row)
	if isUniqueViolation(err) {
		return model.User{}, fmt.Errorf("%w: user %q exists", model.ErrConflict, name)
	}
	return u, err
}

// nextUserID numbers a new user past every id ever used, so nothing left
// keyed by a deleted user's id reaches a new account.
const nextUserID = `(SELECT max(coalesce((SELECT max(id) FROM users), 0), id) + 1 FROM user_id_floor)`

// checkName keeps accounts off the local user's name, which names are unique
// on regardless of case; taking it would stop the data directory from ever
// opening in embedded mode.
func checkName(name string) error {
	if strings.EqualFold(name, LocalUserName) {
		return fmt.Errorf("%w: user name %q is reserved", model.ErrInvalid, name)
	}
	return nil
}

// EnsureLocalUser returns the implicit local user, creating it on first use.
func (db *DB) EnsureLocalUser(ctx context.Context) (model.User, error) {
	_, err := db.w.ExecContext(ctx, `INSERT INTO users (id, name, role, is_local, created_at) VALUES (`+nextUserID+`, ?, 'admin', 1, ?)
		ON CONFLICT (is_local) WHERE is_local = 1 DO NOTHING`, LocalUserName, now())
	if isUniqueViolation(err) {
		return model.User{}, fmt.Errorf("%w: a regular user is named %q", model.ErrConflict, LocalUserName)
	}
	if err != nil {
		return model.User{}, err
	}
	return scanUser(db.r.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE is_local = 1`))
}

func (db *DB) User(ctx context.Context, id model.UserID) (model.User, error) {
	return scanUser(db.r.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, id))
}

// DeleteUser removes an account and all of its personal data. The local
// user is not an account and cannot be deleted. It returns any speculative
// (retention = 0) download chapters that lost their last download_ahead
// reference due to the cascaded deletion (both in-flight ones to cancel and
// queued/failed ones deleted by the download_ahead_release trigger).
func (db *DB) DeleteUser(ctx context.Context, id model.UserID) (DownloadAheadRelease, error) {
	var released DownloadAheadRelease
	err := db.tx(ctx, func(tx *sql.Tx) error {
		released = DownloadAheadRelease{}
		dropped, err := userDownloadAheadChapters(ctx, tx, id)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ? AND is_local = 0`, id)
		if err != nil {
			return err
		}
		if err := requireAffected(res); err != nil {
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
		return DownloadAheadRelease{}, err
	}
	return released, nil
}

func requireAffected(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return model.ErrNotFound
	}
	return nil
}
