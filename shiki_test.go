package shiki

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/auth"
	"github.com/MERURUXD/shiki/internal/datadir"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/snapshot"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

func TestMain(m *testing.M) {
	auth.Iterations = 1000
	os.Exit(m.Run())
}

func open(t *testing.T, opts Options) *Server {
	t.Helper()
	if opts.DataDir != "" {
		dbPath := filepath.Join(opts.DataDir, "shiki.db")
		if _, err := os.Stat(dbPath); os.IsNotExist(err) {
			if entries, err := os.ReadDir(opts.DataDir); err == nil && len(entries) == 0 {
				storetest.SeedFile(t, dbPath)
			}
		}
	}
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestServerDoesNotShareDataDirectory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	first := open(t, Options{DataDir: dir, Embedded: true})
	defer func() {
		if first != nil {
			first.Close()
		}
	}()
	staged := filepath.Join(dir, "downloads", ".tmp-in-progress")
	if err := os.WriteFile(staged, []byte("fictional download"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := New(ctx, Options{DataDir: dir})
	if second != nil {
		second.Close()
	}
	if !errors.Is(err, ErrDataDirInUse) {
		t.Errorf("second startup = %v, want data directory in use", err)
	}
	if _, err := os.Stat(staged); err != nil {
		t.Errorf("second startup removed the first server's staged download: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	first = nil

	reopened := open(t, Options{DataDir: dir})
	defer reopened.Close()
}

func TestServerAndRestoreShareDataDirectoryLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s := open(t, Options{DataDir: dir})
	b, err := s.backups.Create(ctx)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "backups", b.Name)
	if _, err := snapshot.Restore(ctx, archive, dir); !errors.Is(err, datadir.ErrInUse) {
		s.Close()
		t.Fatalf("restore while running = %v, want data directory in use", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Restore(ctx, archive, dir); err != nil {
		t.Fatal(err)
	}
	reopened := open(t, Options{DataDir: dir})
	defer reopened.Close()
}

func TestFailedStartupReleasesDataDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "shiki.db")
	if err := os.WriteFile(dbPath, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := New(context.Background(), Options{DataDir: dir}); err == nil {
		s.Close()
		t.Fatal("opened corrupt database")
	}
	if err := os.Remove(dbPath); err != nil {
		t.Fatal(err)
	}
	s := open(t, Options{DataDir: dir})
	defer s.Close()
}

func TestDamagedLocalComicIndexDoesNotStopStartup(t *testing.T) {
	t.Parallel()
	for _, embedded := range []bool{true, false} {
		dir := t.TempDir()
		storetest.SeedFile(t, filepath.Join(dir, "shiki.db"))
		if err := os.WriteFile(filepath.Join(dir, "localcomic.json"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		s := open(t, Options{DataDir: dir, Embedded: embedded})
		defer s.Close()
		if rec := serve(t, s, http.MethodGet, "/api/v1/health", ""); rec.Code != http.StatusOK {
			t.Errorf("embedded %v: health = %d", embedded, rec.Code)
		}
		if !embedded {
			continue
		}
		if rec := serve(t, s, http.MethodGet, "/api/v1/local/roots", ""); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
			t.Errorf("local roots = %d %s", rec.Code, rec.Body)
		}
	}
}

func TestNewRequiresDataDir(t *testing.T) {
	t.Parallel()
	if _, err := New(context.Background(), Options{}); err == nil {
		t.Fatal("New with empty DataDir succeeded")
	}
}

func TestHealth(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

// TestShutdownInProcess: an embedding host stops the server with an event
// stream open; the stream ends, later requests are turned away and the data
// directory is free to open again.
func TestShutdownInProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := open(t, Options{DataDir: dir, Embedded: true})
	hc := &http.Client{Transport: client.InProcess(s.Handler())}
	resp, err := hc.Get("http://shiki.in-process/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	stream := bufio.NewReader(resp.Body)
	if line, _ := stream.ReadString('\n'); line != ": ok\n" {
		t.Fatalf("stream did not open: %q", line)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, stream)
		ended <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if err := <-ended; err != nil {
		t.Fatalf("stream: %v", err)
	}
	if rec := serve(t, s, "GET", "/api/v1/me", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("request after shutdown: %d %s", rec.Code, rec.Body)
	}
	open(t, Options{DataDir: dir, Embedded: true}).Close()
}

func TestShutdownInProcessWithUnreadEvents(t *testing.T) {
	t.Parallel()
	s := open(t, Options{DataDir: t.TempDir(), Embedded: true})
	closed := false
	t.Cleanup(func() {
		if !closed {
			s.Close()
		}
	})
	hc := &http.Client{Transport: client.InProcess(s.Handler())}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://shiki.in-process/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err = s.Shutdown(ctx)
	closed = true
	if err != nil {
		t.Fatalf("shutdown with unread events: %v", err)
	}
	if _, err := resp.Body.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read after shutdown: %v, want EOF", err)
	}
}

// blockingBody signals its first Read, then blocks until released.
type blockingBody struct {
	reading chan struct{}
	release chan struct{}
}

func (b *blockingBody) Read([]byte) (int, error) {
	close(b.reading)
	<-b.release
	return 0, errors.New("released")
}

// TestShutdownWaitsForRequests: Shutdown does not close while a request is
// still being served, and gives up once its ctx ends.
func TestShutdownWaitsForRequests(t *testing.T) {
	t.Parallel()
	s := open(t, Options{DataDir: t.TempDir(), Embedded: true})
	body := &blockingBody{reading: make(chan struct{}), release: make(chan struct{})}
	hc := &http.Client{Transport: client.InProcess(s.Handler())}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := hc.Post("http://shiki.in-process/api/v1/categories", "application/json", body); err == nil {
			resp.Body.Close()
		}
	}()
	<-body.reading

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown with a request in flight: %v", err)
	}
	close(body.release)
	<-done
}

// TestSettingsApplyAtOnceAndPersist: an admin's change takes effect without
// a restart and is still in force after one.
func TestSettingsApplyAtOnceAndPersist(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := open(t, Options{DataDir: dir, Embedded: true})
	closed := false
	t.Cleanup(func() {
		if !closed {
			s.Close()
		}
	})
	if rec := serve(t, s, "PATCH", "/api/v1/server/settings", `{"backupIntervalHours": 24, "libraryUpdateIntervalHours": 12}`); rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	// Neither ran before, so both run at once.
	waitFor(t, "a scheduled backup", func() bool {
		all, _ := filepath.Glob(filepath.Join(dir, "backups", "shiki-auto-*.zip"))
		return len(all) == 1
	})
	// It counts as an update of every user's library.
	waitFor(t, "a scheduled library update", func() bool {
		var st api.LibraryUpdateStatus
		json.NewDecoder(serve(t, s, "GET", "/api/v1/library/update", "").Body).Decode(&st)
		return st.LastUpdatedAt != nil
	})
	updated, _, _ := s.db.TaskRun(context.Background(), libraryUpdateTask)
	s.Close()
	closed = true

	s = open(t, Options{DataDir: dir, Embedded: true})
	defer s.Close()
	var got api.ServerSettings
	json.NewDecoder(serve(t, s, "GET", "/api/v1/server/settings", "").Body).Decode(&got)
	if got.BackupIntervalHours != 24 || got.LibraryUpdateIntervalHours != 12 {
		t.Fatalf("after restart: %+v", got)
	}
	// A restart does not run either again before its period is up.
	time.Sleep(100 * time.Millisecond)
	if all, _ := filepath.Glob(filepath.Join(dir, "backups", "shiki-auto-*.zip")); len(all) != 1 {
		t.Fatalf("backups after restart: %v", all)
	}
	if at, _, _ := s.db.TaskRun(context.Background(), libraryUpdateTask); !at.Equal(updated) {
		t.Fatalf("library updated again at %v", at)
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

// TestFailedScheduledUpdateIsRetriedSoon: a run that fails puts back the
// time of the previous one, so the schedule retries within the hour
// instead of a full period later.
func TestFailedScheduledUpdateIsRetriedSoon(t *testing.T) {
	t.Parallel()
	s := open(t, Options{DataDir: t.TempDir(), Embedded: true})
	defer s.Close()
	ctx := context.Background()
	prev := time.Now().Add(-48 * time.Hour).Truncate(time.Millisecond)
	s.db.SetTaskRun(ctx, libraryUpdateTask, time.Now())
	s.undoTaskRun(prev, true)
	if at, ok := s.lastScheduledUpdate(); !ok || !at.Equal(prev) {
		t.Fatalf("last run %v %v, want %v", at, ok, prev)
	}
	s.undoTaskRun(time.Time{}, false)
	if at, ok := s.lastScheduledUpdate(); ok {
		t.Fatalf("a run that never succeeded is remembered at %v", at)
	}
}

// TestRealTrackersHaveApps: both trackers log in through Shiki's apps,
// with the redirects registered there. Nothing is sent anywhere.
func TestRealTrackersHaveApps(t *testing.T) {
	t.Parallel()
	for _, tr := range trackers(nil) {
		u, err := url.Parse(tr.AuthURL())
		if err != nil || u.Scheme != "https" || u.Query().Get("client_id") == "" {
			t.Errorf("%s: auth URL %q", tr.Info().Name, tr.AuthURL())
		}
	}
}

func TestInstanceIDNamesTheDataDir(t *testing.T) {
	t.Parallel()
	read := func(dir string) string {
		s := open(t, Options{DataDir: dir})
		defer s.Close()
		var info api.ServerInfo
		if err := json.NewDecoder(serve(t, s, "GET", "/api/v1/info", "").Body).Decode(&info); err != nil {
			t.Fatal(err)
		}
		return info.InstanceID
	}
	dir := t.TempDir()
	first := read(dir)
	if len(first) != 32 || strings.Trim(first, "0123456789abcdef") != "" {
		t.Fatalf("instance id = %q, want 32 lowercase hex digits", first)
	}
	if again := read(dir); again != first {
		t.Fatalf("instance id changed across restarts: %q then %q", first, again)
	}
	if other := read(t.TempDir()); other == first {
		t.Fatal("two data dirs share an instance id")
	}
}

// TestProxySetting: a proxy set at runtime carries the server's own
// requests from then on. The fake proxy answers everything itself, and the
// repository is on a name that cannot resolve.
func TestProxySetting(t *testing.T) {
	t.Parallel()
	asked := make(chan string, 10)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.Method + " " + r.Host
		http.NotFound(w, r)
	}))
	defer fake.Close()
	s := open(t, Options{DataDir: t.TempDir(), Embedded: true})
	defer s.Close()
	c := client.NewInProcess(s.Handler())
	ctx := context.Background()
	if _, err := c.UpdateServerSettings(ctx, api.ServerSettingsPatch{Proxy: &fake.URL}); err != nil {
		t.Fatal(err)
	}
	key := "ed25519:" + base64.StdEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize))
	if _, err := c.AddRepo(ctx, "http://repo.invalid/index.json", key); err == nil {
		t.Fatal("a repository behind a proxy that answers 404 was added")
	}
	select {
	case host := <-asked:
		if host != "CONNECT repo.invalid:80" {
			t.Fatalf("the proxy was asked for %q", host)
		}
	default:
		t.Fatal("the repository index was not fetched through the proxy")
	}
}

