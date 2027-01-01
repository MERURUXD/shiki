package tracking

import (
	"errors"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestOAuthFlowStoreGlobalCapAndPrune(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := newOAuthFlowStore(func() time.Time { return now })
	store.maxPerUser = 2
	store.maxGlobal = 2

	s1, err := store.issue(model.UserID(1), model.TrackerBangumi, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.issue(model.UserID(2), model.TrackerBangumi, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.issue(model.UserID(3), model.TrackerBangumi, ""); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("global cap exceeded = %v, want ErrUnavailable", err)
	}
	// Existing user 1 entry is still valid (not evicted by user 3).
	if _, matched, err := store.consume(s1, model.UserID(1), model.TrackerBangumi, true); err != nil || !matched {
		t.Fatalf("existing user 1 state after cap rejection = (%v, %v)", matched, err)
	}
	// Refill global cap, then advance past TTL so expired entries are pruned on next issue.
	if _, err := store.issue(model.UserID(1), model.TrackerBangumi, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(oauthFlowTTL + time.Second)
	if _, err := store.issue(model.UserID(3), model.TrackerBangumi, ""); err != nil {
		t.Fatalf("issue after TTL prune = %v", err)
	}
}
