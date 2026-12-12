package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// The ABI: Shiki writes a JSON call into guest memory and the guest answers
// with a JSON reply. Field names here are the contract with the host.

type call struct {
	Method string            `json:"method"`
	Source string            `json:"source,omitempty"`
	Prefs  map[string]string `json:"prefs,omitempty"`
	Page   int               `json:"page,omitempty"`
	Search *SearchQuery      `json:"search,omitempty"`
	URL    string            `json:"url,omitempty"`
	Form   map[string]string `json:"form,omitempty"` // of login
}

type reply struct {
	Result any        `json:"result,omitempty"`
	Error  *callError `json:"error,omitempty"`
}

type callError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type manifest struct {
	ABI     int          `json:"abi"`
	ID      string       `json:"id"`
	Version string       `json:"version"`
	Sources []SourceInfo `json:"sources"`
	Icon    []byte       `json:"icon,omitempty"`
}

var registered *Plugin

// Register makes p the plugin of this module. Call it once, from init.
func Register(p Plugin) {
	if registered != nil {
		panic("sdk: Register called twice")
	}
	registered = &p
}

// dispatch runs one call against p and returns the encoded reply. It never
// panics: a panicking source becomes an error reply.
func dispatch(ctx context.Context, p *Plugin, in []byte, client HTTPClient, logf func(string)) (out []byte) {
	defer func() {
		if r := recover(); r != nil {
			out = encodeReply(reply{Error: &callError{Code: "panic", Message: fmt.Sprint(r)}})
		}
	}()
	if p == nil {
		return encodeReply(reply{Error: &callError{Code: "failed", Message: "sdk: no plugin registered"}})
	}
	var c call
	if err := json.Unmarshal(in, &c); err != nil {
		return encodeReply(reply{Error: &callError{Code: "failed", Message: "sdk: bad call: " + err.Error()}})
	}
	result, err := run(ctx, p, c, client, logf)
	if err != nil {
		return encodeReply(reply{Error: toCallError(err)})
	}
	return encodeReply(reply{Result: result})
}

func run(ctx context.Context, p *Plugin, c call, client HTTPClient, logf func(string)) (any, error) {
	if c.Method == "manifest" {
		m := manifest{ABI: ABIVersion, ID: p.ID, Version: p.Version, Sources: []SourceInfo{}, Icon: p.Icon}
		for _, s := range p.Sources {
			info := s.Info()
			// Older hosts only read the boolean warning.
			switch info.ContentRating {
			case RatingSafe:
				info.NSFW = false
			case RatingMixed, RatingAdult:
				info.NSFW = true
			}
			// Go cannot make a source with a form implement Login, so the
			// manifest refuses one that does not.
			if _, ok := s.(LoginSource); len(info.Login) > 0 && !ok {
				return nil, fmt.Errorf("sdk: source %q has a login form but no Login method", info.Key)
			}
			m.Sources = append(m.Sources, info)
		}
		return m, nil
	}
	i := slices.IndexFunc(p.Sources, func(s Source) bool { return s.Info().Key == c.Source })
	if i < 0 {
		return nil, fmt.Errorf("sdk: unknown source %q", c.Source)
	}
	src := p.Sources[i]
	env := NewEnv(ctx, src.Info(), client, c.Prefs, logf)
	switch c.Method {
	case "popular":
		return src.Popular(env, c.Page)
	case "latest":
		return src.Latest(env, c.Page)
	case "search":
		if c.Search == nil {
			return nil, errors.New("sdk: search without query")
		}
		return src.Search(env, *c.Search)
	case "details":
		return src.Details(env, c.URL)
	case "chapters":
		ch, err := src.Chapters(env, c.URL)
		if ch == nil {
			ch = []Chapter{}
		}
		return ch, err
	case "pages":
		pg, err := src.Pages(env, c.URL)
		if pg == nil {
			pg = []Page{}
		}
		return pg, err
	case "login":
		// A plugin built before login answers unsupported, as for any
		// method it does not know.
		if ls, ok := src.(LoginSource); ok {
			out, err := ls.Login(env, c.Form)
			if out == nil {
				out = map[string]string{}
			}
			return out, err
		}
	}
	return nil, fmt.Errorf("%w: method %q", ErrUnsupported, c.Method)
}

func toCallError(err error) *callError {
	var se *StatusError
	switch {
	case errors.Is(err, ErrUnsupported):
		return &callError{Code: "unsupported", Message: err.Error()}
	case errors.As(err, &se):
		return &callError{Code: "http", Message: err.Error()}
	}
	return &callError{Code: "failed", Message: err.Error()}
}

func encodeReply(r reply) []byte {
	b, err := json.Marshal(r)
	if err != nil {
		b, _ = json.Marshal(reply{Error: &callError{Code: "failed", Message: "sdk: encode reply: " + err.Error()}})
	}
	return b
}
