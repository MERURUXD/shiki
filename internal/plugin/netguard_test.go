package plugin

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MERURUXD/shiki/internal/netproxy"
	"github.com/MERURUXD/shiki/internal/netproxy/proxytest"
)

// fakeProxy is a local HTTP CONNECT or SOCKS5 proxy that, instead of
// connecting anywhere, answers the tunnelled request itself. It records
// the address each tunnel asked for and the Host of the request inside.
// TestGuardThroughProxy: a proxy on this machine is reachable, and only
// for public destinations, which it is handed as the checked address: a
// name cannot be answered one way for the check and another for the
// proxy. Without the proxy the dial guard still refuses the same local
// address. Nothing leaves the machine: names resolve through a stub and the
// fake proxy answers itself.
func TestGuardThroughProxy(t *testing.T) {
	old := lookupNetIP
	lookupNetIP = func(_ context.Context, _, host string) ([]netip.Addr, error) {
		switch host {
		case "manga.test":
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		case "rebind.test":
			return []netip.Addr{netip.MustParseAddr("8.8.4.4"), netip.MustParseAddr("10.0.0.1")}, nil
		case "localhost":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		return nil, fmt.Errorf("no such host %s", host)
	}
	defer func() { lookupNetIP = old }()

	for _, scheme := range []string{"http", "socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			fake := proxytest.Start(t, scheme != "http")
			proxy := &netproxy.Proxy{}
			var g netGuard
			tr := g.newTransport(proxy)
			defer tr.CloseIdleConnections()
			c := &http.Client{Transport: tr}
			get := func(u string) (string, error) {
				resp, err := c.Get(u)
				if err != nil {
					return "", err
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				return string(b), err
			}
			local := "http://" + fake.Addr() + "/x"

			if _, err := get(local); err == nil || !strings.Contains(err.Error(), "non-public") {
				t.Fatalf("direct to a local server: %v", err)
			}
			proxy.Set(&url.URL{Scheme: scheme, Host: fake.Addr()})
			want := map[string]string{
				"http://manga.test/page":   "tunnel 8.8.8.8:80 manga.test",
				"http://8.8.8.8:8080/page": "tunnel 8.8.8.8:8080 8.8.8.8:8080",
			}
			for u, w := range want {
				if body, err := get(u); err != nil || body != "via proxy" {
					t.Fatalf("%s through the proxy: %q, %v", u, body, err)
				}
				if got := fake.Seen(); len(got) == 0 || got[len(got)-1] != w {
					t.Fatalf("%s: the proxy saw %q, want %q last", u, got, w)
				}
			}
			for _, u := range []string{local, "http://localhost/x", "http://rebind.test/x", "http://[::ffff:10.0.0.1]/x", "http://192.168.1.1/x"} {
				if _, err := get(u); err == nil || !strings.Contains(err.Error(), "non-public") {
					t.Errorf("%s through the proxy: %v", u, err)
				}
			}
			if got := fake.Seen(); len(got) != 2 {
				t.Fatalf("the proxy was asked for %q", got)
			}

			// Another proxy takes over at once, though the first one's
			// connection to manga.test is still open.
			other := proxytest.Start(t, scheme != "http")
			proxy.Set(&url.URL{Scheme: scheme, Host: other.Addr()})
			if _, err := get("http://manga.test/page"); err != nil {
				t.Fatal(err)
			}
			if len(other.Seen()) != 1 || len(fake.Seen()) != 2 {
				t.Fatalf("after switching: old proxy %q, new proxy %q", fake.Seen(), other.Seen())
			}

			proxy.Set(nil)
			if _, err := get(local); err == nil || !strings.Contains(err.Error(), "non-public") {
				t.Fatalf("direct again after the proxy was removed: %v", err)
			}
		})
	}
}

// TestProxyDialBudget: a proxy that accepts and then stalls cannot hold a
// dial for one handshake timeout per address when the plugin's name
// resolves to many: the whole dial shares one budget.
func TestProxyDialBudget(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var held []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			c.Close()
		}
	}()

	oldLookup, oldHandshake, oldBudget := lookupNetIP, netproxy.HandshakeTimeout, netproxy.DialTimeout
	defer func() {
		lookupNetIP, netproxy.HandshakeTimeout, netproxy.DialTimeout = oldLookup, oldHandshake, oldBudget
	}()
	var many []netip.Addr
	for i := 1; i <= 100; i++ {
		many = append(many, netip.AddrFrom4([4]byte{8, 8, 9, byte(i)}))
	}
	lookupNetIP = func(context.Context, string, string) ([]netip.Addr, error) { return many, nil }
	netproxy.HandshakeTimeout = 100 * time.Millisecond
	netproxy.DialTimeout = 300 * time.Millisecond

	var g netGuard
	tr := g.transport(&url.URL{Scheme: "http", Host: ln.Addr().String()})
	defer tr.CloseIdleConnections()
	start := time.Now()
	_, err = tr.DialContext(context.Background(), "tcp", "many.test:80")
	if took := time.Since(start); err == nil || took > 3*time.Second {
		t.Fatalf("dial through a stalled proxy: %v after %v", err, took)
	}
}

// TestFakeIP: the range fake-IP proxies answer names with is refused until
// the admin lets it through, and letting it through opens nothing else.
func TestFakeIP(t *testing.T) {
	old := lookupNetIP
	lookupNetIP = func(_ context.Context, _, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("198.18.3.149")}, nil
	}
	defer func() { lookupNetIP = old }()

	var g netGuard
	check := func(on bool) {
		t.Helper()
		_, err := g.targets(context.Background(), "manga.test:443")
		if dialErr := g.dial("tcp4", "198.19.255.1:443", nil); (err == nil) != on || (dialErr == nil) != on {
			t.Fatalf("fake IP with the switch %v: through a proxy %v, direct %v", on, err, dialErr)
		}
		for _, a := range []string{"10.0.0.1:443", "127.0.0.1:443", "192.168.1.1:443", "[::1]:443"} {
			if err := g.dial("tcp", a, nil); err == nil || !strings.Contains(err.Error(), "non-public") {
				t.Errorf("%s with the switch %v: %v", a, on, err)
			}
		}
		if !g.allowed(netip.MustParseAddr("8.8.8.8")) {
			t.Errorf("a public address refused with the switch %v", on)
		}
	}
	check(false)
	g.fakeIP.Store(true)
	check(true)
	g.fakeIP.Store(false)
	check(false)
}

// TestLimiterCancelReturnsSlot: a request that gives up while waiting for
// its turn gives the turn back, so the next request is spaced from the
// last one that went out, not from the one that never did.
func TestLimiterCancelReturnsSlot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := newLimiter(1) // one per second
		if err := l.wait(t.Context()); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if err := l.wait(ctx); err == nil {
			t.Fatal("wait outlived its context")
		}
		if err := l.wait(t.Context()); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != time.Second {
			t.Fatalf("next request waited %v after a cancelled one; want 1s", d)
		}
	})
}
