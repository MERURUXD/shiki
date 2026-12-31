package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/auth"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

const (
	accessPrefix  = "shk_a_"
	refreshPrefix = "shk_r_"
)

type sessionKey struct{}

var errInactiveAccessToken = &httpError{http.StatusUnauthorized, api.CodeUnauthorized, "token expired or revoked"}

func (s *server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.LocalUser != nil {
			next.ServeHTTP(w, r.WithContext(withUser(r.Context(), *s.LocalUser)))
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !strings.HasPrefix(token, accessPrefix) {
			writeError(w, http.StatusUnauthorized, api.CodeUnauthorized, "authentication required")
			return
		}
		u, session, err := s.DB.AccessTokenIdentity(r.Context(), auth.Digest(token))
		if errors.Is(err, model.ErrNotFound) {
			writeError(w, errInactiveAccessToken.status, errInactiveAccessToken.code, errInactiveAccessToken.msg)
			return
		}
		if err != nil && r.Context().Err() != nil {
			return // client gone
		}
		if err != nil {
			s.log.Error("token lookup failed", "err", err)
			writeError(w, http.StatusInternalServerError, api.CodeInternal, "internal error")
			return
		}
		ctx := context.WithValue(withUser(r.Context(), u), sessionKey{}, session)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if currentUser(r).Role != model.RoleAdmin {
			writeError(w, http.StatusForbidden, api.CodeForbidden, "admin only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) info(w http.ResponseWriter, r *http.Request) error {
	users, err := s.DB.Users(r.Context())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, api.ServerInfo{
		Name: "Shiki", Version: s.Version, APILevel: api.Level, InstanceID: s.InstanceID,
		AuthRequired:  s.LocalUser == nil,
		SetupRequired: s.LocalUser == nil && len(users) == 0,
	})
}

// setup creates the first admin. It needs the setup token the server wrote
// into its data directory, so a fresh server reachable from the network
// cannot be claimed by whoever connects first.
func (s *server) setup(w http.ResponseWriter, r *http.Request) error {
	if s.LocalUser != nil {
		return badRequest("embedded mode needs no setup")
	}
	var req api.SetupRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if s.SetupToken == "" || subtle.ConstantTimeCompare([]byte(req.SetupToken), []byte(s.SetupToken)) != 1 {
		return errForbidden
	}
	if err := validCredentials(req.Credentials); err != nil {
		return err
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		return err
	}
	u, err := s.DB.CreateFirstAdmin(r.Context(), req.Name, hash)
	if err != nil {
		return err
	}
	if s.SetupDone != nil {
		s.SetupDone()
	}
	return s.startSession(w, r, u, hash)
}

func validCredentials(c api.Credentials) error {
	if strings.TrimSpace(c.Name) == "" || c.Name != strings.TrimSpace(c.Name) {
		return badRequest("name must be non-empty without surrounding spaces")
	}
	return validPassword(c.Password)
}

func validPassword(p string) error {
	if len(p) < 8 {
		return badRequest("password must have at least 8 characters")
	}
	return nil
}

// dummyHash keeps login time the same whether or not the name exists. New
// makes it ahead of the first login, which would otherwise take twice as
// long when the name is unknown.
var dummyHash = sync.OnceValue(func() string {
	h, _ := auth.HashPassword("not a real password")
	return h
})

func (s *server) login(w http.ResponseWriter, r *http.Request) error {
	if s.LocalUser != nil {
		return badRequest("embedded mode needs no login")
	}
	var c api.Credentials
	if err := decodeJSON(w, r, &c); err != nil {
		return err
	}
	u, hash, err := s.DB.Credentials(r.Context(), c.Name)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return err
	}
	// Unknown names, and accounts without a password (the embedded-mode
	// local user, when its data directory is served standalone), still
	// pay for a check against a dummy hash so they cannot be told apart,
	// but can never succeed.
	known := hash != ""
	if !known {
		hash = dummyHash()
	}
	ok, err := s.checkPassword(r, hash, c.Password, known)
	if err != nil {
		return err
	}
	if !ok {
		return errWrongCredentials
	}
	err = s.startSession(w, r, u, hash)
	if errors.Is(err, store.ErrPasswordChanged) {
		return errWrongCredentials
	}
	return err
}

func (s *server) newPair() (access, refresh string, p store.TokenPair) {
	access, p.Access = auth.NewToken(accessPrefix)
	refresh, p.Refresh = auth.NewToken(refreshPrefix)
	now := time.Now()
	p.AccessExpires, p.RefreshExpires = now.Add(s.AccessTTL), now.Add(s.RefreshTTL)
	return access, refresh, p
}

var errWrongCredentials = &httpError{http.StatusUnauthorized, api.CodeUnauthorized, "wrong name or password"}

// startSession signs u in. hash is the password hash the request checked.
func (s *server) startSession(w http.ResponseWriter, r *http.Request, u model.User, hash string) error {
	access, refresh, pair := s.newPair()
	session := make([]byte, 16)
	rand.Read(session)
	if err := s.DB.CreateSession(r.Context(), u.ID, hash, session, pair); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, api.Session{AccessToken: access, RefreshToken: refresh, ExpiresIn: int(s.AccessTTL.Seconds()), User: toAPIUser(u)})
}

