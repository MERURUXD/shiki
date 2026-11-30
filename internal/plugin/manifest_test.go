package plugin

import (
	"net/netip"
	"testing"
)

func TestVersion(t *testing.T) {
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
	good := func() Manifest {
		return Manifest{ABI: 1, ID: "p", Version: "1.0.0", Sources: []SourceInfo{{Key: "s", Name: "S", Lang: "zh"}}}
	}
	for name, mut := range map[string]func(*Manifest){
		"abi":           func(m *Manifest) { m.ABI = 2 },
		"no sources":    func(m *Manifest) { m.Sources = nil },
		"dup key":       func(m *Manifest) { m.Sources = append(m.Sources, m.Sources[0]) },
		"no name":       func(m *Manifest) { m.Sources[0].Name = " " },
		"dup mihon":     func(m *Manifest) { m.Sources[0].MihonIDs = []int64{1, 1} },
		"rate":          func(m *Manifest) { m.Sources[0].RateLimit = 1000 },
		"secret filter": func(m *Manifest) { m.Sources[0].Filters = []Field{{Key: "k", Type: FieldSecret}} },
		"empty select":  func(m *Manifest) { m.Sources[0].Filters = []Field{{Key: "k", Type: FieldSelect}} },
		"bad default": func(m *Manifest) {
			m.Sources[0].Preferences = []Field{{Key: "k", Type: FieldSelect, Default: "x", Options: []Option{{Value: "a"}}}}
		},
		"unknown type": func(m *Manifest) { m.Sources[0].Preferences = []Field{{Key: "k", Type: "slider"}} },
		"header name":  func(m *Manifest) { m.Sources[0].ImageHeaders = map[string]string{"Bad Name": "x"} },
		"header value": func(m *Manifest) { m.Sources[0].ImageHeaders = map[string]string{"Referer": "a\r\nX-Evil: 1"} },
		"host header":  func(m *Manifest) { m.Sources[0].ImageHeaders = map[string]string{"host": "x"} },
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
}

func TestPublicAddr(t *testing.T) {
	for _, s := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0",
		"224.0.0.1", "255.255.255.255", "::1", "::", "fe80::1", "fc00::1", "fd12::1", "::ffff:127.0.0.1",
		"::ffff:10.0.0.1", "64:ff9b::a00:1", "2002:c0a8:101::1", "198.18.0.1",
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
