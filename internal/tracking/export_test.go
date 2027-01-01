package tracking

import "time"

// SetNowForTest overrides the service clock for deterministic expiry tests.
func (s *Service) SetNowForTest(fn func() time.Time) {
	s.now = fn
}

const MaxPendingFlowsPerUserForTest = maxPendingFlowsPerUser
const OAuthFlowTTLForTest = oauthFlowTTL