// TestInterruptedRestoreIsNotAFirstStart: a restore that stopped after
// moving the old data directory aside leaves no data directory. The
// server must point at the old data instead of creating an empty one.
func TestInterruptedRestoreIsNotAFirstStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, staged := range []bool{false, true} {
		root := t.TempDir()
		dir := filepath.Join(root, "data")
		s := open(t, Options{DataDir: dir})
		b, err := s.backups.Create(ctx)
		if err != nil {
			s.Close()
			t.Fatal(err)
		}
		archive := filepath.Join(root, "backup.zip")
		if err := os.Rename(filepath.Join(dir, "backups", b.Name), archive); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		aside := dir + ".before-restore-20260101-000000"
		if err := os.Rename(dir, aside); err != nil {
			t.Fatal(err)
		}
		if staged {
			if err := os.Mkdir(filepath.Join(root, ".data.restore-123"), 0o700); err != nil {
				t.Fatal(err)
			}
		}

		for _, embedded := range []bool{false, true} {
			s, err := New(ctx, Options{DataDir: dir, Embedded: embedded})
			if err == nil {
				s.Close()
				t.Fatal("started over an interrupted restore")
			}
			var ie *InterruptedRestoreError
			// New names the canonical path, which on Windows can differ
			// from the temporary directory's short (8.3) form.
			if !errors.As(err, &ie) || !sameFile(t, ie.Aside, aside) || (ie.Staged != "") != staged ||
				!strings.Contains(err.Error(), ie.Aside) {
				t.Fatalf("error = %v", err)
			}
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("data directory created: %v", err)
		}
		if _, err := os.Stat(filepath.Join(aside, "shiki.db")); err != nil {
			t.Fatalf("previous data touched: %v", err)
		}

		// Running the restore again finishes it.
		if _, err := snapshot.Restore(ctx, archive, dir); err != nil {
			t.Fatal(err)
		}
		if err := open(t, Options{DataDir: dir}).Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(ai, bi)
}