func (s *server) refresh(w http.ResponseWriter, r *http.Request) error {
	if s.LocalUser != nil {
		return badRequest("embedded mode needs no refresh")
	}
	var req api.RefreshRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	access, refresh, pair := s.newPair()
	u, err := s.DB.RotateRefresh(r.Context(), auth.Digest(req.RefreshToken), pair)
	if errors.Is(err, model.ErrNotFound) {
		return &httpError{http.StatusUnauthorized, api.CodeUnauthorized, "refresh token expired or revoked"}
	}
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, api.Session{AccessToken: access, RefreshToken: refresh, ExpiresIn: int(s.AccessTTL.Seconds()), User: toAPIUser(u)})
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) error {
	if s.LocalUser != nil {
		return badRequest("embedded mode needs no logout")
	}
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		session, err := s.DB.RevokeSession(r.Context(), auth.Digest(token))
		if err != nil {
			return err
		}
		if session != "" {
			s.stopUserEventStreams(currentUser(r).ID, session)
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) me(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, http.StatusOK, toAPIUser(currentUser(r)))
}

// setOwnPassword asks for the current password so a leaked access token
// cannot be turned into a lasting account takeover.
func (s *server) setOwnPassword(w http.ResponseWriter, r *http.Request) error {
	u := currentUser(r)
	if u.IsLocal {
		return badRequest("the local user has no password")
	}
	var req api.SetPasswordRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	_, hash, err := s.DB.Credentials(r.Context(), u.Name)
	if err != nil {
		return err
	}
	ok, err := s.checkPassword(r, hash, req.CurrentPassword, hash != "")
	if err != nil {
		return err
	}
	if !ok {
		return &httpError{http.StatusForbidden, api.CodeForbidden, "current password is wrong"}
	}
	return s.setPassword(w, r, u.ID, req.Password)
}

func (s *server) setUserPassword(w http.ResponseWriter, r *http.Request) error {
	if s.LocalUser != nil {
		return badRequest("embedded mode has no user accounts")
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req api.SetPasswordRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	return s.setPassword(w, r, model.UserID(id), req.Password)
}

// setPassword ends every session of the user, the caller's own included.
func (s *server) setPassword(w http.ResponseWriter, r *http.Request, uid model.UserID, password string) error {
	if err := validPassword(password); err != nil {
		return err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	// A new session can be created as soon as the password change commits.
	// Its streams must register after the old streams have been stopped.
	s.eventAdmission.Lock()
	err = s.DB.SetPassword(r.Context(), uid, hash)
	if err == nil {
		s.stopUserEventStreams(uid, "")
	}
	s.eventAdmission.Unlock()
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) listUsers(w http.ResponseWriter, r *http.Request) error {
	if s.LocalUser != nil {
		return badRequest("embedded mode has no user accounts")
	}
	users, err := s.DB.Users(r.Context())
	if err != nil {
		return err
	}
	out := make([]api.User, len(users))
	for i, u := range users {
		out[i] = toAPIUser(u)
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *server) createUser(w http.ResponseWriter, r *http.Request) error {
	if s.LocalUser != nil {
		return badRequest("embedded mode has no user accounts")
	}
	var req api.CreateUserRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if err := validCredentials(api.Credentials{Name: req.Name, Password: req.Password}); err != nil {
		return err
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		return err
	}
	u, err := s.DB.CreateUser(r.Context(), req.Name, model.Role(req.Role), hash)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, toAPIUser(u))
}

func (s *server) deleteUser(w http.ResponseWriter, r *http.Request) error {
	if s.LocalUser != nil {
		return badRequest("embedded mode has no user accounts")
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	if model.UserID(id) == currentUser(r).ID {
		return badRequest("cannot delete yourself")
	}
	uid := model.UserID(id)
	if s.Sources != nil {
		err = s.Sources.ReleaseDownloadAhead(func() (store.DownloadAheadRelease, error) {
			return s.DB.DeleteUser(r.Context(), uid)
		})
	} else {
		_, err = s.DB.DeleteUser(r.Context(), uid)
	}
	if err != nil {
		return err
	}
	s.stopUserEventStreams(uid, "")
	s.jobs.CancelOwner(uid)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// startUserJob registers a personal background job first so a concurrent
// deleteUser's CancelOwner sees and cancels it, then re-checks in the database
// that the caller's session or account is still active before launching fn.
func (s *server) startUserJob(r *http.Request, kind string, fn jobs.Func) (jobs.Job, error) {
	uid := currentUser(r).ID
	session, _ := r.Context().Value(sessionKey{}).(string)
	j, err := s.jobs.StartGuarded(uid, kind, func(jobCtx context.Context) error {
		checkCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(jobCtx, cancel)
		defer stop()

		if session != "" {
			exists, err := s.DB.SessionExists(checkCtx, uid, session)
			if err != nil {
				return err
			}
			if !exists {
				return errInactiveAccessToken
			}
			return nil
		}
		if _, err := s.DB.User(checkCtx, uid); err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return errInactiveAccessToken
			}
			return err
		}
		return nil
	}, fn)
	if errors.Is(err, jobs.ErrCancelled) {
		return jobs.Job{}, errInactiveAccessToken
	}
	return j, err
}

func toAPIUser(u model.User) api.User {
	return api.User{ID: int64(u.ID), Name: u.Name, Role: string(u.Role), IsLocal: u.IsLocal, CreatedAt: u.CreatedAt}
}
