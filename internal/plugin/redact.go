package plugin

import (
	"regexp"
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
