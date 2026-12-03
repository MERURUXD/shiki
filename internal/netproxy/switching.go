package netproxy

import (
	"net/http"
	"net/url"
	"sync"
)

// Switching sends each request over a transport built for the current
// proxy, and builds a new one when the proxy changes, dropping the old
// one's idle connections: pooled connections are keyed by destination
// only, so one opened through the old proxy (or none) must not be reused.
type Switching struct {
	proxy *Proxy
	build func(u *url.URL) *http.Transport

	mu    sync.Mutex
	key   string // the proxy cur was built for; "" for none
	cur   *http.Transport
	built bool
}

// NewSwitching follows p, building a transport with build for each proxy
// value (nil for none).
func NewSwitching(p *Proxy, build func(u *url.URL) *http.Transport) *Switching {
	return &Switching{proxy: p, build: build}
}

func (s *Switching) current() *http.Transport {
	u := s.proxy.URL()
	key := ""
	if u != nil {
		key = u.String()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.built || key != s.key {
		if s.cur != nil {
			s.cur.CloseIdleConnections()
		}
		s.cur, s.key, s.built = s.build(u), key, true
	}
	return s.cur
}

func (s *Switching) RoundTrip(req *http.Request) (*http.Response, error) {
	return s.current().RoundTrip(req)
}

func (s *Switching) CloseIdleConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil {
		s.cur.CloseIdleConnections()
	}
}
