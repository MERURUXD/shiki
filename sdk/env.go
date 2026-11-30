package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
)

// Request is an HTTP request Shiki performs for a source. Header values are
// single strings; Shiki adds nothing but cookies the site set earlier.
type Request struct {
	Method string            `json:"method,omitempty"` // GET when empty
	URL    string            `json:"url"`
	Header map[string]string `json:"header,omitempty"`
	Body   []byte            `json:"body,omitempty"`
}

// Response is a completed HTTP exchange. Any status is a response, not an
// error; Header keys are canonical (Content-Type) and repeated values are
// joined with ", ".
type Response struct {
	Status int               `json:"status"`
	Header map[string]string `json:"header,omitempty"`
	Body   []byte            `json:"body,omitempty"`
	URL    string            `json:"url"` // after redirects
}

// HTTPClient performs requests. Inside Shiki it is the host; in tests it is
// sdktest.Client.
type HTTPClient interface {
	Do(ctx context.Context, req *Request) (*Response, error)
}

// StatusError is returned by Env.Fetch and Env.GetJSON for a non-2xx status.
type StatusError struct {
	Status int
	URL    string
}

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d from %s", e.Status, e.URL) }

// Env is what one call gets from Shiki: its context, the network and the
// source's preferences.
type Env struct {
	ctx   context.Context
	http  HTTPClient
	prefs map[string]string
	logf  func(string)
}

// NewEnv builds an Env. Plugins never call it; tests and the runtime do.
// Preference values missing from prefs fall back to the field defaults of
// info.
func NewEnv(ctx context.Context, info SourceInfo, client HTTPClient, prefs map[string]string, logf func(string)) *Env {
	p := map[string]string{}
	for _, f := range info.Preferences {
		p[f.Key] = f.defaultValue()
	}
	maps.Copy(p, prefs)
	if logf == nil {
		logf = func(string) {}
	}
	return &Env{ctx: ctx, http: client, prefs: p, logf: logf}
}

func (e *Env) Context() context.Context { return e.ctx }

// Do performs req and returns the response whatever its status.
func (e *Env) Do(req *Request) (*Response, error) {
	if err := e.ctx.Err(); err != nil {
		return nil, err
	}
	return e.http.Do(e.ctx, req)
}

// Fetch performs req and fails on a non-2xx status.
func (e *Env) Fetch(req *Request) (*Response, error) {
	resp, err := e.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.Status < 200 || resp.Status > 299 {
		return nil, &StatusError{Status: resp.Status, URL: req.URL}
	}
	return resp, nil
}

// GetJSON fetches url with header and decodes the JSON body into v.
func (e *Env) GetJSON(url string, header map[string]string, v any) error {
	resp, err := e.Fetch(&Request{URL: url, Header: header})
	if err != nil {
		return err
	}
	if err := json.Unmarshal(resp.Body, v); err != nil {
		return fmt.Errorf("decode %s: %w", url, err)
	}
	return nil
}

// Pref returns a preference value, or its default when unset.
func (e *Env) Pref(key string) string { return e.prefs[key] }

// PrefMulti returns the values of a FieldMulti preference.
func (e *Env) PrefMulti(key string) []string { return ParseMulti(e.prefs[key]) }

// Logf writes to Shiki's log, attributed to the source. Never log
// preference values or tokens.
func (e *Env) Logf(format string, args ...any) {
	e.logf(strings.TrimSpace(fmt.Sprintf(format, args...)))
}
