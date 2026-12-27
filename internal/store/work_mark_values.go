package store

import (
	"cmp"
	"encoding/json"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/MERURUXD/shiki/internal/model"
)

// The record seeds from legacy metadata once. An empty value records an explicit clear.
type workMarkValues map[string]string

var workMarkFeatures = []string{"favorite", "later", "nsfw", "tags"}

const maxLegacyWorkMarkID = 1<<53 - 1 // JavaScript Number.MAX_SAFE_INTEGER.

// LegacyWorkMarkMangaID reports the manga ID referenced by a global legacy
// work mark meta key, using the same parsing rules as SetMeta and DeleteMeta.
func LegacyWorkMarkMangaID(k model.MetaKey) (model.MangaID, bool) {
	if k.Scope != model.MetaGlobal {
		return 0, false
	}
	_, id, ok := parseLegacyWorkMarkKey(k.Key)
	return id, ok
}

func legacyWorkMarkKey(feature string, id model.MangaID) string {
	switch feature {
	case "nsfw":
		return "sukimi.nsfw.m." + strconv.FormatInt(int64(id), 10)
	case "favorite", "later", "tags":
		return "sukimi." + feature + "." + strconv.FormatInt(int64(id), 10)
	default:
		return ""
	}
}

func parseLegacyWorkMarkKey(key string) (feature string, id model.MangaID, ok bool) {
	rest, ok := strings.CutPrefix(key, "sukimi.")
	if !ok {
		return "", 0, false
	}
	feature, raw, ok := strings.Cut(rest, ".")
	if !ok {
		return "", 0, false
	}
	switch feature {
	case "nsfw":
		raw, ok = strings.CutPrefix(raw, "m.")
		if !ok {
			return "", 0, false
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 || n > maxLegacyWorkMarkID || strconv.FormatInt(n, 10) != raw {
			return "", 0, false
		}
		return feature, model.MangaID(n), true
	case "favorite", "later", "tags":
		n, ok := legacyWorkMarkNumber(raw)
		if !ok || n <= 0 || n > maxLegacyWorkMarkID || n != math.Trunc(n) {
			return "", 0, false
		}
		return feature, model.MangaID(n), true
	default:
		return "", 0, false
	}
}

func legacyWorkMarkNumber(raw string) (float64, bool) {
	s := strings.TrimFunc(raw, legacyWorkMarkSpace)
	if s == "" {
		return 0, true
	}
	// Number accepts unsigned base-prefixed integers and rejects Go's separators and hex floats.
	if len(s) >= 2 && s[0] == '0' && strings.ContainsRune("bBoOxX", rune(s[1])) {
		var integer big.Int
		if strings.ContainsRune(s, '_') {
			return 0, false
		}
		if _, ok := integer.SetString(s, 0); !ok {
			return 0, false
		}
		n, _ := integer.Float64()
		return n, !math.IsInf(n, 0)
	}
	if strings.ContainsAny(s, "_xX") {
		return 0, false
	}
	n, err := strconv.ParseFloat(s, 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func legacyWorkMarkSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', '\u2028', '\u2029', '\ufeff':
		return true
	default:
		return unicode.Is(unicode.Zs, r)
	}
}

func validWorkMarkValue(feature, value string) bool {
	if value == "" {
		return slices.Contains(workMarkFeatures, feature)
	}
	switch feature {
	case "favorite", "later":
		at, ok := legacyWorkMarkNumber(value)
		return ok && at >= 0
	case "nsfw":
		return value == "0" || value == "1"
	case "tags":
		edit := decodeLegacyWorkMarkTags(value)
		if edit == nil {
			return false
		}
		for _, field := range []string{"add", "hide"} {
			if raw, exists := edit[field]; exists {
				tags, ok := raw.([]any)
				if !ok {
					return false
				}
				for _, tag := range tags {
					if _, ok := tag.(string); !ok {
						return false
					}
				}
			}
		}
		return true
	default:
		return false
	}
}

func fuseLegacyWorkMarks(mangaIDs []model.MangaID, meta map[string]string) workMarkValues {
	values := make(workMarkValues)
	if len(mangaIDs) == 0 || len(meta) == 0 {
		return values
	}
	members := make(map[model.MangaID]bool, len(mangaIDs))
	for _, id := range mangaIDs {
		members[id] = true
	}
	type entry struct {
		id                  model.MangaID
		feature, key, value string
		aliasRank           int
	}
	var entries []entry
	for key, value := range meta {
		feature, id, ok := parseLegacyWorkMarkKey(key)
		if !ok || !members[id] {
			continue
		}
		alias := 1
		if key == legacyWorkMarkKey(feature, id) {
			alias = 0
		}
		entries = append(entries, entry{id, feature, key, value, alias})
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(cmp.Compare(a.id, b.id), cmp.Compare(a.aliasRank, b.aliasRank), strings.Compare(a.key, b.key))
	})

	timestamps := map[string]float64{}
	allowed := 0
	var edits []string
	for _, e := range entries {
		switch e.feature {
		case "favorite", "later":
			at, valid := legacyWorkMarkNumber(e.value)
			previous, found := timestamps[e.feature]
			if valid && at >= 0 && (!found || at > previous) {
				timestamps[e.feature] = at
				values[e.feature] = strconv.FormatFloat(math.Floor(at), 'f', -1, 64)
			}
		case "nsfw":
			switch e.value {
			case "1":
				values["nsfw"] = "1"
			case "0":
				allowed++
			}
		case "tags":
			edits = append(edits, e.value)
		}
	}
	if allowed == len(members) {
		values["nsfw"] = "0"
	}
	if tags := mergeLegacyWorkTags(edits...); tags != "" {
		values["tags"] = tags
	}
	return values
}

