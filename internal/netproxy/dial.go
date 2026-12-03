package netproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"
)

// HandshakeTimeout bounds the TLS, CONNECT or SOCKS5 exchange with the
// proxy after the TCP connection is up.
var HandshakeTimeout = 15 * time.Second

// DialTimeout bounds a whole dial through the proxy to one destination:
// resolving it and trying each of its addresses.
var DialTimeout = 30 * time.Second

// lookupNetIP resolves names that socks5 proxies leave to the client.
var lookupNetIP = net.DefaultResolver.LookupNetIP

// Dial opens a tunnel through proxy u to addr, host:port. A socks5 proxy is
// handed the addresses the name resolves to here, any other the name.
// net/http dials with a context detached from the request, so the whole
// dial gets DialTimeout.
func Dial(ctx context.Context, dialer *net.Dialer, u *url.URL, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, DialTimeout)
	defer cancel()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if _, err := netip.ParseAddr(host); err == nil || u.Scheme != "socks5" {
		return DialThrough(ctx, dialer, u, addr)
	}
	ips, err := lookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, ip := range ips {
		conn, err := DialThrough(ctx, dialer, u, net.JoinHostPort(ip.Unmap().String(), port))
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

// DialThrough opens a tunnel through proxy u to target, host:port. Given an
// IP address, the proxy reaches exactly that, so a caller that resolved
// and checked a name hands over the checked address. dialer reaches the
// proxy itself.
func DialThrough(ctx context.Context, dialer *net.Dialer, u *url.URL, target string) (net.Conn, error) {
	raw, err := dialer.DialContext(ctx, "tcp", Addr(u))
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			raw.Close()
		}
	}()
	// The handshake is bounded by HandshakeTimeout as well as ctx: net/http
	// may dial with a context that outlives the request. Deadlines set on
	// raw reach the TLS layer above it. Afterwards the caller owns them.
	dl := time.Now().Add(HandshakeTimeout)
	if d, has := ctx.Deadline(); has && d.Before(dl) {
		dl = d
	}
	raw.SetDeadline(dl)
	stop := context.AfterFunc(ctx, func() { raw.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	conn := raw
	if u.Scheme == "https" {
		tc := tls.Client(raw, &tls.Config{ServerName: u.Hostname()})
		if err := tc.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("proxy: %w", err)
		}
		conn = tc
	}
	switch u.Scheme {
	case "http", "https":
		conn, err = connectTunnel(conn, target)
	default:
		err = socks5Connect(conn, target)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("proxy: %w", err)
	}
	if !stop() {
		return nil, ctx.Err()
	}
	if err := raw.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	ok = true
	return conn, nil
}

func connectTunnel(conn net.Conn, addr string) (net.Conn, error) {
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: http.Header{}}
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("CONNECT %s: %s", addr, resp.Status)
	}
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// socks5Connect asks for a CONNECT without authentication (RFC 1928), to
// an IP address or, failing that, a name.
func socks5Connect(conn net.Conn, target string) error {
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		return err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return fmt.Errorf("socks5: bad port in %s", target)
	}
	req := []byte{5, 1, 0}
	if a, err := netip.ParseAddr(host); err == nil {
		a = a.Unmap()
		if a.Is4() {
			req = append(req, 1)
		} else {
			req = append(req, 4)
		}
		req = append(req, a.AsSlice()...)
	} else {
		if len(host) == 0 || len(host) > 255 {
			return fmt.Errorf("socks5: cannot name %q", host)
		}
		req = append(req, 3, byte(len(host)))
		req = append(req, host...)
	}
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return err
	}
	var hello [2]byte
	if _, err := io.ReadFull(conn, hello[:]); err != nil {
		return err
	}
	if hello[0] != 5 || hello[1] != 0 {
		return errors.New("socks5: the proxy wants authentication")
	}
	if _, err := conn.Write(req); err != nil {
		return err
	}
	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return err
	}
	if head[0] != 5 {
		return errors.New("socks5: malformed reply")
	}
	if head[1] != 0 {
		return fmt.Errorf("socks5: connect %s refused (code %d)", target, head[1])
	}
	var skip int
	switch head[3] {
	case 1:
		skip = 4
	case 4:
		skip = 16
	case 3:
		var n [1]byte
		if _, err := io.ReadFull(conn, n[:]); err != nil {
			return err
		}
		skip = int(n[0])
	default:
		return errors.New("socks5: malformed reply")
	}
	_, err = io.CopyN(io.Discard, conn, int64(skip+2)) // bound address and port
	return err
}