// TestEmptyDataDirectoryBesideOldRestoreStarts: an existing data
// directory, even empty, is the admin's choice and starts as usual.
func TestEmptyDataDirectoryBesideOldRestoreStarts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	for _, d := range []string{dir, dir + ".before-restore-20260101-000000"} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := open(t, Options{DataDir: dir}).Close(); err != nil {
		t.Fatal(err)
	}
}

// TestExportTempFilesStayInDataDirAndCleanOnShutdown verifies that backup
// export temp files are created under DataDir/cache/exports (never os.TempDir),
// and that Shutdown interrupts an unread in-process export stream and deletes
// its temporary file promptly.
func TestExportTempFilesStayInDataDirAndCleanOnShutdown(t *testing.T) {
	sysTmp := t.TempDir()
	t.Setenv("TMPDIR", sysTmp)
	dataDir := filepath.Join(t.TempDir(), "data")

	s := open(t, Options{DataDir: dataDir, Embedded: true})
	closed := false
	t.Cleanup(func() {
		if !closed {
			s.Close()
		}
	})

	hc := &http.Client{Transport: client.InProcess(s.Handler())}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://shiki.in-process/api/v1/backup/export", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d, want 200", resp.StatusCode)
	}

	// While the response body is unread and the handler is streaming, the
	// temp file must live in DataDir/cache/exports and never in os.TempDir().
	if leaked, _ := filepath.Glob(filepath.Join(sysTmp, "shiki-export-*.tachibk")); len(leaked) != 0 {
		t.Fatalf("export temp files leaked into os.TempDir(): %v", leaked)
	}
	exportDir := filepath.Join(dataDir, "cache", "exports")
	if active, _ := filepath.Glob(filepath.Join(exportDir, "shiki-export-*.tachibk")); len(active) != 1 {
		t.Fatalf("active export temp files in %s = %v, want 1", exportDir, active)
	}

	// Shutdown must interrupt the blocked export stream instead of timing out,
	// and remove the temporary file.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err = s.Shutdown(ctx)
	closed = true
	if err != nil {
		t.Fatalf("Shutdown with unread export stream: %v", err)
	}
	if remaining, _ := filepath.Glob(filepath.Join(exportDir, "shiki-export-*.tachibk")); len(remaining) != 0 {
		t.Fatalf("export temp files left in %s after shutdown: %v", exportDir, remaining)
	}
	if leaked, _ := filepath.Glob(filepath.Join(sysTmp, "shiki-export-*.tachibk")); len(leaked) != 0 {
		t.Fatalf("export temp files leaked into os.TempDir() after shutdown: %v", leaked)
	}
	// Reading the cut-short body must report an error (not a clean EOF).
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read cut-short export body: err = %v, want io.ErrUnexpectedEOF", err)
	}
}

