package tracking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
)

// Error is a tracker's failure as clients may see it: no URL, token or
// response body, which could carry credentials.
type Error struct {
	Tracker string
	Status  int // the tracker's HTTP status, 0 if it was not reached
	Msg     string
	body    []byte // for telling failures apart; never shown
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s: %s (HTTP %d)", e.Tracker, e.Msg, e.Status)
	}
	return e.Tracker + ": " + e.Msg
}

// ErrExpired means the tracker refused the user's login; logging in again
// is the only fix.
var ErrExpired = errors.New("login expired, log in again")

const maxResponse = 4 << 20

// call sends one request and decodes a JSON reply into out (unless nil).
// A 401 is ErrExpired; other failures are *Error.
func call(ctx context.Context, c *http.Client, name, ua, method, url, token, contentType string, body []byte, out any) error {
	return callWith(ctx, c, name, ua, method, url, token, contentType, nil, body, out)
}

// callWith is call with headers of the tracker's own.
func callWith(ctx context.Context, c *http.Client, name, ua, method, url, token, contentType string, header http.Header, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return &Error{Tracker: name, Msg: "bad request"}
	}
	maps.Copy(req.Header, header)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", ua)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The error text names the URL, which is harmless here, but keep
		// the message uniform with the rest.
		return &Error{Tracker: name, Msg: "unreachable"}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return &Error{Tracker: name, Msg: "reply cut short"}
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%s: %w", name, ErrExpired)
	case resp.StatusCode == http.StatusNotFound:
		return &Error{Tracker: name, Status: resp.StatusCode, Msg: "not found", body: data}
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return &Error{Tracker: name, Status: resp.StatusCode, Msg: "request refused", body: data}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &Error{Tracker: name, Msg: "unexpected reply"}
	}
	return nil
}

func jsonBody(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only our own maps and structs
	}
	return b
}

func isNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// cleanText trims and caps text from a tracker.
func cleanText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = strings.ToValidUTF8(s[:max], "")
	}
	return s
}
