package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/auth"
	"github.com/MERURUXD/shiki/internal/jobs"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/settings"
	"github.com/MERURUXD/shiki/internal/sources"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

func TestMain(m *testing.M) {
	auth.Iterations = 1000
	os.Exit(m.Run())
}

const testSetupToken = "setup-token-for-tests"

type env struct {
	t   *testing.T
	db  *store.DB
	s   *server
	h   *Handler
	url string
	hc  *http.Client
	log *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newEnv(t *testing.T, mutate func(*Config)) *env {
	t.Helper()
	db := storetest.Open(t)
	e := &env{t: t, db: db, log: &syncBuffer{}}
	set, err := settings.Open(context.Background(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{DB: db, Settings: set, Version: "test", SetupToken: testSetupToken, ExportTempDir: filepath.Join(t.TempDir(), "exports"), Log: slog.New(slog.NewTextHandler(e.log, nil))}
	if mutate != nil {
		mutate(&cfg)
	}
	h := New(cfg)
	t.Cleanup(h.Close)
	e.s = h.s
	e.h = h
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	e.url = ts.URL
	// Not http.DefaultClient: closing any httptest server drops the default
	// transport's idle connections, which can fail a parallel test's request.
	e.hc = ts.Client()
	return e
}

// call sends body as JSON and decodes a 2xx response into out, or an error
// response into *api.Error when out is one.
func (e *env) call(method, path, token string, body, out any) int {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		buf, _ := json.Marshal(b)
		rd = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, e.url+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		var ae api.Error
		if err := json.Unmarshal(data, &ae); err != nil || ae.Code == "" {
			e.t.Fatalf("%s %s: %d with non-JSON error body %q", method, path, resp.StatusCode, data)
		}
		if p, ok := out.(*api.Error); ok {
			*p = ae
		}
		return resp.StatusCode
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			e.t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	return resp.StatusCode
}

func (e *env) want(status int, method, path, token string, body, out any) {
	e.t.Helper()
	if got := e.call(method, path, token, body, out); got != status {
		e.t.Fatalf("%s %s: status %d, want %d", method, path, got, status)
	}
}

// setupAdmin claims the server and returns the admin's session.
func (e *env) setupAdmin() api.Session {
	e.t.Helper()
	var s api.Session
	e.want(200, "POST", "/api/v1/auth/setup", "", map[string]string{"name": "admin", "password": "admin-pass-1", "setupToken": testSetupToken}, &s)
	return s
}

func (e *env) login(name, password string) api.Session {
	e.t.Helper()
	var s api.Session
	e.want(200, "POST", "/api/v1/auth/login", "", api.Credentials{Name: name, Password: password}, &s)
	return s
}

func TestSetup(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	var info api.ServerInfo
	e.want(200, "GET", "/api/v1/info", "", nil, &info)
	if !info.AuthRequired || !info.SetupRequired || info.APILevel != api.Level {
		t.Fatalf("fresh server info = %+v", info)
	}

	creds := map[string]string{"name": "admin", "password": "admin-pass-1"}
	e.want(403, "POST", "/api/v1/auth/setup", "", creds, nil)
	creds["setupToken"] = "wrong"
	e.want(403, "POST", "/api/v1/auth/setup", "", creds, nil)
	creds["setupToken"] = testSetupToken
	creds["password"] = "short"
	e.want(400, "POST", "/api/v1/auth/setup", "", creds, nil)
	e.want(400, "POST", "/api/v1/auth/setup", "", map[string]string{"name": "LOCAL", "password": "admin-pass-1", "setupToken": testSetupToken}, nil)

	s := e.setupAdmin()
	if s.User.Role != "admin" || s.AccessToken == "" || s.RefreshToken == "" || s.ExpiresIn != 900 {
		t.Fatalf("setup session = %+v", s)
	}
	var me api.User
	e.want(200, "GET", "/api/v1/me", s.AccessToken, nil, &me)
	if me.Name != "admin" {
		t.Fatalf("me = %+v", me)
	}

	// The token is single-use in effect: a claimed server stays claimed.
	creds["name"], creds["password"] = "intruder", "intruder-pass"
	e.want(409, "POST", "/api/v1/auth/setup", "", creds, nil)
	e.want(200, "GET", "/api/v1/info", "", nil, &info)
	if info.SetupRequired {
		t.Fatal("setup still required after setup")
	}
}

func TestSetupDisabledWithoutToken(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config) { c.SetupToken = "" })
	e.want(403, "POST", "/api/v1/auth/setup", "", map[string]string{"name": "admin", "password": "admin-pass-1", "setupToken": ""}, nil)
}

func TestLogin(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.setupAdmin()

	var ae api.Error
	e.want(401, "POST", "/api/v1/auth/login", "", api.Credentials{Name: "admin", Password: "wrong-pass"}, &ae)
	wrongPassword := ae.Message
	e.want(401, "POST", "/api/v1/auth/login", "", api.Credentials{Name: "nobody", Password: "wrong-pass"}, &ae)
	if ae.Message != wrongPassword {
		t.Fatalf("unknown name and wrong password give different errors: %q vs %q", ae.Message, wrongPassword)
	}
	// Names are unique regardless of case, so they log in regardless of case.
	e.want(200, "POST", "/api/v1/auth/login", "", api.Credentials{Name: "ADMIN", Password: "admin-pass-1"}, nil)

	s := e.login("admin", "admin-pass-1")
	e.want(200, "GET", "/api/v1/me", s.AccessToken, nil, nil)

	for _, bad := range []string{"", "garbage", "shk_a_forged", s.RefreshToken} {
		e.want(401, "GET", "/api/v1/me", bad, nil, nil)
	}
}

func TestRefreshRotates(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	first := e.setupAdmin()
	other := e.login("admin", "admin-pass-1")

	var next api.Session
	e.want(200, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: first.RefreshToken}, &next)
	if next.AccessToken == first.AccessToken || next.RefreshToken == first.RefreshToken || next.User.Name != "admin" {
		t.Fatalf("refresh returned %+v", next)
	}
	e.want(200, "GET", "/api/v1/me", next.AccessToken, nil, nil)
	// The old access token lives out its short lifetime so requests in
	// flight during the refresh still succeed.
	e.want(200, "GET", "/api/v1/me", first.AccessToken, nil, nil)
	// Retrying with the old refresh token, as a client that never saw the
	// reply does, works and voids the reply it lost.
	var retried api.Session
	e.want(200, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: first.RefreshToken}, &retried)
	e.want(401, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: next.RefreshToken}, nil)
	// Once its successor is used, the old refresh token is spent.
	e.want(200, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: retried.RefreshToken}, &next)
	e.want(401, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: first.RefreshToken}, nil)
	e.want(401, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: next.AccessToken}, nil)
	// Other sessions are untouched.
	e.want(200, "GET", "/api/v1/me", other.AccessToken, nil, nil)
	// Logout ends the whole session, superseded access tokens included.
	e.want(204, "POST", "/api/v1/auth/logout", next.AccessToken, nil, nil)
	e.want(401, "GET", "/api/v1/me", first.AccessToken, nil, nil)
	e.want(401, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: next.RefreshToken}, nil)
	e.want(401, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: retried.RefreshToken}, nil)
}