// TestStartupCleansStaleExportsOnly verifies that New cleans only regular
// shiki-export-*.tachibk files in DataDir/cache/exports, leaving unrelated
// files, subdirectories, symlinks, DataDir/backups, and DataDir/downloads intact.
func TestStartupCleansStaleExportsOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")

	// Seed a real server state with a backup snapshot and a DB-tracked offline
	// .cbz download so startup reconciliation keeps them.
	first := open(t, Options{DataDir: dataDir, Embedded: true})
	snap, err := first.backups.Create(ctx)
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	backupSnap := filepath.Join(dataDir, "backups", snap.Name)
	backupWant, err := os.ReadFile(backupSnap)
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	src, err := first.db.UpsertSource(ctx, model.Source{Key: "test:fictional", Kind: model.SourcePlugin, Name: "虚构源", Lang: "zh"})
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	ms, err := first.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/manga/1", Title: "虚构漫画"}})
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	synced, err := first.db.SyncChapters(ctx, ms[0].ID, []model.ChapterInfo{{URL: "/manga/1/ch1", Name: "第1话", Number: 1}})
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	chID := synced.IDs[0]
	if _, err := first.db.EnqueueDownloads(ctx, []model.ChapterID{chID}); err != nil {
		first.Close()
		t.Fatal(err)
	}
	if _, err := first.db.StartDownload(ctx, chID); err != nil {
		first.Close()
		t.Fatal(err)
	}
	offlineContent := "fictional offline cbz bytes"
	offlineCBZ := filepath.Join(dataDir, "downloads", "chapter-01.cbz")
	if err := os.WriteFile(offlineCBZ, []byte(offlineContent), 0o600); err != nil {
		first.Close()
		t.Fatal(err)
	}
	if ok, err := first.db.FinishDownload(ctx, chID, "chapter-01.cbz", 1, int64(len(offlineContent))); err != nil || !ok {
		first.Close()
		t.Fatalf("FinishDownload = %v, %v", ok, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	exportDir := filepath.Join(dataDir, "cache", "exports")
	nestedDir := filepath.Join(exportDir, "nested")
	if err := os.MkdirAll(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}

	staleFile := filepath.Join(exportDir, "shiki-export-stale.tachibk")
	keepOther := filepath.Join(exportDir, "keep-note.txt")
	nestedStale := filepath.Join(nestedDir, "shiki-export-nested.tachibk")
	symlinkTarget := filepath.Join(dataDir, "target-outside.tachibk")
	symlinkExport := filepath.Join(exportDir, "shiki-export-link.tachibk")

	for path, content := range map[string]string{
		staleFile:     "stale export payload",
		keepOther:     "unrelated file",
		nestedStale:   "nested file must not be removed",
		symlinkTarget: "symlink target bytes",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(symlinkTarget, symlinkExport); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}

	reopened := open(t, Options{DataDir: dataDir, Embedded: true})
	defer reopened.Close()

	if _, err := os.Stat(staleFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale export file was not removed: %v", err)
	}
	for path, want := range map[string]string{
		keepOther:     "unrelated file",
		nestedStale:   "nested file must not be removed",
		offlineCBZ:    offlineContent,
		symlinkTarget: "symlink target bytes",
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("protected file %s unreadable: %v", path, err)
		}
		if string(got) != want {
			t.Fatalf("protected file %s content = %q, want %q", path, got, want)
		}
	}
	gotBackup, err := os.ReadFile(backupSnap)
	if err != nil || string(gotBackup) != string(backupWant) {
		t.Fatalf("backup snapshot altered: err=%v len=%d want=%d", err, len(gotBackup), len(backupWant))
	}
	if info, err := os.Lstat(symlinkExport); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink %s was modified or removed: info=%v err=%v", symlinkExport, info, err)
	}
}

