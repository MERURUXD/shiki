package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// TestSessionNeedsTheCheckedPassword: a login that checked the old
// password, and stores its session only after a password change has ended
// the user's sessions, gets none.
func TestSessionNeedsTheCheckedPassword(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "old-hash")
	if err != nil {
		t.Fatal(err)
	}
	pair := func(name string) TokenPair {
		return TokenPair{Access: []byte(name + "-access"), Refresh: []byte(name + "-refresh"),
			AccessExpires: time.Now().Add(time.Hour), RefreshExpires: time.Now().Add(24 * time.Hour)}
	}

	if err := db.SetPassword(ctx, u.ID, "new-hash"); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, u.ID, "old-hash", []byte("stale"), pair("stale")); !errors.Is(err, ErrPasswordChanged) {
		t.Fatalf("session after the password changed: %v, want ErrPasswordChanged", err)
	}
	if _, err := db.AccessTokenUser(ctx, []byte("stale-access")); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("stale session stored: %v", err)
	}
	if err := db.CreateSession(ctx, u.ID, "new-hash", []byte("fresh"), pair("fresh")); err != nil {
		t.Fatal(err)
	}
	if got, err := db.AccessTokenUser(ctx, []byte("fresh-access")); err != nil || got.ID != u.ID {
		t.Fatalf("fresh session: %+v, %v", got, err)
	}
}
