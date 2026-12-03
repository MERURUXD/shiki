package netproxy

import (
	"context"
	"net/netip"
)

// StubLookup replaces name resolution for socks5 proxies until the
// returned function restores it.
func StubLookup(fn func(ctx context.Context, network, host string) ([]netip.Addr, error)) (restore func()) {
	old := lookupNetIP
	lookupNetIP = fn
	return func() { lookupNetIP = old }
}
