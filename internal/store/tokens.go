package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// TokenPair is one access and one refresh token digest of a session.
type TokenPair struct {
	Access, Refresh               []byte
	AccessExpires, RefreshExpires time.Time
}

// ErrPasswordChanged is returned when a session would be stored for a
// password that has changed since it was checked.
var ErrPasswordChanged = errors.New("store: password changed")

// CreateSession stores a new session's tokens, provided the user's password
// hash is still hash, the one the login checked. A password change ends all
// sessions, so a login checked against the old password must not store one
// after it.
func (db *DB) CreateSession(ctx context.Context, uid model.UserID, hash string, session []byte, p TokenPair) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		var cur sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, uid).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
		}
		if err != nil {
			return err
		}
		if cur.String == "" || cur.String != hash {
			return ErrPasswordChanged
		}
		// Expired rows of this user are dropped here rather than by a sweeper.
		if _, err := tx.ExecContext(ctx, `DELETE FROM token WHERE user_id = ? AND expires_at <= ?`, uid, now()); err != nil {
			return err
		}
		return insertPair(ctx, tx, uid, session, p)
	})
}

func insertPair(ctx context.Context, tx *sql.Tx, uid model.UserID, session []byte, p TokenPair) error {
	for _, t := range []struct {
		kind    string
		digest  []byte
		expires time.Time
	}{{"access", p.Access, p.AccessExpires}, {"refresh", p.Refresh, p.RefreshExpires}} {
		_, err := tx.ExecContext(ctx, `INSERT INTO token (digest, user_id, session, kind, expires_at) VALUES (?, ?, ?, ?, ?)`,
			t.digest, uid, session, t.kind, t.expires.UnixMilli())
		if isForeignKeyViolation(err) {
			return fmt.Errorf("%w: user %d", model.ErrNotFound, uid)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// AccessTokenUser returns the user owning an unexpired access token.
func (db *DB) AccessTokenUser(ctx context.Context, digest []byte) (model.User, error) {
	u, _, err := db.AccessTokenIdentity(ctx, digest)
	return u, err
}

// AccessTokenIdentity returns the user and session of an unexpired access token.
func (db *DB) AccessTokenIdentity(ctx context.Context, digest []byte) (model.User, string, error) {
	var session string
	u, err := scanUser(db.r.QueryRowContext(ctx, `SELECT u.id, u.name, u.role, u.is_local, u.created_at, t.session
		FROM token t JOIN users u ON u.id = t.user_id
		WHERE t.digest = ? AND t.kind = 'access' AND t.expires_at > ?`, digest, now()), &session)
	return u, session, err
}

// SessionExists checks whether a session still has tokens after stream registration.
func (db *DB) SessionExists(ctx context.Context, uid model.UserID, session string) (bool, error) {
	var exists bool
	err := db.r.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM token WHERE session = ? AND user_id = ?)`,
		[]byte(session), uid).Scan(&exists)
	return exists, err
}

// RotateRefresh issues a session's next token pair when its unexpired
// refresh token is presented. The presented token stays valid until its
// successor is used: a refresh whose reply was lost or cancelled leaves the
// client holding the old token, and retrying with it must not log the user
// out. Using it again voids the successor it was given before, so a session
// has at most two live refresh tokens, and once the newer one is used the
// older is gone. Access tokens already handed out stay valid until they
// expire, so requests in flight during a refresh do not fail.
func (db *DB) RotateRefresh(ctx context.Context, refresh []byte, next TokenPair) (model.User, error) {
	var u model.User
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var session []byte
		err := tx.QueryRowContext(ctx, `SELECT user_id, session FROM token WHERE digest = ? AND kind = 'refresh' AND expires_at > ?`,
			refresh, now()).Scan(&u.ID, &session)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM token WHERE session = ? AND digest != ? AND (kind = 'refresh' OR expires_at <= ?)`,
			session, refresh, now()); err != nil {
			return err
		}
		if err := insertPair(ctx, tx, u.ID, session, next); err != nil {
			return err
		}
		u, err = scanUser(tx.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, u.ID))
		return err
	})
	return u, err
}

// RevokeSession deletes every token of the session the given token belongs to
// and returns the session ID. An unknown token returns an empty session ID.
func (db *DB) RevokeSession(ctx context.Context, digest []byte) (string, error) {
	var session string
	err := db.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `DELETE FROM token WHERE session = (SELECT session FROM token WHERE digest = ?)
			RETURNING session`, digest).Scan(&session)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return session, err
}

// Credentials returns a user and their password hash by name. A user
// without a password (the local user) has an empty hash.
func (db *DB) Credentials(ctx context.Context, name string) (model.User, string, error) {
	var hash sql.NullString
	var u model.User
	var created int64
	err := db.r.QueryRowContext(ctx, `SELECT `+userColumns+`, password_hash FROM users WHERE name = ?`, name).
		Scan(&u.ID, &u.Name, &u.Role, &u.IsLocal, &created, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return u, "", model.ErrNotFound
	}
	u.CreatedAt = fromMillis(created)
	return u, hash.String, err
}

// SetPassword replaces a user's password hash and ends all their sessions.
func (db *DB) SetPassword(ctx context.Context, uid model.UserID, hash string) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ? AND is_local = 0`, hash, uid)
		if err != nil {
			return err
		}
		if err := requireAffected(res); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM token WHERE user_id = ?`, uid)
		return err
	})
}

// Users lists accounts, the local user excluded.
func (db *DB) Users(ctx context.Context) ([]model.User, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT `+userColumns+` FROM users WHERE is_local = 0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CreateFirstAdmin creates an admin only while no account exists, so the
// setup endpoint cannot be replayed once someone has claimed the server.
func (db *DB) CreateFirstAdmin(ctx context.Context, name, passwordHash string) (model.User, error) {
	if err := checkName(name); err != nil {
		return model.User{}, err
	}
	var u model.User
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE is_local = 0`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("%w: server already set up", model.ErrConflict)
		}
		var err error
		u, err = scanUser(tx.QueryRowContext(ctx, `INSERT INTO users (id, name, role, password_hash, created_at) VALUES (`+nextUserID+`, ?, 'admin', ?, ?)
			RETURNING `+userColumns, name, passwordHash, now()))
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: user %q exists", model.ErrConflict, name)
		}
		return err
	})
	return u, err
}
