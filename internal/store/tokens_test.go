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

// TestRefreshSurvivesALostReply: the refresh token presented stays valid
// until the one issued for it is used, and using it again voids that one.
func TestRefreshSurvivesALostReply(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "shiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	u, err := db.CreateUser(ctx, "alice", model.RoleUser, "hash")
	if err != nil {
		t.Fatal(err)
	}
	pair := func(name string) TokenPair {
		return TokenPair{Access: []byte(name + "-access"), Refresh: []byte(name + "-refresh"),
			AccessExpires: time.Now().Add(time.Hour), RefreshExpires: time.Now().Add(24 * time.Hour)}
	}
	if err := db.CreateSession(ctx, u.ID, "hash", []byte("s"), pair("r1")); err != nil {
		t.Fatal(err)
	}
	rotate := func(from, to string) error {
		_, err := db.RotateRefresh(ctx, []byte(from+"-refresh"), pair(to))
		return err
	}

	if err := rotate("r1", "r2"); err != nil { // reply lost
		t.Fatal(err)
	}
	if err := rotate("r1", "r3"); err != nil { // retried with the old token
		t.Fatalf("retry: %v", err)
	}
	if err := rotate("r2", "x"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("lost reply's token: %v, want ErrNotFound", err)
	}
	if err := rotate("r3", "r4"); err != nil {
		t.Fatal(err)
	}
	if err := rotate("r1", "x"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("token before a used successor: %v, want ErrNotFound", err)
	}
	// r3 was presented last, so it stays until r4 is used.
	if err := rotate("r3", "r5"); err != nil {
		t.Fatalf("token presented last: %v", err)
	}
	if got, err := db.AccessTokenUser(ctx, []byte("r1-access")); err != nil || got.ID != u.ID {
		t.Fatalf("access token handed out earlier: %+v, %v", got, err)
	}
}
