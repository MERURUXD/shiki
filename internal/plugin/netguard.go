package plugin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/MERURUXD/shiki/internal/netproxy"
)

// Plugins come from third-party repositories, so their requests must not
// reach the machine Shiki runs on or its network. The check runs on the
// address actually dialed, after DNS resolution and on every redirect, so a
// public name resolving to a private address is refused as well.

var blockedPrefixes = func() []netip.Prefix {
	var ps []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8",       // "this network"
		"100.64.0.0/10",   // carrier-grade NAT
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // documentation
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // documentation
		"203.0.113.0/24",  // documentation
		"240.0.0.0/4",     // reserved, broadcast
		"100::/64",        // discard
		"2001:db8::/32",   // documentation
		"fec0::/10",       // deprecated site-local
		"64:ff9b:1::/48",  // local-use NAT64
		"::/96",           // deprecated IPv4-compatible, e.g. ::7f00:1
		"::ffff:0:0:0/96", // IPv4-translated (SIIT), not globally routed
	} {
		ps = append(ps, netip.MustParsePrefix(s))
	}
	return ps
}()

var (
	nat64  = netip.MustParsePrefix("64:ff9b::/96")
	sixTo4 = netip.MustParsePrefix("2002::/16")
)

// PublicAddr reports whether a is a public unicast address plugins may
// reach. IPv4 addresses embedded in IPv6 (mapped, NAT64, 6to4) are judged
// as the IPv4 address they lead to.
func PublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if a.Is6() {
		b := a.As16()
		switch {
		case nat64.Contains(a):
			return PublicAddr(netip.AddrFrom4([4]byte(b[12:16])))
		case sixTo4.Contains(a):
			return PublicAddr(netip.AddrFrom4([4]byte(b[2:6])))
		}
	}
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsUnspecified() || a.IsMulticast() ||
		a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// fakeIPRange is where fake-IP proxies (Clash and the like, in TUN or
// fake-ip DNS mode) answer every name, mapping the address back to the name
// when it is dialed. On such a machine nothing else resolves, so plugins
// work there only if this range is let through.
var fakeIPRange = netip.MustParsePrefix("198.18.0.0/15")

// netGuard decides what plugin requests may reach.
type netGuard struct {
	// fakeIP lets fakeIPRange through. The proxy behind it then resolves
	// the name itself, so a public name answered with a private address
	// is no longer refused: the admin opts in.
	fakeIP atomic.Bool
}

func (g *netGuard) allowed(a netip.Addr) bool {
	return PublicAddr(a) || g.fakeIP.Load() && fakeIPRange.Contains(a.Unmap())
}

func (g *netGuard) dial(network, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("plugin: refusing to dial %s: %w", address, err)
	}
	if !g.allowed(ap.Addr()) {
		return fmt.Errorf("plugin: refusing to dial non-public address %s", ap.Addr())
	}
	return nil
}

// newGuardedTransport carries plugin requests. It ignores proxy
// environment variables and follows the configured proxy instead. Through
// the proxy, which may well sit on this machine or its network, the
// destination is resolved and checked here and the proxy is handed the
// checked address, so it cannot be steered elsewhere by answering the name
// differently. Plain HTTP is tunnelled too: forwarding it the ordinary way
// would hand the proxy the name (net/http writes the absolute URI from the
// Host header), which it would resolve on its own.
func (g *netGuard) newTransport(proxy *netproxy.Proxy) *netproxy.Switching {
	return netproxy.NewSwitching(proxy, g.transport)
}

func (g *netGuard) transport(u *url.URL) *http.Transport {
	t := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	if u == nil {
		guarded := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second, Control: g.dial}
		t.DialContext = guarded.DialContext
		return t
	}
	plain := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		// net/http dials with a context detached from the request, and a
		// plugin's name may resolve to many addresses: the whole attempt
		// gets one budget, as Dialer.Timeout gives a direct dial.
		ctx, cancel := context.WithTimeout(ctx, netproxy.DialTimeout)
		defer cancel()
		targets, err := g.targets(ctx, addr)
		if err != nil {
			return nil, err
		}
		var errs []error
		for _, target := range targets {
			conn, err := netproxy.DialThrough(ctx, plain, u, target.String())
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			errs = append(errs, err)
		}
		return nil, errors.Join(errs...)
	}
	return t
}

// lookupNetIP resolves names for proxied plugin requests; tests replace it.
var lookupNetIP = net.DefaultResolver.LookupNetIP

// targets resolves host:port and refuses it unless every address is one
// plugins may reach.
func (g *netGuard) targets(ctx context.Context, addr string) ([]netip.AddrPort, error) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("plugin: bad port in %s", addr)
	}
	addrs := []netip.Addr{}
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = append(addrs, a)
	} else if addrs, err = lookupNetIP(ctx, "ip", host); err != nil {
		return nil, err
	}
	out := make([]netip.AddrPort, 0, len(addrs))
	for _, a := range addrs {
		if !g.allowed(a) {
			return nil, fmt.Errorf("plugin: refusing to reach %s: non-public address %s", host, a)
		}
		out = append(out, netip.AddrPortFrom(a.Unmap(), uint16(port)))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("plugin: %s has no address", host)
	}
	return out, nil
}

// limiter spaces requests at least interval apart.
type limiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

const maxLimiterInterval = 24 * time.Hour

func newLimiter(perSecond float64) *limiter {
	if math.IsNaN(perSecond) || math.IsInf(perSecond, 0) || perSecond <= 0 {
		perSecond = defaultRateLimit
	}
	ns := float64(time.Second) / perSecond
	var interval time.Duration
	switch {
	case math.IsNaN(ns) || math.IsInf(ns, 0) || ns >= float64(maxLimiterInterval):
		interval = maxLimiterInterval
	case ns < float64(time.Nanosecond):
		interval = time.Nanosecond
	default:
		interval = time.Duration(ns)
	}
	return &limiter{interval: interval}
}

func (l *limiter) wait(ctx context.Context) error {
	l.mu.Lock()
	now := time.Now()
	at := l.next
	if at.Before(now) {
		at = now
	}
	l.next = at.Add(l.interval)
	l.mu.Unlock()
	if d := at.Sub(now); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			// Give the turn back unless a later request already queued
			// behind it: that one is spaced from this turn and waits for
			// it whether or not it is used.
			l.mu.Lock()
			if l.next.Equal(at.Add(l.interval)) {
				l.next = at
			}
			l.mu.Unlock()
			return ctx.Err()
		}
	}
	return nil
}
