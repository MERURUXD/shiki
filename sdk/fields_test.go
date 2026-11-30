package sdk

import (
	"context"
	"slices"
	"testing"
)

func TestFieldValues(t *testing.T) {
	for v, want := range map[string]TriState{"include": TriInclude, "exclude": TriExclude, "ignore": TriIgnore, "": TriIgnore, "x": TriIgnore} {
		if got := ParseTriState(v); got != want {
			t.Errorf("ParseTriState(%q) = %q", v, got)
		}
	}
	for _, s := range []Sort{{"a:b", true}, {"c", false}} {
		if got, ok := ParseSort(FormatSort(s.By, s.Ascending)); !ok || got != s {
			t.Errorf("sort %+v round trip = %+v, %v", s, got, ok)
		}
	}
	for _, v := range []string{"", "a", "a:up"} {
		if s, ok := ParseSort(v); ok {
			t.Errorf("ParseSort(%q) = %+v", v, s)
		}
	}
	if v := FormatMulti(); v != "[]" || ParseMulti(v) == nil || len(ParseMulti(v)) != 0 {
		t.Errorf("empty multi = %q", v)
	}
	if got := ParseMulti(FormatMulti("a", `"b"`)); !slices.Equal(got, []string{"a", `"b"`}) {
		t.Errorf("multi round trip = %q", got)
	}
	if ParseMulti("a") != nil {
		t.Error("not JSON read as a multi")
	}
}

func TestEnvDefaults(t *testing.T) {
	info := SourceInfo{Preferences: []Field{
		{Key: "langs", Type: FieldMulti, Options: []Option{{Value: "zh"}}},
		{Key: "on", Type: FieldToggle},
	}}
	e := NewEnv(context.Background(), info, nil, nil, nil)
	if got := e.PrefMulti("langs"); got == nil || len(got) != 0 || e.Pref("on") != "false" {
		t.Fatalf("defaults: %q %q", got, e.Pref("on"))
	}
}
