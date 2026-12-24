package plugin

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// wordInText finds the words of a message. Double quotes and angle
// brackets end one, as Go and most sites quote URLs with them; an
// apostrophe may be part of a URL.
var wordInText = regexp.MustCompile(`[^\s"<>` + "`" + `]+`)

// redactURLs drops the query, fragment and user info of every URL in a
// message, where sites put tokens, signatures and accounts. Plugin messages
// reach clients, failed downloads and update results; the rest of the text
// stays as the site or plugin wrote it.
//
// It does not try to tell URLs from other text, which has too many forms
// to recognise (relative, opaque, inside markup): every word loses
// everything from its first "?" or "#", punctuation too, and the user info
// after "//". Only a "?" that is a word's last character is taken for the
// sentence's and stays.
func redactURLs(msg string) string {
	return wordInText.ReplaceAllStringFunc(msg, func(word string) string {
		if i := strings.IndexAny(word, "?#"); i >= 0 && i < len(word)-1 {
			return redactURL(word)
		}
		trimmed := strings.TrimRight(word, ".,;:!?)'")
		return redactURL(trimmed) + word[len(trimmed):]
	})
}

// redactURL drops the query, fragment and user info of a URL, or of URLs
// written back to back: everything from the first "?" or "#", and the user
// info after every "//".
func redactURL(s string) string {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	var out strings.Builder
	for {
		i := strings.Index(s, "//")
		if i < 0 {
			out.WriteString(s)
			return out.String()
		}
		out.WriteString(s[:i+2])
		s = s[i+2:]
		authority := s
		if j := strings.IndexByte(s, '/'); j >= 0 {
			authority = s[:j]
		}
		if j := strings.LastIndexByte(authority, '@'); j >= 0 {
			s = s[j+1:]
		}
	}
}

// secrets lists the secret values a call hands the plugin: stored secret
// preferences and the secret fields of a login form. A plugin or its site
// may echo them back in an error, which must not carry them on.
func (c call) secrets(s SourceInfo) []string {
	var out []string
	add := func(fields []Field, values map[string]string) {
		for _, f := range ValueFields(fields) {
			if v := values[f.Key]; f.Type == FieldSecret && v != "" {
				out = append(out, v)
			}
		}
	}
	add(s.Preferences, c.Prefs)
	add(s.Login, c.Form)
	return out
}

// redactSecrets masks every occurrence of the given values in msg, longest
// first so a secret containing another is masked whole. It runs before
// redactURLs and keeps the URL delimiters a secret holds, so a secret such
// as "?token=" cannot hide the query that follows it from redactURLs.
func redactSecrets(msg string, secrets []string) string {
	secrets = slices.SortedFunc(slices.Values(secrets), func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, v := range secrets {
		mask := urlText.ReplaceAllString(v, "***")
		if mask == v {
			mask = "***"
		}
		msg = strings.ReplaceAll(msg, v, mask)
	}
	return msg
}

// urlText is what redactURLs does not cut at.
var urlText = regexp.MustCompile(`[^?#/@]+`)

// redactLine keeps the first limit bytes of line with every secret that
// starts among them masked whole, then drops URL queries, fragments and
// user info. It cuts at the original offset: cutting after masking or URL
// redaction would shorten the text and pull the start of a secret cut off
// at the end of line into what is kept. If the cut lands inside URL user
// info before "@", the truncated user info is still dropped.
func redactLine(line string, secrets []string, limit int) string {
	secrets = slices.SortedFunc(slices.Values(secrets), func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	var out strings.Builder
	i := 0
	for i < len(line) && i < limit {
		matched := false
		for _, v := range secrets {
			if v != "" && strings.HasPrefix(line[i:], v) {
				out.WriteString(redactSecrets(v, []string{v}))
				i += len(v)
				matched = true
				break
			}
		}
		if !matched {
			out.WriteByte(line[i])
			i++
		}
	}
	s := out.String()
	if i < len(line) && truncatedUserinfo(s, line[i:]) {
		s += "@"
	}
	return redactURLs(s)
}

// truncatedUserinfo reports whether prefix ends inside a URL authority
// (after "//" and before any "/", "?", "#", or word boundary) whose "@"
// falls in the cut-off suffix rest before that authority ends.
func truncatedUserinfo(prefix, rest string) bool {
	const wordEnd = " \t\n\f\r\"<>`"
	const authEnd = wordEnd + "/?#"
	if k := strings.IndexAny(rest, authEnd); k >= 0 {
		rest = rest[:k]
	}
	if !strings.ContainsRune(rest, '@') {
		return false
	}
	word := prefix
	if k := strings.LastIndexAny(word, wordEnd); k >= 0 {
		word = word[k+1:]
	}
	if strings.ContainsAny(word, "?#") {
		return false
	}
	j := strings.LastIndex(word, "//")
	if j < 0 {
		return false
	}
	return !strings.ContainsRune(word[j+2:], '/')
}