func TestLogout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	a := e.setupAdmin()
	b := e.login("admin", "admin-pass-1")
	e.want(204, "POST", "/api/v1/auth/logout", a.AccessToken, nil, nil)
	e.want(401, "GET", "/api/v1/me", a.AccessToken, nil, nil)
	e.want(401, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: a.RefreshToken}, nil)
	e.want(200, "GET", "/api/v1/me", b.AccessToken, nil, nil)
}

func TestExpiredTokens(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config) { c.AccessTTL, c.RefreshTTL = -time.Second, -time.Second })
	s := e.setupAdmin()
	e.want(401, "GET", "/api/v1/me", s.AccessToken, nil, nil)
	e.want(401, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: s.RefreshToken}, nil)
}

func TestUserManagement(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin := e.setupAdmin().AccessToken

	var u api.User
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "reader", Password: "reader-pass", Role: "user"}, &u)
	if u.Role != "user" || u.IsLocal {
		t.Fatalf("created %+v", u)
	}
	e.want(409, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "READER", Password: "reader-pass", Role: "user"}, nil)
	e.want(400, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "local", Password: "reader-pass", Role: "user"}, nil)
	e.want(400, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "Local", Password: "reader-pass", Role: "user"}, nil)
	e.want(400, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "x", Password: "reader-pass", Role: "root"}, nil)
	e.want(400, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: " x", Password: "reader-pass", Role: "user"}, nil)

	reader := e.login("reader", "reader-pass").AccessToken
	e.want(403, "GET", "/api/v1/users", reader, nil, nil)
	e.want(403, "POST", "/api/v1/users", reader, api.CreateUserRequest{Name: "y", Password: "reader-pass", Role: "admin"}, nil)

	var users []api.User
	e.want(200, "GET", "/api/v1/users", admin, nil, &users)
	if len(users) != 2 {
		t.Fatalf("users = %+v", users)
	}

	// An admin reset ends the user's sessions.
	e.want(204, "PUT", "/api/v1/users/"+itoa(u.ID)+"/password", admin, api.SetPasswordRequest{Password: "reset-pass-1"}, nil)
	e.want(401, "GET", "/api/v1/me", reader, nil, nil)
	reader = e.login("reader", "reset-pass-1").AccessToken

	e.want(400, "DELETE", "/api/v1/users/"+itoa(users[0].ID), admin, nil, nil) // self
	e.want(204, "DELETE", "/api/v1/users/"+itoa(u.ID), admin, nil, nil)
	e.want(404, "DELETE", "/api/v1/users/"+itoa(u.ID), admin, nil, nil)
	e.want(401, "GET", "/api/v1/me", reader, nil, nil)
	e.want(400, "DELETE", "/api/v1/users/abc", admin, nil, nil)

	// The embedded user of the same data directory is not an account.
	local, err := e.db.EnsureLocalUser(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.want(404, "DELETE", "/api/v1/users/"+itoa(int64(local.ID)), admin, nil, nil)
	e.want(404, "PUT", "/api/v1/users/"+itoa(int64(local.ID))+"/password", admin, api.SetPasswordRequest{Password: "takeover-1"}, nil)
}

