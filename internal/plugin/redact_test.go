package plugin

import (
	"strings"
	"testing"
)

func TestRedactURLs(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"HTTP 403 from https://api.site.test/chapter/1?token=abc&sign=x":                       "HTTP 403 from https://api.site.test/chapter/1",
		`Get "https://user:pass@img.site.test/a.jpg?e=1#frag": dial tcp: refused`:              `Get "https://img.site.test/a.jpg": dial tcp: refused`,
		"decode http://h.test?x=1: unexpected end; then ftp://u@f.test/p#a done":               "decode http://h.test unexpected end; then ftp://f.test/p done",
		"用户权限不足，请提升用户等级":                                                                       "用户权限不足，请提升用户等级",
		"see https://site.test/a/b.":                                                           "see https://site.test/a/b.",
		"<https://site.test/x?k=v>":                                                            "<https://site.test/x>",
		"https://a.test/x,https://user:pass@b.test/y and http://c.test/?n=https://u:p@d.test/": "https://a.test/x,https://b.test/y and http://c.test/",
		"https://@site.test/?a=b":                                                              "https://site.test/",
		// Relative and protocol-relative URLs.
		"GET /image?token=secret failed":                   "GET /image failed",
		"fetch //user:pass@host.test/image: refused":       "fetch //host.test/image: refused",
		`page "/img/1.webp#sig", url=/a?b, (/c?d)`:         `page "/img/1.webp", url=/a (/c`,
		"/first?x then a/b?c and 1/2? or why?":             "/first then a/b and 1/2? or why?",
		`invalid URL "http:opaque?token=secret"`:           `invalid URL "http:opaque"`,
		"mailto:user@example.test?token=secret, issue #12": "mailto:user@example.test issue ",
		"urn:x:y#frag":                                      "urn:x:y",
		"//u:p@a.test/x,//v:q@b.test/y":                     "//a.test/x,//b.test/y",
		"https://site.test/user's?token=secret":             "https://site.test/user's",
		"https://o'neil:pw@site.test/a":                     "https://site.test/a",
		"'https://site.test/a?k=v' and 'https://s.test/b'.": "'https://site.test/a and 'https://s.test/b'.",
		"comment // nothing here":                           "comment // nothing here",
		// Whatever follows a cut goes with it, punctuation included.
		"GET image?token=secret failed":         "GET image failed",
		"redirected to ?token=secret":           "redirected to ",
		"https://h.test/x?token=abc!!! retry":   "https://h.test/x retry",
		"x?token=') then":                       "x then",
		"[why?](https://h.test/x?token=secret)": "[why",
		"https://h.test/x?!!! then":             "https://h.test/x then",
		"what?! and x#":                         "what and x",
		// Unspaced text is one word, so a site message loses what follows
		// an ASCII mark; a full-width "？" or "＃" is no delimiter.
		"第#3话不存在，请稍后重试": "第",
		"用户不存在？请检查账号":   "用户不存在？请检查账号",
	} {
		if got := redactURLs(in); got != want {
			t.Errorf("redactURLs(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactURL(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"/image?token=secret#x":          "/image",
		"img/1.webp":                     "img/1.webp",
		"img/1.webp?sig=s":               "img/1.webp",
		"ftp://u:p@h.test/a?b":           "ftp://h.test/a",
		"//u:p@h.test/a":                 "//h.test/a",
		"data:image/png;base64,AAAA?x=1": "data:image/png;base64,AAAA",
	} {
		if got := redactURL(in); got != want {
			t.Errorf("redactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactSecrets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		msg     string
		secrets []string
		want    string
	}{
		{"password fictional-pass refused", []string{"fictional-pass"}, "password *** refused"},
		{"token abc and abcdef", []string{"abc", "abcdef"}, "token *** and ***"},
		// A secret holding a URL delimiter keeps it, so the query is still cut.
		{"GET https://site.test/image?token=private failed", []string{"?token="}, "GET https://site.test/image failed"},
		{"GET https://fictional:pw@site.test/a failed", []string{"fictional:pw"}, "GET https://site.test/a failed"},
		{"secret ?? refused", []string{"??"}, "secret *** refused"},
	} {
		if got := redactURLs(redactSecrets(tc.msg, tc.secrets)); got != tc.want {
			t.Errorf("%q with %q = %q, want %q", tc.msg, tc.secrets, got, tc.want)
		}
	}
}

// TestRedactLineCutsAtOriginalOffset: masks shorten what they replace, so
// a line cut after masking would take in the start of a secret that the
// read cut off; cutting at the original offset never does.
func TestRedactLineCutsAtOriginalOffset(t *testing.T) {
	t.Parallel()
	a, b := strings.Repeat("a", 100), strings.Repeat("b", 200)
	limit := 2048
	line := strings.Repeat(a, 60) + b[:144]
	got := redactLine(line, []string{a, b}, limit)
	if strings.Contains(got, "b") || strings.Contains(got, "aa") {
		t.Fatalf("redacted line leaks a secret: %.80q...", got)
	}
	if want := strings.Repeat("***", 21); got != want {
		t.Fatalf("redacted line = %q, want %q", got, want)
	}
	if got := redactLine("x="+a+" y", []string{a}, limit); got != "x=*** y" {
		t.Fatalf("short line = %q", got)
	}
	if got := redactLine("x="+a, []string{a}, 3); got != "x=***" {
		t.Fatalf("secret starting before the cut = %q, want it masked whole", got)
	}
}

func TestRedactLineURLsAndTruncationBoundaries(t *testing.T) {
	t.Parallel()
	const (
		markerToken = "FICTIONAL_QUERY_TOKEN_98765"
		markerPass  = "FICTIONAL_USERINFO_PASS_43210"
	)

	t.Run("query fragment and userinfo redacted", func(t *testing.T) {
		line := "fetch failed: https://demo:" + markerPass + "@cdn.fiction.test/ch/1?token=" + markerToken + "#frag"
		got := redactLine(line, nil, maxLogLine)
		want := "fetch failed: https://cdn.fiction.test/ch/1"
		if got != want {
			t.Fatalf("redactLine = %q, want %q", got, want)
		}
		if strings.Contains(got, markerToken) || strings.Contains(got, markerPass) {
			t.Fatalf("redactLine leaked fictional marker: %q", got)
		}
	})

	t.Run("secret with URL delimiter still drops query and userinfo", func(t *testing.T) {
		line := "GET https://demo:" + markerPass + "@cdn.fiction.test/img?token=" + markerToken + " failed"
		got := redactLine(line, []string{"?token=", "demo:" + markerPass}, maxLogLine)
		want := "GET https://cdn.fiction.test/img failed"
		if got != want {
			t.Fatalf("redactLine = %q, want %q", got, want)
		}
	})

	t.Run("cut inside query string drops truncated query", func(t *testing.T) {
		line := "GET https://cdn.fiction.test/ch/1?token=" + markerToken + "&sig=fictional"
		limit := strings.Index(line, markerToken) + 10
		got := redactLine(line, nil, limit)
		want := "GET https://cdn.fiction.test/ch/1"
		if got != want {
			t.Fatalf("redactLine = %q, want %q", got, want)
		}
	})

	t.Run("cut before @ inside userinfo drops truncated userinfo", func(t *testing.T) {
		line := "fetch https://demo:" + markerPass + "@cdn.fiction.test/ch/1?token=" + markerToken
		limit := strings.Index(line, markerPass) + 12
		got := redactLine(line, nil, limit)
		want := "fetch https://"
		if got != want {
			t.Fatalf("redactLine = %q, want %q", got, want)
		}
		if strings.Contains(got, "demo") || strings.Contains(got, "FICTIONAL_") {
			t.Fatalf("redactLine leaked truncated userinfo: %q", got)
		}
	})

	t.Run("cut between two @ in userinfo drops all userinfo", func(t *testing.T) {
		line := "fetch https://demo:part1@part2@cdn.fiction.test/ch/1"
		limit := strings.Index(line, "part2") + 3
		got := redactLine(line, nil, limit)
		want := "fetch https://"
		if got != want {
			t.Fatalf("redactLine = %q, want %q", got, want)
		}
	})

	t.Run("cut after @ inside host keeps host and drops userinfo", func(t *testing.T) {
		line := "fetch https://demo:" + markerPass + "@cdn.fiction.test/ch/1"
		limit := strings.Index(line, "@cdn.fiction") + len("@cdn.fiction")
		got := redactLine(line, nil, limit)
		want := "fetch https://cdn.fiction"
		if got != want {
			t.Fatalf("redactLine = %q, want %q", got, want)
		}
	})

	t.Run("cut in path does not falsely strip host when query has @", func(t *testing.T) {
		line := "fetch https://cdn.fiction.test/chapter/1?mail=a@b.test"
		limit := strings.Index(line, "/chapter/") + len("/chap")
		got := redactLine(line, nil, limit)
		want := "fetch https://cdn.fiction.test/chap"
		if got != want {
			t.Fatalf("redactLine = %q, want %q", got, want)
		}
	})

	t.Run("long URL query does not pull truncated secret into kept prefix", func(t *testing.T) {
		secret := strings.Repeat("s", 200)
		line := "https://cdn.fiction.test/a?q=" + strings.Repeat("x", maxLogLine+500) + " " + secret[:100]
		got := redactLine(line, []string{secret}, maxLogLine)
		if strings.Contains(got, "sss") {
			t.Fatalf("redactLine pulled truncated secret past limit: %.80q...", got)
		}
		if got != "https://cdn.fiction.test/a" {
			t.Fatalf("redactLine = %q, want %q", got, "https://cdn.fiction.test/a")
		}
	})
}
