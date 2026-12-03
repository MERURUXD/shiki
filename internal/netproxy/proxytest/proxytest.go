// Package proxytest is a local HTTP CONNECT or SOCKS5 proxy for tests. It
// never connects anywhere: whatever comes through a tunnel it answers
// itself, and it records what it was asked for.
package proxytest

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"testing"
)

type Proxy struct {
	ln    net.Listener
	mu    sync.Mutex
	asked []string
	wg    sync.WaitGroup
}

// Start serves a SOCKS5 proxy when socks is set, an HTTP one otherwise,
// until the test ends.
func Start(t testing.TB, socks bool) *Proxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{ln: ln}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				defer c.Close()
				p.serve(c, socks)
			}()
		}
	}()
	t.Cleanup(func() { ln.Close(); p.wg.Wait() })
	return p
}

// Addr is the proxy's host:port.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

// Seen lists, in order, "tunnel <target> <Host header>" for each request
// that came through a tunnel and "forward <URL> <Host header>" for each
// plain HTTP request forwarded the ordinary way.
func (p *Proxy) Seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asked...)
}

func (p *Proxy) serve(c net.Conn, socks bool) {
	br := bufio.NewReader(c)
	record := func(entry string) {
		p.mu.Lock()
		p.asked = append(p.asked, entry)
		p.mu.Unlock()
	}
	reply := func() { io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nvia proxy") }
	var target string
	if socks {
		var b [4]byte
		if _, err := io.ReadFull(br, b[:3]); err != nil {
			return
		}
		c.Write([]byte{5, 0})
		if _, err := io.ReadFull(br, b[:4]); err != nil {
			return
		}
		var host string
		switch b[3] {
		case 1, 4:
			ip := make([]byte, map[byte]int{1: 4, 4: 16}[b[3]])
			if _, err := io.ReadFull(br, ip); err != nil {
				return
			}
			a, _ := netip.AddrFromSlice(ip)
			host = a.String()
		case 3:
			n, err := br.ReadByte()
			if err != nil {
				return
			}
			name := make([]byte, n)
			if _, err := io.ReadFull(br, name); err != nil {
				return
			}
			host = string(name)
		default:
			return
		}
		var port [2]byte
		if _, err := io.ReadFull(br, port[:]); err != nil {
			return
		}
		target = net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(port[:]))))
		c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	} else {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if req.Method != http.MethodConnect {
			// Forwarded plain HTTP: the proxy would connect to the URL.
			for {
				record("forward " + req.URL.String() + " " + req.Host)
				reply()
				if req, err = http.ReadRequest(br); err != nil {
					return
				}
			}
		}
		target = req.Host
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	}
	// Answer what comes through the tunnel, keeping it open for reuse.
	for {
		inner, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		record("tunnel " + target + " " + inner.Host)
		reply()
	}
}
