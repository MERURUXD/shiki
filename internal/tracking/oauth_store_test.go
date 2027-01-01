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

func TestOAuthFlowStoreGlobalCapPreservesCallerEntryOnFailure(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := newOAuthFlowStore(func() time.Time { return now })
	store.maxPerUser = 1
	store.maxGlobal = 2

	s1, err := store.issue(model.UserID(1), model.TrackerBangumi, "v1")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := store.issue(model.UserID(2), model.TrackerBangumi, "v2")
	if err != nil {
		t.Fatal(err)
	}

	// At exact global cap (2/2), user 1 at per-user cap (1/1) can replace its own
	// oldest entry without exceeding maxGlobal or evicting user 2.
	s1New, err := store.issue(model.UserID(1), model.TrackerBangumi, "v1-new")
	if err != nil {
		t.Fatalf("self-replacement at global cap = %v", err)
	}
	if _, matched, err := store.consume(s1, model.UserID(1), model.TrackerBangumi, true); !errors.Is(err, model.ErrInvalid) || matched {
		t.Fatalf("evicted s1 = (%v, %v), want ErrInvalid", matched, err)
	}

	// If global capacity cannot fit a new entry even after self-eviction, issue
	// must fail with ErrUnavailable WITHOUT destroying the caller's existing entry.
	store.maxGlobal = 1
	if _, err := store.issue(model.UserID(1), model.TrackerBangumi, "v1-fail"); !errors.Is(err, model.ErrUnavailable) {
		t.Fatalf("issue above global cap = %v, want ErrUnavailable", err)
	}
	if v, matched, err := store.consume(s1New, model.UserID(1), model.TrackerBangumi, true); err != nil || !matched || v != "v1-new" {
		t.Fatalf("caller's existing state destroyed on ErrUnavailable: (%q, %v, %v)", v, matched, err)
	}
	if v, matched, err := store.consume(s2, model.UserID(2), model.TrackerBangumi, true); err != nil || !matched || v != "v2" {
		t.Fatalf("other user's state affected: (%q, %v, %v)", v, matched, err)
	}
}
