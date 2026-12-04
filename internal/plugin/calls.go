package plugin

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
)

// Source calls. prefs are the source's stored preference values; missing
// ones take their defaults inside the plugin.

func (p *Plugin) Popular(ctx context.Context, source string, prefs map[string]string, page int) (MangaPage, error) {
	var out MangaPage
	if err := p.do(ctx, call{Method: "popular", Source: source, Prefs: prefs, Page: page}, &out); err != nil {
		return out, err
	}
	return out, p.checkPage(out)
}

func (p *Plugin) Latest(ctx context.Context, source string, prefs map[string]string, page int) (MangaPage, error) {
	var out MangaPage
	if err := p.do(ctx, call{Method: "latest", Source: source, Prefs: prefs, Page: page}, &out); err != nil {
		return out, err
	}
	return out, p.checkPage(out)
}

func (p *Plugin) Search(ctx context.Context, source string, prefs map[string]string, q SearchQuery) (MangaPage, error) {
	var out MangaPage
	if err := p.do(ctx, call{Method: "search", Source: source, Prefs: prefs, Search: &q}, &out); err != nil {
		return out, err
	}
	return out, p.checkPage(out)
}

func (p *Plugin) Details(ctx context.Context, source string, prefs map[string]string, mangaURL string) (Manga, error) {
	var out Manga
	if err := p.do(ctx, call{Method: "details", Source: source, Prefs: prefs, URL: mangaURL}, &out); err != nil {
		return out, err
	}
	if out.URL == "" {
		out.URL = mangaURL
	}
	return out, p.checkManga(out)
}

func (p *Plugin) Chapters(ctx context.Context, source string, prefs map[string]string, mangaURL string) ([]Chapter, error) {
	var out []Chapter
	if err := p.do(ctx, call{Method: "chapters", Source: source, Prefs: prefs, URL: mangaURL}, &out); err != nil {
		return nil, err
	}
	for _, c := range out {
		if c.URL == "" {
			return nil, p.invalid("chapter without URL")
		}
	}
	return out, nil
}

const (
	maxTextPageLines = 500
	maxTextPageBytes = 256 << 10
)

func (p *Plugin) Pages(ctx context.Context, source string, prefs map[string]string, chapterURL string) ([]Page, error) {
	var out []Page
	if err := p.do(ctx, call{Method: "pages", Source: source, Prefs: prefs, URL: chapterURL}, &out); err != nil {
		return nil, err
	}
	for _, pg := range out {
		if pg.Text != nil {
			if pg.URL != "" || len(pg.Headers) > 0 {
				return nil, p.invalid("text page must not carry URL or headers")
			}
			if err := p.checkTextPage(pg.Text); err != nil {
				return nil, err
			}
			continue
		}
		if u, err := url.Parse(pg.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			bad := redactURL(pg.URL) // whole, so a path without a leading slash is redacted too
			return nil, p.invalid(fmt.Sprintf("page URL %q", bad))
		}
		if err := ValidHeaders(pg.Headers); err != nil {
			return nil, p.invalid("page " + err.Error())
		}
	}
	return out, nil
}

func (p *Plugin) checkTextPage(tp *TextPage) error {
	if len(tp.Lines) > maxTextPageLines {
		return p.invalid(fmt.Sprintf("text page has %d lines, limit %d", len(tp.Lines), maxTextPageLines))
	}
	total := len(tp.Title)
	if total > maxTextPageBytes {
		return p.invalid("text page too large")
	}
	hasContent := tp.Title != ""
	for _, line := range tp.Lines {
		total += len(line)
		if line != "" {
			hasContent = true
		}
		if total > maxTextPageBytes {
			return p.invalid("text page too large")
		}
	}
	if !hasContent {
		return p.invalid("empty text page")
	}
	return nil
}

// Login trades the values of the source's login form for preferences to
// store. The form is never kept; only the caller decides what of the
// result is.
func (p *Plugin) Login(ctx context.Context, source string, prefs, form map[string]string) (map[string]string, error) {
	var out map[string]string
	if err := p.do(ctx, call{Method: "login", Source: source, Prefs: prefs, Form: form}, &out); err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(out)), func(v string) bool { return v != "" }) {
		return nil, p.invalid("login kept nothing")
	}
	prefFields := ValueFields(p.sources[source].info.Preferences)
	for k, v := range out {
		i := slices.IndexFunc(prefFields, func(f Field) bool { return f.Key == k })
		if i < 0 || prefFields[i].Type != FieldSecret || !prefFields[i].ValidValue(v) {
			return nil, p.invalid(fmt.Sprintf("login result %q is not a secret preference", k))
		}
	}
	return out, nil
}

func (p *Plugin) checkPage(mp MangaPage) error {
	for _, m := range mp.Manga {
		if err := p.checkManga(m); err != nil {
			return err
		}
	}
	return nil
}

func (p *Plugin) checkManga(m Manga) error {
	if m.URL == "" || m.Title == "" {
		return p.invalid("manga without URL or title")
	}
	if m.Status < 0 || m.Status > 6 {
		return p.invalid(fmt.Sprintf("manga status %d", m.Status))
	}
	return nil
}

func (p *Plugin) invalid(what string) error {
	return &Error{Plugin: p.man.ID, Code: "failed", Message: redactURLs("invalid result: " + what)}
}