// TestRestoredServerForgetsDownloads: a server backup holds no downloads, so
// a start after a restore must not wait for their files.
func TestRestoredServerForgetsDownloads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "data")
	s := open(t, Options{DataDir: dir, Embedded: true})
	src, err := s.db.UpsertSource(ctx, model.Source{Key: "synthetic", Kind: model.SourcePlugin, Name: "Synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	manga, err := s.db.AddBrowsedManga(ctx, src, []model.MangaInfo{{URL: "/book", Title: "Book"}})
	if err != nil {
		t.Fatal(err)
	}
	chs, err := s.db.SyncChapters(ctx, manga[0].ID, []model.ChapterInfo{{URL: "/1", Name: "Chapter 1", Number: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.EnqueueDownloads(ctx, chs.IDs); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.db.StartDownload(ctx, chs.IDs[0]); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := s.db.FinishDownload(ctx, chs.IDs[0], "1-synthetic.cbz", 1, 4); !ok || err != nil {
		t.Fatal(ok, err)
	}
	archive := filepath.Join(t.TempDir(), "backup.zip")
	if _, err := snapshot.Write(ctx, snapshot.Source{DB: s.db, Version: "test"}, archive); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Restore(ctx, archive, dir); err != nil {
		t.Fatal(err)
	}
	s = open(t, Options{DataDir: dir, Embedded: true})
	defer s.Close()
	if s.sources.DownloadsMissing() {
		t.Fatal("waits for downloads the backup never held")
	}
	if _, err := s.db.Download(ctx, chs.IDs[0]); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("download after a restore: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, datadir.DownloadsRestoredFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restore marker left behind: %v", err)
	}
}
