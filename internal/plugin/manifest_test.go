package plugin

import (
	"bytes"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/netip"
	"strings"
	"testing"
)

func TestVersion(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "1", "1.0", "1.0.0.0", "1.a.0", "01.0.0", "-1.0.0", "v1.0.0"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	a, _ := ParseVersion("1.9.0")
	b, _ := ParseVersion("1.10.0")
	if a.Compare(b) != -1 || b.Compare(a) != 1 || a.Compare(a) != 0 || b.String() != "1.10.0" {
		t.Fatal("version ordering")
	}
}

func TestManifestValidate(t *testing.T) {
	t.Parallel()
	good := func() Manifest {
		return Manifest{ABI: 1, ID: "p", Version: "1.0.0", Sources: []SourceInfo{{Key: "s", Name: "S", Lang: "zh"}}}
	}
	for name, mut := range map[string]func(*Manifest){
		"abi":            func(m *Manifest) { m.ABI = 2 },
		"no sources":     func(m *Manifest) { m.Sources = nil },
		"dup key":        func(m *Manifest) { m.Sources = append(m.Sources, m.Sources[0]) },
		"no name":        func(m *Manifest) { m.Sources[0].Name = " " },
		"dup mihon":      func(m *Manifest) { m.Sources[0].MihonIDs = []int64{1, 1} },
		"rate":           func(m *Manifest) { m.Sources[0].RateLimit = 1000 },
		"rate negative":  func(m *Manifest) { m.Sources[0].RateLimit = -1 },
		"rate tiny":      func(m *Manifest) { m.Sources[0].RateLimit = 1e-10 },
		"rate tinier":    func(m *Manifest) { m.Sources[0].RateLimit = 1e-12 },
		"rate below min": func(m *Manifest) { m.Sources[0].RateLimit = 0.009 },
		"rate nan":       func(m *Manifest) { m.Sources[0].RateLimit = math.NaN() },
		"rate +inf":      func(m *Manifest) { m.Sources[0].RateLimit = math.Inf(1) },
		"rate -inf":      func(m *Manifest) { m.Sources[0].RateLimit = math.Inf(-1) },
		"secret filter":  func(m *Manifest) { m.Sources[0].Filters = []Field{{Key: "k", Type: FieldSecret}} },
		"empty select":   func(m *Manifest) { m.Sources[0].Filters = []Field{{Key: "k", Type: FieldSelect}} },
		"bad default": func(m *Manifest) {
			m.Sources[0].Preferences = []Field{{Key: "k", Type: FieldSelect, Default: "x", Options: []Option{{Value: "a"}}}}
		},
		"unknown type":  func(m *Manifest) { m.Sources[0].Preferences = []Field{{Key: "k", Type: "slider"}} },
		"tristate pref": func(m *Manifest) { m.Sources[0].Preferences = []Field{{Key: "k", Type: FieldTriState}} },
		"group pref":    func(m *Manifest) { m.Sources[0].Preferences = []Field{{Type: FieldGroup}} },
		"keyless value": func(m *Manifest) { m.Sources[0].Filters = []Field{{Type: FieldToggle}} },
		"dup in group": func(m *Manifest) {
			m.Sources[0].Filters = []Field{{Key: "k", Type: FieldText}, {Type: FieldGroup, Fields: []Field{{Key: "k", Type: FieldText}}}}
		},
		"deep groups": func(m *Manifest) {
			m.Sources[0].Filters = []Field{{Type: FieldGroup, Fields: []Field{{Type: FieldGroup, Fields: []Field{{Type: FieldGroup}}}}}}
		},
		"fields off group": func(m *Manifest) {
			m.Sources[0].Filters = []Field{{Key: "k", Type: FieldText, Fields: []Field{{Key: "j", Type: FieldText}}}}
		},
		"dup option": func(m *Manifest) {
			m.Sources[0].Filters = []Field{{Key: "k", Type: FieldMulti, Options: []Option{{Value: "a"}, {Value: "a"}}}}
		},
		"bad multi default": func(m *Manifest) {
			m.Sources[0].Filters = []Field{{Key: "k", Type: FieldMulti, Default: `["x"]`, Options: []Option{{Value: "a"}}}}
		},
		"bad sort default": func(m *Manifest) {
			m.Sources[0].Filters = []Field{{Key: "k", Type: FieldSort, Default: "a:up", Options: []Option{{Value: "a"}}}}
		},
		"header name":  func(m *Manifest) { m.Sources[0].ImageHeaders = map[string]string{"Bad Name": "x"} },
		"header value": func(m *Manifest) { m.Sources[0].ImageHeaders = map[string]string{"Referer": "a\r\nX-Evil: 1"} },
		"host header":  func(m *Manifest) { m.Sources[0].ImageHeaders = map[string]string{"host": "x"} },
		"svg icon":     func(m *Manifest) { m.Icon = []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`) },
		"long name":    func(m *Manifest) { m.Sources[0].Name = strings.Repeat("长", maxSourceName+1) },
		"many sources": func(m *Manifest) {
			for i := range maxSources {
				m.Sources = append(m.Sources, SourceInfo{Key: fmt.Sprintf("s%d", i), Name: "S", Lang: "zh"})
			}
		},
		"big icon": func(m *Manifest) { m.Icon = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, MaxIconSize)...) },
		"login without a secret to keep": func(m *Manifest) {
			m.Sources[0].Login = []Field{{Key: "user", Type: FieldText}}
		},
		"login select": func(m *Manifest) {
			m.Sources[0].Preferences = []Field{{Key: "token", Type: FieldSecret}}
			m.Sources[0].Login = []Field{{Key: "kind", Type: FieldSelect, Options: []Option{{Value: "a"}}}}
		},
		"login dup key": func(m *Manifest) {
			m.Sources[0].Preferences = []Field{{Key: "token", Type: FieldSecret}}
			m.Sources[0].Login = []Field{{Key: "user", Type: FieldText}, {Key: "user", Type: FieldSecret}}
		},
		"secret preference default": func(m *Manifest) {
			m.Sources[0].Preferences = []Field{{Key: "token", Type: FieldSecret, Default: "t"}}
		},
		"login secret default": func(m *Manifest) {
			m.Sources[0].Preferences = []Field{{Key: "token", Type: FieldSecret}}
			m.Sources[0].Login = []Field{{Key: "password", Type: FieldSecret, Default: "p"}}
		},
		"login text default too long": func(m *Manifest) {
			m.Sources[0].Preferences = []Field{{Key: "token", Type: FieldSecret}}
			m.Sources[0].Login = []Field{{Key: "user", Type: FieldText, Default: strings.Repeat("a", 4097)}}
		},
		"text preference default too long": func(m *Manifest) {
			m.Sources[0].Preferences = []Field{{Key: "name", Type: FieldText, Default: strings.Repeat("a", 4097)}}
		},
	} {
		m := good()
		mut(&m)
		if err := m.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	m := good()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, rate := range []float64{0, 0.01, 1, 100} {
		v := good()
		v.Sources[0].RateLimit = rate
		if err := v.Validate(); err != nil {
			t.Errorf("valid rate limit %v rejected: %v", rate, err)
		}
	}
	opts := []Option{{Value: "a:b"}, {Value: "c"}}
	m.Sources[0].Filters = []Field{
		{Type: FieldHeader, Name: "标题"}, {Type: FieldSeparator},
		{Key: "tri", Type: FieldTriState},
		{Key: "order", Type: FieldSort, Options: opts},
		{Type: FieldGroup, Name: "更多", Fields: []Field{
			{Key: "tags", Type: FieldMulti, Options: opts},
			{Type: FieldGroup, Fields: []Field{{Key: "on", Type: FieldToggle}}},
		}},
	}
	m.Sources[0].Preferences = []Field{{Key: "langs", Type: FieldMulti, Options: opts, Default: `["c"]`}, {Key: "token", Type: FieldSecret}}
	m.Sources[0].Login = []Field{{Key: "user", Type: FieldText}, {Key: "password", Type: FieldSecret}}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	fs := m.Sources[0].Filters
	if fs[2].Default != "ignore" || fs[3].Default != "" || fs[4].Fields[0].Default != "[]" || fs[4].Fields[1].Fields[0].Default != "false" {
		t.Fatalf("defaults not filled: %+v", fs)
	}
	got := WithDefaults(fs, map[string]string{"order": "a:b:asc"})
	want := map[string]string{"tri": "ignore", "order": "a:b:asc", "tags": "[]", "on": "false"}
	if !maps.Equal(got, want) {
		t.Fatalf("with defaults = %v, want %v", got, want)
	}
	if p := effectivePrefs(m.Sources[0], map[string]string{"langs": `["x"]`, "gone": "1"}); !maps.Equal(p, map[string]string{"langs": `["c"]`, "token": ""}) {
		t.Fatalf("prefs = %v", p)
	}
}

func TestFieldValues(t *testing.T) {
	t.Parallel()
	opts := []Option{{Value: "a:b"}, {Value: "c"}}
	for _, c := range []struct {
		f     Field
		ok    []string
		wrong []string
	}{
		{Field{Type: FieldTriState}, []string{"ignore", "include", "exclude"}, []string{"", "Include", "on"}},
		{Field{Type: FieldSort, Options: opts}, []string{"", "a:b:asc", "c:desc"}, []string{"c", "a:asc", "c:up", "x:asc"}},
		{Field{Type: FieldMulti, Options: opts}, []string{"[]", `["c"]`, `["c","a:b"]`}, []string{"", "null", `["c","c"]`, `["x"]`, `"c"`, "c"}},
		{Field{Type: FieldGroup}, nil, []string{""}},
	} {
		for _, v := range c.ok {
			if !c.f.ValidValue(v) {
				t.Errorf("%s %q refused", c.f.Type, v)
			}
		}
		for _, v := range c.wrong {
			if c.f.ValidValue(v) {
				t.Errorf("%s %q accepted", c.f.Type, v)
			}
		}
	}
}

func TestPublicAddr(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0",
		"224.0.0.1", "255.255.255.255", "::1", "::", "fe80::1", "fc00::1", "fd12::1", "::ffff:127.0.0.1",
		"::ffff:10.0.0.1", "64:ff9b::a00:1", "2002:c0a8:101::1", "198.18.0.1",
		"::7f00:1", "::a00:1", "::808:808", "::ffff:0:7f00:1",
	} {
		if PublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s judged public", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111", "::ffff:1.1.1.1", "64:ff9b::101:101"} {
		if !PublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s judged private", s)
		}
	}
}

func TestManifestContentRating(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		rating string
		legacy bool
		want   string
	}{
		{"", false, "safe"}, {"", true, "mixed"},
		{"safe", true, "safe"}, {"mixed", false, "mixed"}, {"adult", false, "adult"},
		{"future", true, "mixed"}, {"future", false, "safe"},
	} {
		m := Manifest{ABI: 1, ID: "p", Version: "1.0.0", Sources: []SourceInfo{{Key: "s", Name: "S", Lang: "zh", ContentRating: tc.rating, NSFW: tc.legacy}}}
		if err := m.Validate(); err != nil {
			t.Fatal(err)
		}
		if s := m.Sources[0]; s.ContentRating != tc.want || s.NSFW != (tc.want != "safe") {
			t.Errorf("rating %q legacy %t: got %q, nsfw %t", tc.rating, tc.legacy, s.ContentRating, s.NSFW)
		}
	}
}

func TestManifestLangNormalization(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"zh", "zh"},
		{"ZH", "zh"},
		{"zh-Hant", "zh-Hant"},
		{"zh-hant", "zh-Hant"},
		{"ZH-HANT", "zh-Hant"},
		{"zh-hant-tw", "zh-Hant-TW"},
		{"en-us", "en-US"},
		{"YUE", "yue"},
		{"cmn-hans-cn", "cmn-Hans-CN"},
		{"es-419", "es-419"},
		{"de-1996", "de-1996"},
		// 4-8 letter primary subtags.
		{"other", "other"},
		{"Multi", "multi"},
		{"abcdefgh", "abcdefgh"},
		// Extension singletons and private-use subtags.
		{"x-private", "x-private"},
		{"X-Private-1", "x-private-1"},
		{"en-x-foo", "en-x-foo"},
		{"en-x-TW", "en-x-tw"},
		{"en-x-a", "en-x-a"},
		{"en-u-ca-gregory", "en-u-ca-gregory"},
		{"EN-U-CA-GREGORY", "en-u-ca-gregory"},
	} {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		m := Manifest{ABI: 1, ID: "p", Version: "1.0.0", Sources: []SourceInfo{{Key: "s", Name: "S", Lang: tc.in}}}
		if err := m.validate(logger); err != nil {
			t.Errorf("lang %q rejected by validate: %v", tc.in, err)
			continue
		}
		if err := m.ValidateLangs(); err != nil {
			t.Errorf("lang %q rejected by ValidateLangs: %v", tc.in, err)
			continue
		}
		if got := m.Sources[0].Lang; got != tc.want {
			t.Errorf("lang %q normalized to %q, want %q", tc.in, got, tc.want)
		}
		if logBuf.Len() > 0 {
			t.Errorf("valid lang %q emitted unexpected log: %s", tc.in, logBuf.String())
		}
	}
}

func TestManifestLangValidationAndLegacyCompat(t *testing.T) {
	t.Parallel()
	badLangs := []struct {
		name string
		lang string
	}{
		{"empty", ""},
		{"space", " "},
		{"dash", "-"},
		{"dashes", "---"},
		{"leading dash", "-zh"},
		{"trailing dash", "zh-"},
		{"double dash", "zh--Hant"},
		{"digits", "12345"},
		{"short primary", "a"},
		{"bare x", "x"},
		{"x trailing dash", "x-"},
		{"primary too long", "abcdefghi"},
		{"underscore", "zh_Hant"},
		{"trailing singleton", "zh-a"},
		{"trailing x", "en-x"},
		{"trailing ext", "en-u"},
		{"empty ext before x", "en-u-x-foo"},
		{"dup singleton", "en-u-ca-u-tz"},
		{"long subtag", "zh-123456789"},
		{"over 16 bytes", "zh-Hant-TW-123456"},
		{"non-ascii", "中文"},
	}
	for _, tc := range badLangs {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		m := Manifest{ABI: 1, ID: "p", Version: "1.0.0", Sources: []SourceInfo{{Key: "s", Name: "S", Lang: tc.lang}}}
		// validate preserves non-standard Lang with a warning so already-installed plugins still load.
		if err := m.validate(logger); err != nil {
			t.Errorf("%s (%q): validate failed (%v); want warn and keep", tc.name, tc.lang, err)
		}
		if m.Sources[0].Lang != tc.lang {
			t.Errorf("%s (%q): validate changed Lang to %q; want original kept", tc.name, tc.lang, m.Sources[0].Lang)
		}
		if !strings.Contains(logBuf.String(), "keeping non-standard language") {
			t.Errorf("%s (%q): validate did not log warning, got: %s", tc.name, tc.lang, logBuf.String())
		}
		// ValidateLangs strictly rejects invalid Lang for install/update.
		if err := m.ValidateLangs(); err == nil {
			t.Errorf("%s (%q): ValidateLangs accepted; want error", tc.name, tc.lang)
		}
	}

	// NormalizeLangs canonicalizes valid stored tags and keeps invalid ones untouched.
	stored := Manifest{Sources: []SourceInfo{
		{Key: "a", Lang: "ZH-HANT"},
		{Key: "b", Lang: ""},
		{Key: "c", Lang: "---"},
	}}
	stored.NormalizeLangs()
	if stored.Sources[0].Lang != "zh-Hant" || stored.Sources[1].Lang != "" || stored.Sources[2].Lang != "---" {
		t.Fatalf("NormalizeLangs = %+v", stored.Sources)
	}
}
