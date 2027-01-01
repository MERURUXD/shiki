package tracking

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

const (
	// oauthStatePrefix tags server-issued OAuth states so replayed, expired,
	// or fabricated prefixed states are always rejected even on legacy login
	// requests that omit requireState.
	oauthStatePrefix = "shiki1."

	// oauthFlowTTL bounds how long a pending OAuth authorization attempt stays
	// valid. It gives a buffer over desktop clients' 10-minute loopback wait.
	oauthFlowTTL = 15 * time.Minute

	// maxPendingFlowsPerUser caps concurrent pending OAuth attempts per user;
	// exceeding it evicts that user's oldest pending attempt.
	maxPendingFlowsPerUser = 5

	// maxPendingFlowsGlobal caps total in-memory pending OAuth attempts across
	// all users so memory stays bounded.
	maxPendingFlowsGlobal = 1024
)

// oauthCodeTracker is implemented by trackers that use OAuth 2.0
// authorization-code grants and support per-attempt server state and optional
// PKCE verifiers.
type oauthCodeTracker interface {
	oauthConfigured() bool
	oauthUsesPKCE() bool
	oauthAuthURL(state, verifier string) string
	oauthExchangeCode(ctx context.Context, code, verifier string) (model.TrackerLogin, error)
}

type oauthFlow struct {
	userID    model.UserID
	trackerID model.TrackerID
	verifier  string
	createdAt time.Time
	expiresAt time.Time
	seq       uint64
}

// oauthFlowStore holds bounded, short-lived, single-use OAuth authorization
// states bound to (userID, trackerID) and an optional per-attempt PKCE verifier.
type oauthFlowStore struct {
	mu         sync.Mutex
	now        func() time.Time
	ttl        time.Duration
	maxPerUser int
	maxGlobal  int
	seq        uint64
	entries    map[string]oauthFlow
}

func newOAuthFlowStore(now func() time.Time) *oauthFlowStore {
	return &oauthFlowStore{
		now:        now,
		ttl:        oauthFlowTTL,
		maxPerUser: maxPendingFlowsPerUser,
		maxGlobal:  maxPendingFlowsGlobal,
		entries:    make(map[string]oauthFlow),
	}
}

func (s *oauthFlowStore) pruneLocked(now time.Time) {
	for k, v := range s.entries {
		if !now.Before(v.expiresAt) {
			delete(s.entries, k)
		}
	}
}

// issue allocates a new single-use server state bound to (uid, trackerID).
func (s *oauthFlowStore) issue(uid model.UserID, trackerID model.TrackerID, verifier string) (string, error) {
	state, err := newOAuthState()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	s.pruneLocked(now)

	// Compute per-user eviction candidate before checking the global cap so a
	// rejected issue never destroys the caller's existing pending attempt.
	userCount := 0
	var oldestKey string
	var oldest oauthFlow
	for k, v := range s.entries {
		if v.userID != uid {
			continue
		}
		userCount++
		if oldestKey == "" || v.createdAt.Before(oldest.createdAt) || (v.createdAt.Equal(oldest.createdAt) && v.seq < oldest.seq) {
			oldestKey, oldest = k, v
		}
	}
	willEvictOwn := userCount >= s.maxPerUser && oldestKey != ""
	projected := len(s.entries) + 1
	if willEvictOwn {
		projected--
	}

	// Enforce global cap without evicting other users' active attempts.
	if projected > s.maxGlobal {
		return "", fmt.Errorf("%w: too many pending tracker logins", model.ErrUnavailable)
	}
	if willEvictOwn {
		delete(s.entries, oldestKey)
	}

	s.seq++
	s.entries[state] = oauthFlow{
		userID:    uid,
		trackerID: trackerID,
		verifier:  verifier,
		createdAt: now,
		expiresAt: now.Add(s.ttl),
		seq:       s.seq,
	}
	return state, nil
}

// consume atomically validates and removes a pending OAuth state.
// When matched is false and err is nil, the request is eligible for the legacy
// compatibility path (only possible when requireState is false and state is
// neither active nor server-prefixed).
func (s *oauthFlowStore) consume(state string, uid model.UserID, trackerID model.TrackerID, requireState bool) (verifier string, matched bool, err error) {
	if state == "" {
		if requireState {
			return "", false, fmt.Errorf("%w: missing OAuth state", model.ErrInvalid)
		}
		return "", false, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	flow, ok := s.entries[state]
	if !ok {
		if requireState || strings.HasPrefix(state, oauthStatePrefix) {
			return "", false, fmt.Errorf("%w: invalid or expired OAuth state", model.ErrInvalid)
		}
		return "", false, nil
	}
	if !now.Before(flow.expiresAt) {
		delete(s.entries, state)
		return "", false, fmt.Errorf("%w: OAuth state expired", model.ErrInvalid)
	}
	if flow.userID != uid || flow.trackerID != trackerID {
		// Leave the entry intact so another user cannot invalidate the owner's
		// in-flight authorization attempt.
		return "", false, fmt.Errorf("%w: OAuth state does not match this login", model.ErrInvalid)
	}
	delete(s.entries, state)
	return flow.verifier, true, nil
}

func newOAuthState() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return oauthStatePrefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// newPKCEVerifier returns a 64-character RFC 7636 unreserved PKCE code_verifier
// (within the required 43..128 length range).
func newPKCEVerifier() (string, error) {
	var b [48]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}
