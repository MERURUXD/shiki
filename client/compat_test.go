package client_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
)

// Client and server versions are released apart. A newer server may add
// response fields an older client does not know; the client ignores them.
// A newer client may send a request field an older server does not know;
// the server refuses it instead of silently dropping what was asked.
func TestVersionSkew(t *testing.T) {
	t.Parallel()
	newer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"name":"shiki","version":"9.0.0","instanceId":"i-1","addedLater":{"x":1}}`))
	}))
	t.Cleanup(newer.Close)
	info, err := client.New(newer.URL, newer.Client()).Info(context.Background())
	if err != nil || info.Version != "9.0.0" || info.InstanceID != "i-1" {
		t.Fatalf("newer server response: %+v, %v", info, err)
	}

	s, _ := newServer(t, false)
	older := httptest.NewServer(s.Handler())
	t.Cleanup(older.Close)
	resp, err := older.Client().Post(older.URL+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"name":"admin","password":"admin-pass-1","addedLater":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown request field: status %d, want 400", resp.StatusCode)
	}
	_, err = client.New(older.URL, older.Client()).Login(context.Background(), "admin", "admin-pass-1")
	if client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("known fields only should pass decoding: %v", err)
	}
}

// Pausing sends only what a client may set, so a server from before a
// read-only Downloader field was added still takes it.
func TestPauseSendsOnlyPaused(t *testing.T) {
	t.Parallel()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + strings.TrimSpace(string(b))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	if err := client.New(srv.URL, srv.Client()).SetDownloadsPaused(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if want := `PUT /api/v1/downloader {"paused":true}`; got != want {
		t.Fatalf("sent %s, want %s", got, want)
	}
}
