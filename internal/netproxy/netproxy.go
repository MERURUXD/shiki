// Package netproxy holds the proxy the server's outbound requests go
// through: plugin requests, images, plugin repository indexes and trackers.
// Changing it takes effect with the next request.
package netproxy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// Parse checks a proxy setting: empty for none, or scheme://host:port with
// scheme http, https, socks5 or socks5h. Credentials are refused: settings
// are not a secret store and admins read them back.
func Parse(s string) (*url.URL, error) {
	if s == "" {
		return nil, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, invalid("proxy is not a URL")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h":
		return nil, invalid("proxy scheme must be http, https, socks5 or socks5h")
	case u.User != nil:
		return nil, invalid("proxy must not carry credentials")
	case u.Hostname() == "" || u.Opaque != "":
		return nil, invalid("proxy needs a host")
	case !hostPort(u.Host):
		return nil, invalid("proxy must be scheme://host:port")
	case !validPort(u.Port()):
		return nil, invalid("proxy needs a port from 1 to 65535")
	case strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "":
		return nil, invalid("proxy must be only scheme://host:port")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// hostPort reports whether s is one host and a port: url.Parse takes
// "proxy:80:81" as host "proxy:80", which no dial can reach.
func hostPort(s string) bool {
	_, _, err := net.SplitHostPort(s)
	return err == nil
}

func validPort(s string) bool {
	n, err := strconv.ParseUint(s, 10, 16)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == s
}

func invalid(msg string) error { return fmt.Errorf("%w: %s", model.ErrInvalid, msg) }

// Proxy is the current proxy, or none. The zero value and a nil *Proxy go
// direct.
type Proxy struct {
	u atomic.Pointer[url.URL]
}

// Set changes the proxy; nil goes direct.
func (p *Proxy) Set(u *url.URL) { p.u.Store(u) }

// URL is the current proxy, nil for none.
func (p *Proxy) URL() *url.URL {
	if p == nil {
		return nil
	}
	return p.u.Load()
}

// Addr is the address a transport dials to reach u: host:port, as
// net/http's canonical form of the proxy address.
func Addr(u *url.URL) string { return net.JoinHostPort(u.Hostname(), u.Port()) }

// Transport goes through the proxy, for requests whose destination an
// admin or Shiki itself chose. Plugin requests go through the plugin
// runtime's guarded transport instead. It tunnels every request through
// Dial rather than leaving the proxy to net/http, whose CONNECT and SOCKS
// handshakes run on a dial context detached from the request and so wait
// on a stalled proxy for good. Its other settings are net/http's
// defaults, built here rather than cloned from http.DefaultTransport,
// which a host embedding Shiki may have replaced with another type.
func (p *Proxy) Transport() *Switching {
	return NewSwitching(p, func(u *url.URL) *http.Transport {
		d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		t := &http.Transport{
			DialContext:           d.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		if u != nil {
			t.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) { return Dial(ctx, d, u, addr) }
		}
		return t
	})
}
