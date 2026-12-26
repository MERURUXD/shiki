// Package shikitest runs a real Shiki server for other modules' tests, such
// as Sukimi Desktop's: a fresh data directory, the first admin already set
// up, served over httptest. Nothing reaches the network, and no source
// plugin is installed; seed manga and chapters by importing a fictional
// backup.
//
// It lowers the password hashing cost for the whole test binary, so import
// it only from tests.
package shikitest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki"
	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/auth"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/store/storetest"
)

// The first admin's credentials.
const (
	AdminName     = "admin"
	AdminPassword = "admin-pass-1"
)

// A fictional Mihon backup for Import. Manga.Favorite puts a manga in the
// library; Manga.Categories lists Category.Order values.
type (
	Backup   = mihon.Backup
	Manga    = mihon.Manga
	Chapter  = mihon.Chapter
	Category = mihon.Category
	History  = mihon.History
	Source   = mihon.Source
)

// Server is a running Shiki server.
type Server struct {
	URL        string
	InstanceID string
	Shiki      *shiki.Server
	t          testing.TB
	hc         *http.Client
}

func init() { auth.Iterations = 1000 }

// Start starts a server and sets up its admin. Everything is torn down when
// the test ends.
func Start(t testing.TB) *Server {
	t.Helper()
	dir := t.TempDir()
	storetest.SeedFile(t, filepath.Join(dir, "shiki.db"))
	s, err := shiki.New(context.Background(), shiki.Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	ts.Config.RegisterOnShutdown(s.CloseStreams)
	t.Cleanup(func() {
		s.CloseStreams()
		ts.Close()
		s.Close()
	})
	srv := &Server{URL: ts.URL, Shiki: s, t: t, hc: ts.Client()}
	tok, err := os.ReadFile(filepath.Join(dir, shiki.SetupTokenFile))
	if err != nil {
		t.Fatal(err)
	}
	c := srv.client()
	if _, err := c.Setup(context.Background(), AdminName, AdminPassword, strings.TrimSpace(string(tok))); err != nil {
		t.Fatal(err)
	}
	info, err := c.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	srv.InstanceID = info.InstanceID
	return srv
}

func (s *Server) client() *client.Client { return client.New(s.URL, s.hc) }

// Login returns a client logged in as name.
func (s *Server) Login(name, password string) *client.Client {
	s.t.Helper()
	c := s.client()
	if _, err := c.Login(context.Background(), name, password); err != nil {
		s.t.Fatal(err)
	}
	return c
}

// Admin returns a client logged in as the admin.
func (s *Server) Admin() *client.Client { return s.Login(AdminName, AdminPassword) }

// AddUser creates a regular user and returns its id.
func (s *Server) AddUser(name, password string) int64 {
	s.t.Helper()
	u, err := s.Admin().CreateUser(context.Background(), api.CreateUserRequest{Name: name, Password: password, Role: "user"})
	if err != nil {
		s.t.Fatal(err)
	}
	return u.ID
}

// Import imports b for the user c is logged in as and waits until it is done.
func (s *Server) Import(c *client.Client, b Backup) api.ImportResult {
	s.t.Helper()
	var buf bytes.Buffer
	if err := mihon.Encode(&buf, &b); err != nil {
		s.t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	events, err := c.Events(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	job, err := c.ImportBackup(ctx, buf.Bytes())
	if err != nil {
		s.t.Fatal(err)
	}
	for job.State == api.JobRunning {
		ev, ok := <-events
		if !ok {
			s.t.Fatalf("event stream ended before the import did: %+v", job)
		}
		if ev.Type == api.EventJob && ev.Job.ID == job.ID {
			job = *ev.Job
		}
	}
	if job.State != api.JobSucceeded {
		s.t.Fatalf("import %s: %s", job.State, job.Error)
	}
	var r api.ImportResult
	if err := json.Unmarshal(job.Result, &r); err != nil {
		s.t.Fatal(err)
	}
	return r
}