func TestChangeOwnPassword(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	s := e.setupAdmin()
	e.want(403, "PUT", "/api/v1/me/password", s.AccessToken, api.SetPasswordRequest{CurrentPassword: "wrong-pass", Password: "new-pass-12"}, nil)
	e.want(400, "PUT", "/api/v1/me/password", s.AccessToken, api.SetPasswordRequest{CurrentPassword: "admin-pass-1", Password: "short"}, nil)
	e.want(204, "PUT", "/api/v1/me/password", s.AccessToken, api.SetPasswordRequest{CurrentPassword: "admin-pass-1", Password: "new-pass-12"}, nil)
	e.want(401, "GET", "/api/v1/me", s.AccessToken, nil, nil)
	e.want(401, "POST", "/api/v1/auth/login", "", api.Credentials{Name: "admin", Password: "admin-pass-1"}, nil)
	e.login("admin", "new-pass-12")
}

func TestEmbeddedMode(t *testing.T) {
	t.Parallel()
	var e *env
	e = newEnv(t, func(c *Config) {
		u, err := c.DB.EnsureLocalUser(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		c.LocalUser = &u
	})
	var info api.ServerInfo
	e.want(200, "GET", "/api/v1/info", "", nil, &info)
	if info.AuthRequired || info.SetupRequired {
		t.Fatalf("embedded info = %+v", info)
	}
	var me api.User
	e.want(200, "GET", "/api/v1/me", "", nil, &me)
	if !me.IsLocal || me.Role != "admin" || me.Name != "local" {
		t.Fatalf("embedded me = %+v", me)
	}
	e.want(400, "POST", "/api/v1/auth/login", "", api.Credentials{Name: "local", Password: "whatever-1"}, nil)
	var ae api.Error
	e.want(400, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: "shk_r_synthetic-embedded-token"}, &ae)
	if ae.Code != api.CodeInvalid {
		t.Fatalf("embedded refresh error = %+v, want code %q", ae, api.CodeInvalid)
	}
	ae = api.Error{}
	e.want(400, "POST", "/api/v1/auth/refresh", "", `{`, &ae)
	if ae.Code != api.CodeInvalid || !strings.Contains(ae.Message, "embedded mode") {
		t.Fatalf("embedded refresh malformed JSON error = %+v, want embedded mode invalid", ae)
	}
	e.want(400, "PUT", "/api/v1/me/password", "", api.SetPasswordRequest{CurrentPassword: "", Password: "new-pass-12"}, nil)

	wantEmbeddedInvalid := func(method, path, token string, body any) {
		t.Helper()
		var errResp api.Error
		e.want(400, method, path, token, body, &errResp)
		if errResp.Code != api.CodeInvalid || !strings.Contains(errResp.Message, "embedded mode") {
			t.Fatalf("%s %s: error = %+v, want code %q containing %q", method, path, errResp, api.CodeInvalid, "embedded mode")
		}
	}

	wantEmbeddedInvalid("POST", "/api/v1/auth/setup", "", map[string]string{"name": "admin", "password": "admin-pass-1", "setupToken": testSetupToken})
	wantEmbeddedInvalid("POST", "/api/v1/auth/setup", "", `{`)
	wantEmbeddedInvalid("POST", "/api/v1/auth/logout", "", nil)
	wantEmbeddedInvalid("POST", "/api/v1/auth/logout", "shk_a_synthetic-embedded-token", nil)
	wantEmbeddedInvalid("GET", "/api/v1/users", "", nil)
	wantEmbeddedInvalid("POST", "/api/v1/users", "", api.CreateUserRequest{Name: "rogue-admin", Password: "password123", Role: "admin"})
	wantEmbeddedInvalid("POST", "/api/v1/users", "", `{`)
	wantEmbeddedInvalid("PUT", "/api/v1/users/"+itoa(me.ID)+"/password", "", api.SetPasswordRequest{Password: "new-pass-1"})
	wantEmbeddedInvalid("PUT", "/api/v1/users/abc/password", "", `{`)
	wantEmbeddedInvalid("DELETE", "/api/v1/users/"+itoa(me.ID), "", nil)
	wantEmbeddedInvalid("DELETE", "/api/v1/users/abc", "", nil)

	users, err := e.db.Users(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 0 {
		t.Fatalf("embedded mode created standalone users: %+v", users)
	}
}

func TestEmbeddedModeGuardsPreserveStandaloneData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "shiki.db")
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	newServerEnv := func(mutate func(*Config)) *env {
		t.Helper()
		set, err := settings.Open(ctx, db, nil)
		if err != nil {
			t.Fatal(err)
		}
		e := &env{t: t, db: db, log: &syncBuffer{}}
		cfg := Config{DB: db, Settings: set, Version: "test", SetupToken: testSetupToken, Log: slog.New(slog.NewTextHandler(e.log, nil))}
		if mutate != nil {
			mutate(&cfg)
		}
		h := New(cfg)
		t.Cleanup(h.Close)
		e.s = h.s
		e.h = h
		ts := httptest.NewServer(h)
		t.Cleanup(ts.Close)
		e.url = ts.URL
		e.hc = ts.Client()
		return e
	}

	standalone := newServerEnv(nil)
	admin := standalone.setupAdmin()
	var reader api.User
	standalone.want(201, "POST", "/api/v1/users", admin.AccessToken, api.CreateUserRequest{Name: "reader", Password: "reader-pass-1", Role: "user"}, &reader)
	readerSession := standalone.login("reader", "reader-pass-1")

	embedded := newServerEnv(func(c *Config) {
		u, err := c.DB.EnsureLocalUser(ctx)
		if err != nil {
			t.Fatal(err)
		}
		c.LocalUser = &u
	})

	wantEmbeddedInvalid := func(method, path, token string, body any) {
		t.Helper()
		var errResp api.Error
		embedded.want(400, method, path, token, body, &errResp)
		if errResp.Code != api.CodeInvalid || !strings.Contains(errResp.Message, "embedded mode") {
			t.Fatalf("%s %s: error = %+v, want code %q containing %q", method, path, errResp, api.CodeInvalid, "embedded mode")
		}
	}

	wantEmbeddedInvalid("POST", "/api/v1/auth/setup", "", map[string]string{"name": "rogue", "password": "rogue-pass-1", "setupToken": testSetupToken})
	wantEmbeddedInvalid("POST", "/api/v1/auth/logout", admin.AccessToken, nil)
	wantEmbeddedInvalid("GET", "/api/v1/users", "", nil)
	wantEmbeddedInvalid("POST", "/api/v1/users", "", api.CreateUserRequest{Name: "rogue-admin", Password: "password123", Role: "admin"})
	wantEmbeddedInvalid("PUT", "/api/v1/users/"+itoa(reader.ID)+"/password", "", api.SetPasswordRequest{Password: "tampered-pass-1"})
	wantEmbeddedInvalid("DELETE", "/api/v1/users/"+itoa(reader.ID), "", nil)

	// Confirm standalone sessions, passwords, and accounts are untouched.
	standalone.want(200, "GET", "/api/v1/me", admin.AccessToken, nil, nil)
	standalone.want(200, "GET", "/api/v1/me", readerSession.AccessToken, nil, nil)
	standalone.login("reader", "reader-pass-1")

	var users []api.User
	standalone.want(200, "GET", "/api/v1/users", admin.AccessToken, nil, &users)
	if len(users) != 2 || users[0].Name != "admin" || users[1].Name != "reader" {
		t.Fatalf("standalone users after embedded calls = %+v, want [admin reader]", users)
	}
}

