package sdk

import (
	"encoding/json"
	"strings"
)

// TriState is the value of a FieldTriState filter.
type TriState string

const (
	TriIgnore  TriState = "ignore"
	TriInclude TriState = "include"
	TriExclude TriState = "exclude"
)

// ParseTriState reads a FieldTriState value; anything else is TriIgnore.
func ParseTriState(v string) TriState {
	switch t := TriState(v); t {
	case TriInclude, TriExclude:
		return t
	}
	return TriIgnore
}

// Sort is the value of a FieldSort filter: an option value and a direction.
type Sort struct {
	By        string
	Ascending bool
}

// FormatSort writes a FieldSort value, for a Default.
func FormatSort(by string, ascending bool) string {
	if ascending {
		return by + ":asc"
	}
	return by + ":desc"
}

// ParseSort reads a FieldSort value. It reports false for "", the site's
// own order.
func ParseSort(v string) (Sort, bool) {
	i := strings.LastIndexByte(v, ':')
	if i < 0 {
		return Sort{}, false
	}
	switch v[i+1:] {
	case "asc":
		return Sort{By: v[:i], Ascending: true}, true
	case "desc":
		return Sort{By: v[:i]}, true
	}
	return Sort{}, false
}

// FormatMulti writes a FieldMulti value, for a Default.
func FormatMulti(values ...string) string {
	if values == nil {
		values = []string{}
	}
	b, _ := json.Marshal(values)
	return string(b)
}

// ParseMulti reads a FieldMulti value; nil if it is not one.
func ParseMulti(v string) []string {
	var out []string
	if json.Unmarshal([]byte(v), &out) != nil {
		return nil
	}
	return out
}

// Filter returns a filter value of the query. Shiki sends every filter,
// with the default for those the user left alone.
func (q SearchQuery) Filter(key string) string { return q.Filters[key] }
