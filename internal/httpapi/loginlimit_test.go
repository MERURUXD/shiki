package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
)

func TestLoginThrottlesFailuresPerClient(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.setupAdmin()
	wrong := map[string]string{"name": "admin", "password": "wrong-password"}
	for range loginBurst {
		e.want(401, "POST", "/api/v1/auth/login", "", wrong, nil)
	}
	var ae api.Error
	e.want(429, "POST", "/api/v1/auth/login", "", wrong, &ae)
	if ae.Code != api.CodeTooManyRequests {
		t.Fatalf("code %q", ae.Code)
	}
	// The right password is refused too until the allowance refills;
	// otherwise the limit would not stop guessing.
	e.want(429, "POST", "/api/v1/auth/login", "", map[string]string{"name": "admin", "password": "admin-pass-1"}, nil)

	req, _ := http.NewRequest("POST", e.url+"/api/v1/auth/login", strings.NewReader(`{"name":"admin","password":"x"}`))
	resp, err := e.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("status %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if strings.Contains(e.log.String(), "wrong-password") {
		t.Fatal("password logged")
	}
}

func TestLoginSuccessCostsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.setupAdmin()
	for range 2 * loginBurst {
		e.login("admin", "admin-pass-1")
	}
}

func TestLoginLimiterRefills(t *testing.T) {
	t.Parallel()
	l := newLoginLimiter()
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	r := httptest.NewRequest("POST", "/", nil)
	r.RemoteAddr = "203.0.113.7:4321"
	key := clientKey(r)
	for range loginBurst {
		if l.reserve(key) != 0 {
			t.Fatal("refused within the burst")
		}
	}
	if wait := l.reserve(key); wait != loginRefill {
		t.Fatalf("wait %v, want %v", wait, loginRefill)
	}
	now = now.Add(loginRefill)
	// One refilled token is one attempt, however many arrive together.
	if l.reserve(key) != 0 {
		t.Fatal("still refused after a refill period")
	}
	if l.reserve(key) == 0 {
		t.Fatal("refill granted more than one attempt")
	}
	l.refund(key)
	if l.reserve(key) != 0 {
		t.Fatal("refunded attempt not usable")
	}
	other := httptest.NewRequest("POST", "/", nil)
	other.RemoteAddr = "198.51.100.1:1"
	if l.reserve(clientKey(other)) != 0 {
		t.Fatal("another client was throttled")
	}
}

// TestLoginRefusesAccountsWithoutPassword covers a data directory first
// used in embedded mode: its local user has no password and must not be
// reachable through the dummy hash that stands in for one.
func TestLoginRefusesAccountsWithoutPassword(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.setupAdmin()
	if _, err := e.db.EnsureLocalUser(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"local", "nobody"} {
		e.want(401, "POST", "/api/v1/auth/login", "", map[string]string{"name": name, "password": "not a real password"}, nil)
	}
	// Both attempts counted as failures.
	for range loginBurst - 2 {
		e.want(401, "POST", "/api/v1/auth/login", "", map[string]string{"name": "nobody", "password": "x"}, nil)
	}
	e.want(429, "POST", "/api/v1/auth/login", "", map[string]string{"name": "nobody", "password": "x"}, nil)
}

// TestJSONBodyReadUnderDeadline sends a JSON value but withholds the rest
// of the declared body; the server must answer once the deadline passes
// instead of waiting for the remainder.
func TestJSONBodyReadUnderDeadline(t *testing.T) {
	old := jsonBodyTimeout
	jsonBodyTimeout = 200 * time.Millisecond
	t.Cleanup(func() { jsonBodyTimeout = old })
	e := newEnv(t, nil)
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "POST /api/v1/auth/login HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n"+
		"Content-Length: 1000\r\n\r\n"+`{"name":"a","password":"b"}`)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response while the body was withheld: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status %d, want %d; body=%q", resp.StatusCode, http.StatusRequestTimeout, body)
	}
	var ae api.Error
	if err := json.Unmarshal(body, &ae); err != nil {
		t.Fatalf("decode error body %q: %v", body, err)
	}
	if ae.Code != api.CodeInvalid || strings.Contains(ae.Message, "read tcp") {
		t.Fatalf("error = %+v, want code %q without TCP address leak", ae, api.CodeInvalid)
	}
}

func TestClientKeyGroupsIPv6Prefix(t *testing.T) {
	t.Parallel()
	key := func(addr string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = addr
		return clientKey(r).String()
	}
	if a, b := key("[2001:db8:1:2::1]:80"), key("[2001:db8:1:2:ffff::9]:81"); a != b {
		t.Errorf("same /64 split: %s vs %s", a, b)
	}
	if a, b := key("[2001:db8:1:2::1]:80"), key("[2001:db8:1:3::1]:80"); a == b {
		t.Errorf("different /64 merged: %s", a)
	}
	if a, b := key("[::ffff:192.0.2.1]:80"), key("192.0.2.1:80"); a != b {
		t.Errorf("mapped IPv4 split: %s vs %s", a, b)
	}
}

func TestVerifyRefusesWhenSlotsAreFull(t *testing.T) {
	t.Parallel()
	l := newLoginLimiter()
	for range cap(l.slots) {
		l.slots <- struct{}{}
	}
	_, err := l.verify(context.Background(), "unused", "unused")
	var tmr *tooManyRequests
	if !errors.As(err, &tmr) {
		t.Fatalf("err %v, want tooManyRequests", err)
	}
}