func TestEmbeddedModeRefreshPreservesStandaloneSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "shiki.db")
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	newServerEnv := func(mutate func(*Config)) *env {
		t.Helper()
		set, err := settings.Open(ctx, db, nil)
		if err != nil {
			t.Fatal(err)
		}
		e := &env{t: t, db: db, log: &syncBuffer{}}
		cfg := Config{DB: db, Settings: set, Version: "test", SetupToken: testSetupToken, Log: slog.New(slog.NewTextHandler(e.log, nil))}
		if mutate != nil {
			mutate(&cfg)
		}
		h := New(cfg)
		t.Cleanup(h.Close)
		e.s = h.s
		e.h = h
		ts := httptest.NewServer(h)
		t.Cleanup(ts.Close)
		e.url = ts.URL
		e.hc = ts.Client()
		return e
	}

	standalone := newServerEnv(nil)
	first := standalone.setupAdmin()
	var second api.Session
	standalone.want(200, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: first.RefreshToken}, &second)

	embedded := newServerEnv(func(c *Config) {
		u, err := c.DB.EnsureLocalUser(ctx)
		if err != nil {
			t.Fatal(err)
		}
		c.LocalUser = &u
	})

	// Presenting either the previous or current standalone refresh token to
	// embedded mode must fail with 400 invalid without rotating the session.
	var ae api.Error
	embedded.want(400, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: first.RefreshToken}, &ae)
	if ae.Code != api.CodeInvalid {
		t.Fatalf("embedded refresh with prior standalone token = %+v, want code %q", ae, api.CodeInvalid)
	}
	ae = api.Error{}
	embedded.want(400, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: second.RefreshToken}, &ae)
	if ae.Code != api.CodeInvalid {
		t.Fatalf("embedded refresh with current standalone token = %+v, want code %q", ae, api.CodeInvalid)
	}

	// If embedded mode had rotated first.RefreshToken, second.RefreshToken
	// would have been voided. Confirm the standalone session is still intact.
	var third api.Session
	standalone.want(200, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: second.RefreshToken}, &third)
	if third.User.Name != "admin" || third.RefreshToken == "" || third.RefreshToken == second.RefreshToken {
		t.Fatalf("standalone refresh after embedded mode = %+v", third)
	}
}

func TestRequestErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.want(404, "GET", "/api/v1/nope", "", nil, nil)
	e.want(405, "GET", "/api/v1/auth/login", "", nil, nil)
	e.want(400, "POST", "/api/v1/auth/login", "", `{"name":"a","password":"b","extra":1}`, nil)
	e.want(400, "POST", "/api/v1/auth/login", "", `{`, nil)
	e.want(413, "POST", "/api/v1/auth/login", "", `{"name":"`+strings.Repeat("a", maxJSONBody)+`"}`, nil)
}

// TestSecretsStayOutOfLogs runs a full flow and checks that no password or
// token reaches the log, even when requests fail.
func TestSecretsStayOutOfLogs(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	s := e.setupAdmin()
	e.login("admin", "admin-pass-1")
	e.call("POST", "/api/v1/auth/login", "", api.Credentials{Name: "admin", Password: "wrong-pass-9"}, nil)
	e.call("GET", "/api/v1/me", "shk_a_forged-token-value", nil, nil)
	var next api.Session
	e.want(200, "POST", "/api/v1/auth/refresh", "", api.RefreshRequest{RefreshToken: s.RefreshToken}, &next)
	e.db.Close() // force internal errors on the following requests
	e.call("GET", "/api/v1/me", next.AccessToken, nil, nil)
	e.call("POST", "/api/v1/auth/login", "", api.Credentials{Name: "admin", Password: "admin-pass-1"}, nil)

	logs := e.log.String()
	if !strings.Contains(logs, "level=ERROR") {
		t.Fatalf("expected internal errors to be logged, got %q", logs)
	}
	for _, secret := range []string{"admin-pass-1", "wrong-pass-9", testSetupToken, "forged-token-value", s.AccessToken, s.RefreshToken, next.AccessToken, next.RefreshToken} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log contains a secret: %q", logs)
		}
	}
}

