package netproxy

import (
	"context"
	"errors"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]string{
		"":                         "",
		"http://127.0.0.1:7890":    "http://127.0.0.1:7890",
		"https://proxy.test:443/":  "https://proxy.test:443",
		"socks5://[::1]:1080":      "socks5://[::1]:1080",
		"socks5h://localhost:1080": "socks5h://localhost:1080",
	} {
		u, err := Parse(in)
		got := ""
		if u != nil {
			got = u.String()
		}
		if err != nil || got != want {
			t.Errorf("Parse(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"127.0.0.1:7890", "ftp://h:21", "http://u:p@h:1", "http://h", "http://:80",
		"http://h:0", "http://h:65536", "http://h:080", "http://h:+80",
		"http://h:1/x", "http://h:1?q", "http://h:1#f", "socks5:h:1", "http://proxy:80:81"} {
		if _, err := Parse(in); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("Parse(%q) = %v, want invalid", in, err)
		}
	}
	if got := Addr(must(Parse("socks5://[::1]:1080"))); got != "[::1]:1080" {
		t.Errorf("Addr = %q", got)
	}
	var none *Proxy
	if none.URL() != nil {
		t.Error("a nil proxy has a URL")
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestHandshakeTimeout: a proxy that accepts and then says nothing gives up
// after HandshakeTimeout, though the context never ends.
func TestHandshakeTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan net.Conn, 4)
	go func() {
		defer close(held)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held <- c
		}
	}()
	defer func() {
		ln.Close()
		for c := range held {
			c.Close()
		}
	}()
	old := HandshakeTimeout
	HandshakeTimeout = 100 * time.Millisecond
	defer func() { HandshakeTimeout = old }()
	target := "8.8.8.8:80"
	for _, scheme := range []string{"http", "socks5"} {
		start := time.Now()
		_, err := DialThrough(context.Background(), &net.Dialer{}, &url.URL{Scheme: scheme, Host: ln.Addr().String()}, target)
		if err == nil || time.Since(start) > 5*time.Second {
			t.Fatalf("%s: %v after %v", scheme, err, time.Since(start))
		}
	}
}
