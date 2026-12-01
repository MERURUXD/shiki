package client_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/client"
)

// TestInProcessShortBody: a body cut short of its declared length fails
// with io.ErrUnexpectedEOF in process, as it does over TCP, instead of
// ending as if it were whole.
func TestInProcessShortBody(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.Write([]byte("12345"))
	})
	req, _ := http.NewRequest("GET", "http://shiki/x", nil)
	resp, err := client.InProcess(h).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ContentLength != 10 {
		t.Errorf("ContentLength = %d, want 10", resp.ContentLength)
	}
	if b, err := io.ReadAll(resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read %q, %v; want io.ErrUnexpectedEOF", b, err)
	}

	// A whole body, and one without a declared length, read cleanly.
	for _, h := range []http.HandlerFunc{
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "5")
			w.Write([]byte("12345"))
		},
		func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("12345")) },
	} {
		resp, err := client.InProcess(h).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "12345" {
			t.Fatalf("read %q, %v", b, err)
		}
		resp.Body.Close()
	}
}

// TestExportBackupNeedsSkippedCount: an export without the count of manga
// left out is an error, not a complete backup.
func TestExportBackupNeedsSkippedCount(t *testing.T) {
	c := client.NewInProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("backup"))
	}))
	var out bytes.Buffer
	if _, err := c.ExportBackup(context.Background(), &out); err == nil {
		t.Fatal("export without X-Shiki-Skipped accepted")
	}
	if out.Len() != 0 {
		t.Fatalf("wrote %q of an export it refused", out.String())
	}
}

// TestEventsCloseOnMalformedFrame: an event the client cannot read ends the
// stream, so the host reloads instead of missing it.
func TestEventsCloseOnMalformedFrame(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := client.NewInProcess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(": subscribed\n\ndata: {not json\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	events, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case ev, ok := <-events:
		if ok {
			t.Fatalf("got %+v from a malformed frame", ev)
		}
	case <-ctx.Done():
		t.Fatal("stream stayed open after a malformed frame")
	}
}