func TestDeleteUserCancelsAndClearsJobs(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin := e.setupAdmin().AccessToken

	var victim, bystander api.User
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "victim", Password: "victim-pass-1", Role: "user"}, &victim)
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "bystander", Password: "bystander-pass-1", Role: "user"}, &bystander)
	bystanderToken := e.login("bystander", "bystander-pass-1").AccessToken

	victimUID := model.UserID(victim.ID)
	bystanderUID := model.UserID(bystander.ID)

	// Start a finished job for victim.
	finishedDone := make(chan struct{})
	finishedJob, err := e.s.jobs.Start(victimUID, "finished.kind", func(context.Context, func(int, int)) (any, error) {
		defer close(finishedDone)
		return "done", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-finishedDone

	// Start a running backup.import job for victim that holds s.backupSlot.
	releaseSlot, err := e.s.backupTurn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	backupStarted := make(chan struct{})
	backupCanceled := make(chan struct{})
	backupJob, err := e.s.jobs.Start(victimUID, jobBackupImport, func(ctx context.Context, _ func(int, int)) (any, error) {
		defer releaseSlot()
		close(backupStarted)
		<-ctx.Done()
		close(backupCanceled)
		return nil, ctx.Err()
	})
	if err != nil {
		releaseSlot()
		t.Fatal(err)
	}
	<-backupStarted

	// Start a running library.update job for victim.
	updateStarted := make(chan struct{})
	updateCanceled := make(chan struct{})
	updateJob, err := e.s.jobs.Start(victimUID, jobLibraryUpdate, func(ctx context.Context, _ func(int, int)) (any, error) {
		close(updateStarted)
		<-ctx.Done()
		close(updateCanceled)
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	<-updateStarted

	// Start running jobs for bystander and jobs.Everyone that must not be affected.
	bystanderRelease := make(chan struct{})
	bystanderStarted := make(chan struct{})
	bystanderJob, err := e.s.jobs.Start(bystanderUID, jobLibraryUpdate, func(ctx context.Context, _ func(int, int)) (any, error) {
		close(bystanderStarted)
		select {
		case <-bystanderRelease:
			return "ok", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-bystanderStarted
	defer close(bystanderRelease)

	sharedRelease := make(chan struct{})
	sharedStarted := make(chan struct{})
	sharedDone := make(chan jobs.Job, 1)
	go func() {
		j, _ := e.s.jobs.Run(context.Background(), jobs.Everyone, jobLibraryUpdate, func(ctx context.Context, _ func(int, int)) (any, error) {
			close(sharedStarted)
			select {
			case <-sharedRelease:
				return "shared-ok", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		sharedDone <- j
	}()
	<-sharedStarted
	defer close(sharedRelease)

	// Deleting victim must cancel victim's running jobs, free backupSlot, and drop victim's job records.
	e.want(204, "DELETE", "/api/v1/users/"+itoa(victim.ID), admin, nil, nil)

	for name, ch := range map[string]chan struct{}{
		"backup.import":  backupCanceled,
		"library.update": updateCanceled,
	} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("%s job was not canceled after deleting user", name)
		}
	}

	// Bystander can now acquire the backup slot via HTTP without being blocked by the deleted user.
	resp := e.post("/api/v1/backup/validate", bystanderToken, fictionalBackup())
	if resp.StatusCode != 200 {
		t.Fatalf("bystander backup validate status = %d, want 200", resp.StatusCode)
	}

	// Victim's finished and running jobs must all be gone from s.jobs.
	for _, id := range []string{finishedJob.ID, backupJob.ID, updateJob.ID} {
		if _, err := e.s.jobs.Get(victimUID, id); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("deleted user's job %s still present: err=%v", id, err)
		}
	}
	for _, j := range e.s.jobs.List(victimUID) {
		if j.Owner == victimUID {
			t.Fatalf("deleted user's job still listed: %+v", j)
		}
	}

	// Bystander's job and the shared Everyone job must still be running.
	if got, err := e.s.jobs.Get(bystanderUID, bystanderJob.ID); err != nil || got.State != jobs.Running {
		t.Fatalf("bystander job affected: got=%+v err=%v", got, err)
	}
	var sharedFound bool
	for _, j := range e.s.jobs.List(bystanderUID) {
		if j.Owner == jobs.Everyone && j.State == jobs.Running {
			sharedFound = true
		}
	}
	if !sharedFound {
		t.Fatal("shared Everyone job was affected by deleting a user")
	}

	// End-to-end check: multiple users importing fictitious backups then being deleted leave 0 retained records.
	file := fictionalBackup()
	for i := range 5 {
		name := "temp-user-" + itoa(int64(i))
		var u api.User
		e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: name, Password: "temp-pass-1", Role: "user"}, &u)
		tok := e.login(name, "temp-pass-1").AccessToken
		impResp := e.post("/api/v1/backup/import", tok, file)
		if impResp.StatusCode != 202 {
			t.Fatalf("import for %s: status %d", name, impResp.StatusCode)
		}
		j := decode[api.Job](t, impResp.Body)
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var cur api.Job
			e.want(200, "GET", "/api/v1/jobs/"+j.ID, tok, nil, &cur)
			if cur.State != string(jobs.Running) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("import job %s for %s did not finish", j.ID, name)
			}
		}
		e.want(204, "DELETE", "/api/v1/users/"+itoa(u.ID), admin, nil, nil)
		uid := model.UserID(u.ID)
		if _, err := e.s.jobs.Get(uid, j.ID); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("deleted user %d retained backup.import job %s: err=%v", u.ID, j.ID, err)
		}
		for _, kept := range e.s.jobs.List(uid) {
			if kept.Owner == uid {
				t.Fatalf("deleted user %d still has listed job: %+v", u.ID, kept)
			}
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestDeleteUserBlocksInFlightUserJobs(t *testing.T) {
	t.Parallel()
	rt, err := plugin.NewRuntime(context.Background(), plugin.Config{CacheDir: filepath.Join(t.TempDir(), "wasm-cache")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	e := newEnv(t, func(cfg *Config) {
		mgr, err := sources.New(sources.Config{
			DB:        cfg.DB,
			Runtime:   rt,
			Dir:       filepath.Join(t.TempDir(), "plugins"),
			Downloads: filepath.Join(t.TempDir(), "downloads"),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(mgr.Close)
		cfg.Sources = mgr
	})
	admin := e.setupAdmin().AccessToken

	var bystander api.User
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "bystander", Password: "bystander-pass-1", Role: "user"}, &bystander)
	bystanderToken := e.login("bystander", "bystander-pass-1").AccessToken

	t.Run("backup_import", func(t *testing.T) {
		var victim api.User
		e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "victim-import", Password: "victim-pass-1", Role: "user"}, &victim)
		victimToken := e.login("victim-import", "victim-pass-1").AccessToken
		victimUID := model.UserID(victim.ID)

		payload := fictionalBackup()
		pr, pw := io.Pipe()
		req, err := http.NewRequest("POST", e.url+"/api/v1/backup/import", pr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+victimToken)

		type result struct {
			status int
			err    error
		}
		resCh := make(chan result, 1)
		go func() {
			resp, err := e.hc.Do(req)
			if err != nil {
				resCh <- result{err: err}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			resCh <- result{status: resp.StatusCode}
		}()

		// Writing the first byte succeeds only after authenticate passed and readBackup acquired backupSlot.
		if _, err := pw.Write(payload[:1]); err != nil {
			t.Fatalf("write first byte: %v", err)
		}

		// Admin deletes the user while importBackup is in flight.
		e.want(204, "DELETE", "/api/v1/users/"+itoa(victim.ID), admin, nil, nil)

		// Finish streaming the backup body so importBackup proceeds past readBackup.
		if _, err := pw.Write(payload[1:]); err != nil {
			t.Fatalf("write remaining backup: %v", err)
		}
		_ = pw.Close()

		var res result
		select {
		case res = <-resCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for in-flight backup import response")
		}
		if res.err != nil {
			t.Fatalf("backup import request error: %v", res.err)
		}
		if res.status != http.StatusUnauthorized {
			t.Fatalf("in-flight backup import status = %d, want 401", res.status)
		}

		// backupSlot must be immediately free for other users.
		valResp := e.post("/api/v1/backup/validate", bystanderToken, payload)
		if valResp.StatusCode != http.StatusOK {
			t.Fatalf("bystander backup validate status = %d, want 200", valResp.StatusCode)
		}

		// Deleted user must have no job records left in s.jobs.
		for _, j := range e.s.jobs.List(victimUID) {
			if j.Owner == victimUID {
				t.Fatalf("deleted user still has job after rejected import: %+v", j)
			}
		}
	})

	t.Run("library_update", func(t *testing.T) {
		var victim api.User
		e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "victim-update", Password: "victim-pass-1", Role: "user"}, &victim)
		victimToken := e.login("victim-update", "victim-pass-1").AccessToken
		victimUID := model.UserID(victim.ID)

		pr, pw := io.Pipe()
		req, err := http.NewRequest("POST", e.url+"/api/v1/library/update", pr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+victimToken)
		req.Header.Set("Content-Type", "application/json")

		type result struct {
			status int
			err    error
		}
		resCh := make(chan result, 1)
		go func() {
			resp, err := e.hc.Do(req)
			if err != nil {
				resCh <- result{err: err}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			resCh <- result{status: resp.StatusCode}
		}()

		// Writing '{' succeeds only after authenticate passed and decodeJSON began reading the body.
		if _, err := pw.Write([]byte("{")); err != nil {
			t.Fatalf("write opening brace: %v", err)
		}

		// Admin deletes the user while updateLibrary is in flight.
		e.want(204, "DELETE", "/api/v1/users/"+itoa(victim.ID), admin, nil, nil)

		// Finish the JSON body so updateLibrary proceeds to start the job.
		if _, err := pw.Write([]byte("}")); err != nil {
			t.Fatalf("write closing brace: %v", err)
		}
		_ = pw.Close()

		var res result
		select {
		case res = <-resCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for in-flight library update response")
		}
		if res.err != nil {
			t.Fatalf("library update request error: %v", res.err)
		}
		if res.status != http.StatusUnauthorized {
			t.Fatalf("in-flight library update status = %d, want 401", res.status)
		}

		for _, j := range e.s.jobs.List(victimUID) {
			if j.Owner == victimUID {
				t.Fatalf("deleted user still has job after rejected library update: %+v", j)
			}
		}
	})
}

func TestDeleteUserCancelsUnreferencedDownloadAhead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The last cancellation from one chapter can arrive after the next
	// chapter starts fetching. Each chapter must own its gate and counters.
	type fetchGate struct {
		ready         chan struct{}
		hits, dropped atomic.Int32
	}
	gates := map[string]*fetchGate{
		"/c/c1": {ready: make(chan struct{})},
		"/c/c2": {ready: make(chan struct{})},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET api.fiction.test/list", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"items":[{"id":"1","title":"甲","cover":"https://img.fiction.test/cover.png"}]}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"1","title":"甲","cover":"https://img.fiction.test/cover.png"}`)
	})
	mux.HandleFunc("GET api.fiction.test/manga/1/chapters", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"chapters":[{"id":"c1","name":"第1话"},{"id":"c2","name":"第2话"}]}`)
	})
	mux.HandleFunc("GET api.fiction.test/chapter/{id}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"images":["https://img.fiction.test/%[1]s/p0.png","https://img.fiction.test/%[1]s/p1.png"]}`, r.PathValue("id"))
	})
	mux.HandleFunc("GET img.fiction.test/{chapter}/{file}", func(w http.ResponseWriter, r *http.Request) {
		g := gates["/c/"+r.PathValue("chapter")]
		g.hits.Add(1)
		select {
		case <-g.ready:
		case <-r.Context().Done():
			g.dropped.Add(1)
			return
		}
		w.Write([]byte("\x89PNG\r\n\x1a\n" + r.PathValue("file")))
	})

	rt, err := plugin.NewRuntime(ctx, plugin.Config{
		CacheDir:    plugintest.CacheDir(t),
		SharedCache: true,
		Transport:   plugintest.Site(t, mux),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })

	dir := t.TempDir()
	dlDir := filepath.Join(dir, "downloads")
	var mgr *sources.Manager
	e := newEnv(t, func(cfg *Config) {
		var merr error
		mgr, merr = sources.New(sources.Config{
			DB:        cfg.DB,
			Runtime:   rt,
			Dir:       filepath.Join(dir, "plugins"),
			Downloads: dlDir,
		})
		if merr != nil {
			t.Fatal(merr)
		}
		t.Cleanup(mgr.Close)
		cfg.Sources = mgr
	})

	if _, err := mgr.InstallFile(ctx, plugintest.Fiction(t, nil)); err != nil {
		t.Fatal(err)
	}
	srcs, err := e.db.Sources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var srcID model.SourceID
	for _, s := range srcs {
		if s.Key == "fiction" {
			srcID = s.ID
			break
		}
	}
	list, _, err := mgr.Browse(ctx, srcID, sources.BrowseRequest{Listing: sources.Popular, Page: 1})
	if err != nil || len(list) == 0 {
		t.Fatalf("Browse = %+v, %v", list, err)
	}
	if _, err := mgr.Refresh(ctx, list[0].ID); err != nil {
		t.Fatal(err)
	}
	chs, err := e.db.Chapters(ctx, list[0].ID)
	if err != nil || len(chs) != 2 {
		t.Fatalf("Chapters = %+v, %v", chs, err)
	}
	c1, c2 := chs[0].ID, chs[1].ID
	exclusive, shared := gates[chs[0].URL], gates[chs[1].URL]
	if exclusive == nil || shared == nil || exclusive == shared {
		t.Fatalf("unexpected chapter URLs: %q, %q", chs[0].URL, chs[1].URL)
	}

	admin := e.setupAdmin().AccessToken
	var victim1, victim2, bystander api.User
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "victim1", Password: "victim1-pass", Role: "user"}, &victim1)
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "victim2", Password: "victim2-pass", Role: "user"}, &victim2)
	e.want(201, "POST", "/api/v1/users", admin, api.CreateUserRequest{Name: "bystander", Password: "bystander-pass", Role: "user"}, &bystander)

	waitCond := func(desc string, fn func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if fn() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", desc)
	}
	cbzCount := func() int {
		entries, err := os.ReadDir(dlDir)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, ent := range entries {
			if strings.HasSuffix(ent.Name(), ".cbz") {
				n++
			}
		}
		return n
	}

	// Case 1: victim1 exclusively holds in-flight download_ahead for c1.
	// Deleting victim1 must immediately cancel the download and leave no orphan CBZ.
	if _, _, err := mgr.SetDownloadAhead(ctx, model.UserID(victim1.ID), 0, []store.DownloadChoice{{Chapter: c1}}); err != nil {
		t.Fatal(err)
	}
	waitCond("c1 in-flight fetch", func() bool { return exclusive.hits.Load() > 0 })

	e.want(204, "DELETE", "/api/v1/users/"+itoa(victim1.ID), admin, nil, nil)

	waitCond("c1 upstream cancelled", func() bool { return exclusive.dropped.Load() > 0 })
	waitCond("c1 download row removed", func() bool {
		_, derr := e.db.Download(ctx, c1)
		return errors.Is(derr, model.ErrNotFound)
	})
	if n := cbzCount(); n != 0 {
		t.Fatalf("cbz files after deleting victim1 = %d, want 0", n)
	}

	// Case 2: victim2 and bystander share in-flight download_ahead for c2.
	// Deleting victim2 must NOT cancel c2; opening the gate lets it finish.
	close(exclusive.ready)
	if _, _, err := mgr.SetDownloadAhead(ctx, model.UserID(victim2.ID), 0, []store.DownloadChoice{{Chapter: c2}}); err != nil {
		t.Fatal(err)
	}
	waitCond("c2 in-flight fetch", func() bool { return shared.hits.Load() > 0 })
	if _, _, err := mgr.SetDownloadAhead(ctx, model.UserID(bystander.ID), 0, []store.DownloadChoice{{Chapter: c2}}); err != nil {
		t.Fatal(err)
	}

	e.want(204, "DELETE", "/api/v1/users/"+itoa(victim2.ID), admin, nil, nil)
	if n := shared.dropped.Load(); n != 0 {
		t.Fatalf("shared download c2 cancelled on victim2 deletion: %d dropped requests", n)
	}
	close(shared.ready)
	waitCond("c2 finished", func() bool {
		d, derr := e.db.Download(ctx, c2)
		return derr == nil && d.State == store.DownloadDone
	})
	if n := shared.dropped.Load(); n != 0 {
		t.Fatalf("shared download c2 lost %d requests before completion", n)
	}
	if n := cbzCount(); n != 1 {
		t.Fatalf("cbz files after shared c2 finished = %d, want 1", n)
	}
}
