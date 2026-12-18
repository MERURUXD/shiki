// Package syncyomi implements the SyncYomi v2 HTTP exchange.
package syncyomi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
)

type Client struct {
	URL, Token, Device string
	Transport          http.RoundTripper
}

type Request struct {
	Cursor            int64
	Full              bool
	DeletedCategories []string
	Deletions         []mihon.Deletion
	Backup            *mihon.SyncBackup
}

type Response struct {
	Cursor        int64
	FullRequested bool
	Backup        *mihon.SyncBackup
}

// Only claim fields Shiki can round-trip. In particular, claiming manga 18
// would let an upload without tracking unlink another client's trackers.
const knownFields = "manga=1,2,17,100,106,109;chapter=1,4-6,11,12;history=1,2"

var errURL = errors.New("syncyomi: invalid server URL")

// NormalizeURL takes a server base URL including any reverse proxy prefix.
func NormalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") || strings.HasSuffix(u.Host, ":") {
		return "", errURL
	}
	if p := u.Port(); p != "" {
		if port, err := strconv.ParseUint(p, 10, 16); err != nil || port == 0 {
			return "", errURL
		}
	}
	host := strings.ToLower(u.Hostname())
	ip, _ := netip.ParseAddr(host)
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "localhost" || ip.IsLoopback())) {
		return "", errors.New("syncyomi: HTTPS required outside loopback")
	}
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/"), nil
}

func (c Client) send(ctx context.Context, endpoint string, body []byte, headers http.Header) (*http.Response, error) {
	base, err := NormalizeURL(c.URL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.Token) == "" || strings.TrimSpace(c.Device) == "" || len(c.Device) > 128 {
		return nil, errors.New("syncyomi: invalid credentials or device")
	}
	method := http.MethodPost
	if body == nil {
		method = http.MethodGet
	}
	r, err := http.NewRequestWithContext(ctx, method, base+"/api/sync/v2/"+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errURL
	}
	r.Header = headers
	r.Header.Set("X-API-Token", c.Token)
	r.Header.Set("X-Device-ID", c.Device)
	r.Header.Set("X-App-Name", "Shiki")
	client := http.Client{
		Transport:     c.Transport,
		Timeout:       5 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(r)
	if err != nil {
		return nil, safeError(ctx, "request failed")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("syncyomi: HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

// Transport and decoder errors can contain private URLs or server data.
func safeError(ctx context.Context, msg string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("syncyomi: " + msg)
}

func (c Client) exchangeJSON(ctx context.Context, endpoint string, body []byte, out any) error {
	h := make(http.Header)
	if body != nil {
		h.Set("Content-Type", "application/json")
	}
	resp, err := c.send(ctx, endpoint, body, h)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const limit = 64 << 10
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(b) > limit || json.Unmarshal(b, out) != nil {
		return safeError(ctx, "invalid JSON response")
	}
	return nil
}

func (c Client) Probe(ctx context.Context) error {
	var caps struct {
		Version     int
		Features    []string
		KnownFields struct{ Kinds []string }
	}
	if err := c.exchangeJSON(ctx, "capabilities", nil, &caps); err != nil {
		return err
	}
	kinds := caps.KnownFields.Kinds
	if caps.Version != 2 || !slices.Contains(caps.Features, "known-fields") ||
		!slices.Contains(kinds, "manga") || !slices.Contains(kinds, "chapter") || !slices.Contains(kinds, "history") {
		return errors.New("syncyomi: v2 with known-fields required")
	}
	return nil
}

func (c Client) deleteItems(ctx context.Context, items []mihon.Deletion) error {
	// v1.9.1 acknowledges even invalid keys and unknown kinds as no-ops.
	for _, item := range items {
		switch item.Kind {
		case "manga", "chapter", "history", "category":
		default:
			return errors.New("syncyomi: unsupported deletion kind")
		}
		if item.Key == "" || len(item.Key) > 4096 || strings.ContainsRune(item.Key, 0) || !utf8.ValidString(item.Key) || item.At < 0 {
			return errors.New("syncyomi: invalid deletion")
		}
	}
	b, err := json.Marshal(struct {
		Items []mihon.Deletion `json:"items"`
	}{items})
	if err != nil {
		return errors.New("syncyomi: invalid deletions")
	}
	var ack struct{ Acknowledged int }
	if err := c.exchangeJSON(ctx, "deletions", b, &ack); err != nil {
		return err
	}
	if ack.Acknowledged != len(items) {
		return errors.New("syncyomi: incomplete deletion acknowledgement")
	}
	return nil
}

// Merge requires a successful Probe for this server. Keep the whole request
// pending until the response and its cursor have been committed together.
func (c Client) Merge(ctx context.Context, req Request) (Response, error) {
	if req.Cursor < 0 || req.Backup == nil {
		return Response{}, errors.New("syncyomi: invalid merge request")
	}
	h := make(http.Header)
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Encoding", "gzip")
	h.Set("X-Sync-Known-Fields", knownFields)
	h.Set("X-Sync-Cursor", strconv.FormatInt(req.Cursor, 10))
	if req.Full {
		h.Set("X-Sync-Full", "true")
	}
	if len(req.DeletedCategories) > 0 {
		for _, uid := range req.DeletedCategories {
			if _, err := strconv.ParseInt(uid, 10, 64); err != nil {
				return Response{}, errors.New("syncyomi: invalid category UID")
			}
		}
		h.Set("X-Sync-Deleted-Categories", strings.Join(req.DeletedCategories, ","))
	}
	var body bytes.Buffer
	if err := mihon.EncodeSync(&body, req.Backup); err != nil {
		return Response{}, errors.New("syncyomi: cannot encode backup")
	}
	if len(req.Deletions) > 0 {
		if err := c.deleteItems(ctx, req.Deletions); err != nil {
			return Response{}, err
		}
	}
	resp, err := c.send(ctx, "merge", body.Bytes(), h)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()
	cursor, err := strconv.ParseInt(resp.Header.Get("X-Sync-Cursor"), 10, 64)
	full := resp.Header.Get("X-Sync-Full-Requested")
	if err != nil || cursor < 0 || (full != "" && full != "false" && full != "true") {
		return Response{}, errors.New("syncyomi: invalid merge headers")
	}
	backup, err := mihon.DecodeSync(resp.Body, 512<<20)
	if err != nil {
		return Response{}, safeError(ctx, "invalid merge response")
	}
	return Response{Cursor: cursor, FullRequested: full == "true", Backup: backup}, nil
}
