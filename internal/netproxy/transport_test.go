package netproxy_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/netproxy"
	"github.com/MERURUXD/shiki/internal/netproxy/proxytest"
)

// TestTransportThroughProxy: the server's own requests are tunnelled
// through the proxy, which is given the name unless it is a socks5 proxy,
// one that leaves resolving to the client; another proxy takes over at
// once.
func TestTransportThroughProxy(t *testing.T) {
	restore := netproxy.StubLookup(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host == "repo.test" {
			return []netip.Addr{netip.MustParseAddr("192.0.2.7")}, nil
		}
		return nil, fmt.Errorf("no such host %s", host)
	})
	defer restore()
	for scheme, want := range map[string]string{
		"http":    "tunnel repo.test:80 repo.test",
		"socks5h": "tunnel repo.test:80 repo.test",
		"socks5":  "tunnel 192.0.2.7:80 repo.test",
	} {
		t.Run(scheme, func(t *testing.T) {
			first := proxytest.Start(t, scheme != "http")
			p := &netproxy.Proxy{}
			p.Set(&url.URL{Scheme: scheme, Host: first.Addr()})
			tr := p.Transport()
			defer tr.CloseIdleConnections()
			c := &http.Client{Transport: tr}
			get := func() {
				t.Helper()
				resp, err := c.Get("http://repo.test/index.json")
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if b, _ := io.ReadAll(resp.Body); string(b) != "via proxy" {
					t.Fatalf("body %q", b)
				}
			}
			get()
			if got := first.Seen(); len(got) != 1 || got[0] != want {
				t.Fatalf("the proxy saw %q, want %q", got, want)
			}
			second := proxytest.Start(t, scheme != "http")
			p.Set(&url.URL{Scheme: scheme, Host: second.Addr()})
			get()
			if len(first.Seen()) != 1 || len(second.Seen()) != 1 {
				t.Fatalf("after switching: first %q, second %q", first.Seen(), second.Seen())
			}
		})
	}
}

// TestTransportGivesUpOnStalledProxy: a proxy that accepts and then says
// nothing is let go after the handshake timeout, though the request that
// dialed it gave up long before and net/http keeps dialing on a context of
// its own.
func TestTransportGivesUpOnStalledProxy(t *testing.T) {
	old := netproxy.HandshakeTimeout
	netproxy.HandshakeTimeout = 100 * time.Millisecond
	defer func() { netproxy.HandshakeTimeout = old }()
	for _, scheme := range []string{"http", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			closed := make(chan struct{}, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				io.Copy(io.Discard, c) // until Shiki lets go
				closed <- struct{}{}
			}()
			p := &netproxy.Proxy{}
			p.Set(&url.URL{Scheme: scheme, Host: ln.Addr().String()})
			tr := p.Transport()
			defer tr.CloseIdleConnections()
			c := &http.Client{Transport: tr, Timeout: 50 * time.Millisecond}
			if _, err := c.Get("https://repo.test/index.json"); err == nil {
				t.Fatal("a stalled proxy answered")
			}
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("the connection to the stalled proxy is still open")
			}
		})
	}
}
