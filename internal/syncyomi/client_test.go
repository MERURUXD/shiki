package syncyomi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
)

func TestNormalizeURL(t *testing.T) {
	for raw, want := range map[string]string{
		" HTTPS://Example.invalid/shiki/ ": "https://example.invalid/shiki",
		"http://localhost:8080/":           "http://localhost:8080",
		"http://127.0.0.2":                 "http://127.0.0.2",
		"http://[::1]/":                    "http://[::1]",
	} {
		if got, err := NormalizeURL(raw); err != nil || got != want {
			t.Errorf("got %q, %v, want %q", got, err, want)
		}
	}
	for _, raw := range []string{"http://localhost.invalid", "http://10.0.0.1", "//localhost", "ftp://localhost", "https://:123", "https://host:70000", "https://secret@host", "https://host?secret", "https://host/#secret", "https://host/%secret"} {
		if _, err := NormalizeURL(raw); err == nil || strings.Contains(err.Error(), "secret") {
			t.Error("unsafe URL accepted or disclosed")
		}
	}
}

const capabilities = `{"version":2,"features":["known-fields"],"knownFields":{"kinds":["manga","history","chapter"]}}`

func TestSyncExchange(t *testing.T) {
	var paths []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Header.Get("X-API-Token") != "fiction" || r.Header.Get("X-Device-ID") != "reader" || r.URL.RawQuery != "" {
			t.Error("incorrect authentication or device")
		}
		switch r.URL.Path {
		case "/prefix/api/sync/v2/capabilities":
			io.WriteString(w, capabilities)
		case "/prefix/api/sync/v2/deletions":
			var body struct{ Items []mihon.Deletion }
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Items) != 1 || body.Items[0] != (mihon.Deletion{Kind: "chapter", Key: "1|/a\x1f/b", At: 123}) {
				t.Error("bad tombstone")
			}
			io.WriteString(w, `{"acknowledged":1,"applied":0}`)
		case "/prefix/api/sync/v2/merge":
			for key, want := range map[string]string{"Content-Encoding": "gzip", "X-Sync-Cursor": "9", "X-Sync-Full": "true", "X-Sync-Deleted-Categories": "2,-3", "X-Sync-Known-Fields": "manga=1,2,17,100,106,109;chapter=1,4-6,11,12;history=1,2"} {
				if r.Header.Get(key) != want {
					t.Errorf("wrong %s", key)
				}
			}
			b, err := mihon.DecodeSync(r.Body, 1<<20)
			if err != nil || len(b.Manga) != 1 || b.Manga[0].URL != "/a" {
				t.Error("wrong backup")
			}
			w.Header().Set("X-Sync-Cursor", "4")
			w.Header().Set("X-Sync-Full-Requested", "true")
			// Raw Backup.backup_manga with URL /b.
			w.Write([]byte{10, 4, 18, 2, '/', 'b'})
		default:
			t.Error("unexpected request")
		}
	}))
	defer srv.Close()
	c := Client{URL: srv.URL + "/prefix/", Token: "fiction", Device: "reader", Transport: srv.Client().Transport}
	if err := c.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	b := new(mihon.SyncBackup)
	b.Manga = []mihon.Manga{{Source: 1, URL: "/a"}}
	out, err := c.Merge(t.Context(), Request{Cursor: 9, Full: true, DeletedCategories: []string{"2", "-3"}, Deletions: []mihon.Deletion{{Kind: "chapter", Key: "1|/a\x1f/b", At: 123}}, Backup: b})
	if err != nil || out.Cursor != 4 || !out.FullRequested || len(out.Backup.Manga) != 1 || out.Backup.Manga[0].URL != "/b" {
		t.Fatalf("bad merge response, error %v", err)
	}
	srv.Close()
	if strings.Join(paths, ",") != "GET /prefix/api/sync/v2/capabilities,POST /prefix/api/sync/v2/deletions,POST /prefix/api/sync/v2/merge" {
		t.Errorf("wrong sequence %v", paths)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeClient(handler http.HandlerFunc) Client {
	return Client{URL: "https://sync.invalid/private", Token: "fiction", Device: "reader", Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Result(), nil
	})}
}

func TestProbeRejectsUnsafeServer(t *testing.T) {
	for _, body := range []string{strings.Replace(capabilities, "2", "1", 1), strings.Replace(capabilities, "known-fields", "items", 1), strings.Replace(capabilities, "history", "other", 1), capabilities + strings.Repeat(" ", 65536), "private"} {
		c := fakeClient(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) })
		if err := c.Probe(t.Context()); err == nil || strings.Contains(err.Error(), "private") {
			t.Error("accepted unsafe server or leaked data")
		}
	}
}

func TestFailedDeletionStopsMerge(t *testing.T) {
	for _, status := range []int{200, 307, 401} {
		calls := 0
		c := fakeClient(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if !strings.HasSuffix(r.URL.Path, "/deletions") {
				t.Error("followed redirect or attempted merge")
			}
			w.Header().Set("Location", "https://other.invalid/private")
			w.WriteHeader(status)
			io.WriteString(w, `{"acknowledged":0,"error":"private"}`)
		})
		_, err := c.Merge(t.Context(), Request{Backup: new(mihon.SyncBackup), Deletions: []mihon.Deletion{{Kind: "manga", Key: "1|/a"}}})
		if calls != 1 || err == nil || strings.Contains(err.Error(), "private") {
			t.Error("unsafe deletion failure")
		}
	}
}

func TestMergeResponses(t *testing.T) {
	var zipped bytes.Buffer
	if err := mihon.EncodeSync(&zipped, new(mihon.SyncBackup)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		cursor, body string
		ok           bool
	}{
		{"0", "", true}, {"1", zipped.String(), true}, {"", "", false}, {"-1", "", false}, {"private", "", false}, {"5", "\xffprivate", false},
	} {
		c := fakeClient(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Sync-Full") != "" {
				t.Error("unexpected full sync")
			}
			w.Header().Set("X-Sync-Cursor", tc.cursor)
			io.WriteString(w, tc.body)
		})
		out, err := c.Merge(t.Context(), Request{Backup: new(mihon.SyncBackup)})
		if tc.ok {
			if err != nil || out.Backup == nil {
				t.Errorf("empty delta failed: %v", err)
			}
		} else if err == nil || strings.Contains(err.Error(), "private") || out.Cursor != 0 || out.Backup != nil {
			t.Error("invalid response disclosed data or advanced cursor")
		}
	}
}

func TestTransportErrors(t *testing.T) {
	c := Client{URL: "https://sync.invalid/private", Token: "fiction", Device: "reader", Transport: roundTrip(func(r *http.Request) (*http.Response, error) { return nil, errors.New("private") })}
	if err := c.Probe(t.Context()); err == nil || strings.Contains(err.Error(), "private") {
		t.Error("transport error not sanitized")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(c.Probe(ctx), context.Canceled) {
		t.Error("lost cancellation")
	}
}

func TestInvalidDeletionsNeverSent(t *testing.T) {
	c := fakeClient(func(http.ResponseWriter, *http.Request) { t.Error("sent invalid deletion") })
	for _, item := range []mihon.Deletion{
		{Kind: "tracking", Key: "1|/a\x1f1"},
		{Kind: "history", Key: "1|/a\x00"},
		{Kind: "chapter", Key: strings.Repeat("a", 4097)},
	} {
		if _, err := c.Merge(t.Context(), Request{Backup: new(mihon.SyncBackup), Deletions: []mihon.Deletion{item}}); err == nil {
			t.Error("invalid deletion accepted")
		}
	}
}
