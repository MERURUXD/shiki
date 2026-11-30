package shiki

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/auth"
)

func TestMain(m *testing.M) {
	auth.Iterations = 1000
	os.Exit(m.Run())
}

func open(t *testing.T, opts Options) *Server {
	t.Helper()
	s, err := New(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func serve(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestSetupTokenLifecycle(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, SetupTokenFile)

	s := open(t, Options{DataDir: dir})
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(raw))
	body, _ := json.Marshal(map[string]string{"name": "admin", "password": "admin-pass-1", "setupToken": token})
	if rec := serve(t, s, "POST", "/api/v1/auth/setup", string(body)); rec.Code != 200 {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(tokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup token kept after setup: %v", err)
	}
	s.Close()

	// Once an account exists the token is gone for good.
	s = open(t, Options{DataDir: dir})
	defer s.Close()
	if _, err := os.Stat(tokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup token still present: %v", err)
	}
	var info api.ServerInfo
	json.NewDecoder(serve(t, s, "GET", "/api/v1/info", "").Body).Decode(&info)
	if info.SetupRequired || !info.AuthRequired {
		t.Fatalf("info = %+v", info)
	}
}

func TestSetupTokenChangesPerStart(t *testing.T) {
	dir := t.TempDir()
	read := func() string {
		b, err := os.ReadFile(filepath.Join(dir, SetupTokenFile))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	open(t, Options{DataDir: dir}).Close()
	first := read()
	open(t, Options{DataDir: dir}).Close()
	if read() == first {
		t.Fatal("setup token reused across starts")
	}
}

func TestEmbedded(t *testing.T) {
	dir := t.TempDir()
	s := open(t, Options{DataDir: dir, Embedded: true})
	defer s.Close()
	if _, err := os.Stat(filepath.Join(dir, SetupTokenFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("embedded mode wrote a setup token: %v", err)
	}
	rec := serve(t, s, "GET", "/api/v1/me", "")
	var me api.User
	if err := json.NewDecoder(rec.Body).Decode(&me); err != nil || rec.Code != http.StatusOK || !me.IsLocal {
		t.Fatalf("me: %d %+v %v", rec.Code, me, err)
	}
}

func TestNewRequiresDataDir(t *testing.T) {
	if _, err := New(context.Background(), Options{}); err == nil {
		t.Fatal("New with empty DataDir succeeded")
	}
}

func TestHealth(t *testing.T) {
	s := open(t, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	defer s.Close()
	rec := serve(t, s, http.MethodGet, "/api/v1/health", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if body := strings.TrimSpace(rec.Body.String()); body != `{"status":"ok"}` {
		t.Fatalf("body = %s", body)
	}
}

// TestShutdownEndsEventStreams checks that an open event stream does not
// keep http.Server.Shutdown waiting.
func TestShutdownEndsEventStreams(t *testing.T) {
	s := open(t, Options{DataDir: t.TempDir(), Embedded: true})
	defer s.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: s.Handler()}
	hs.RegisterOnShutdown(s.CloseStreams)
	go hs.Serve(ln)

	resp, err := http.Get("http://" + ln.Addr().String() + "/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if line, _ := bufio.NewReader(resp.Body).ReadString('\n'); line != ": ok\n" {
		t.Fatalf("stream did not open: %q", line)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hs.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// TestSettingsApplyAtOnceAndPersist: an admin's change takes effect without
// a restart and is still in force after one.
func TestSettingsApplyAtOnceAndPersist(t *testing.T) {
	dir := t.TempDir()
	s := open(t, Options{DataDir: dir, Embedded: true})
	closed := false
	t.Cleanup(func() {
		if !closed {
			s.Close()
		}
	})
	if rec := serve(t, s, "PATCH", "/api/v1/server/settings", `{"backupIntervalHours": 24}`); rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	// None was made before, so one is made at once.
	waitFor(t, "a scheduled backup", func() bool {
		all, _ := filepath.Glob(filepath.Join(dir, "backups", "shiki-auto-*.zip"))
		return len(all) == 1
	})
	s.Close()
	closed = true

	s = open(t, Options{DataDir: dir, Embedded: true})
	defer s.Close()
	var got api.ServerSettings
	json.NewDecoder(serve(t, s, "GET", "/api/v1/server/settings", "").Body).Decode(&got)
	if got.BackupIntervalHours != 24 {
		t.Fatalf("after restart: %+v", got)
	}
	// A restart does not make another before the period is up.
	time.Sleep(100 * time.Millisecond)
	if all, _ := filepath.Glob(filepath.Join(dir, "backups", "shiki-auto-*.zip")); len(all) != 1 {
		t.Fatalf("backups after restart: %v", all)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s", what)
		}
	}
}