func decodeLegacyWorkMarkTags(value string) map[string]any {
	var edit map[string]any
	if json.Unmarshal([]byte(value), &edit) != nil {
		return nil
	}
	return edit
}

func appendLegacyWorkMarkTags(dst []string, seen map[string]bool, raw any) []string {
	items, _ := raw.([]any)
	for _, item := range items {
		name, _ := item.(string)
		name = strings.Join(strings.FieldsFunc(name, legacyWorkMarkSpace), " ")
		const tagMax = 30 // The legacy clients limit tag names to 30 UTF-16 units.
		units := utf16.Encode([]rune(name))
		if len(units) > tagMax {
			units = units[:tagMax]
			if last := units[tagMax-1]; last >= 0xd800 && last <= 0xdbff {
				units = units[:tagMax-1]
			}
			name = string(utf16.Decode(units))
		}
		key := strings.ToLower(name)
		if name != "" && !seen[key] {
			seen[key] = true
			dst = append(dst, name)
		}
	}
	return dst
}

func mergeLegacyWorkTags(edits ...string) string {
	added, hidden := map[string]bool{}, map[string]bool{}
	tags := struct {
		Add  []string `json:"add"`
		Hide []string `json:"hide"`
	}{Add: []string{}, Hide: []string{}}
	for _, value := range edits {
		edit := decodeLegacyWorkMarkTags(value)
		tags.Add = appendLegacyWorkMarkTags(tags.Add, added, edit["add"])
		tags.Hide = appendLegacyWorkMarkTags(tags.Hide, hidden, edit["hide"])
	}
	tags.Hide = slices.DeleteFunc(tags.Hide, func(name string) bool {
		return added[strings.ToLower(name)]
	})
	if len(tags.Add) == 0 && len(tags.Hide) == 0 {
		return ""
	}
	raw, _ := json.Marshal(tags)
	return string(raw)
}

func mergeWorkMarkValues(target, source workMarkValues) {
	for _, feature := range workMarkFeatures {
		left, leftSet := target[feature]
		right, rightSet := source[feature]
		if feature == "nsfw" {
			switch {
			case left == "1" || right == "1":
				target[feature] = "1"
			case left == "0" && right == "0":
				target[feature] = "0"
			case leftSet || rightSet:
				// An allow from only one work must not override the other's inheritance.
				target[feature] = ""
			}
			continue
		}
		switch {
		case !rightSet:
		case !leftSet:
			target[feature] = right
		case left == "" || right == "":
			target[feature] = ""
		case feature == "tags":
			target[feature] = mergeLegacyWorkTags(left, right)
		default:
			leftAt, leftOK := legacyWorkMarkNumber(left)
			rightAt, rightOK := legacyWorkMarkNumber(right)
			if rightOK && (!leftOK || rightAt > leftAt) {
				target[feature] = right
			}
		}
	}
}
