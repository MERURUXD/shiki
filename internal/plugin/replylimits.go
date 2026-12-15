package plugin

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Limits on the result of one source call. maxGuestReply bounds a reply's
// bytes, but within it a reply could hold millions of small entries that
// take many times that once decoded. checkReply refuses a result past any
// of these before it is decoded; nothing is cut short.
const (
	// maxReplyManga bounds the manga of one popular, latest or search page.
	maxReplyManga = 1000
	// maxReplyChapters bounds the chapters of one manga.
	maxReplyChapters = 20000
	// maxReplyPages bounds the pages of one chapter.
	maxReplyPages = 10000
	// maxReplyEntries bounds every other list or object in a result, such
	// as a manga's genres, a page's headers or a text page's lines.
	maxReplyEntries = 1000
	// maxReplyString bounds the decoded bytes of any one string, keys
	// included.
	maxReplyString = 64 << 10
)

// replyList is the list a method's result holds: the result itself when
// it is an array, else its "manga" member.
type replyList struct {
	limit int
	what  string
}

// replyLists are the methods whose results checkReply bounds.
var replyLists = map[string]replyList{
	"popular":  {maxReplyManga, "manga"},
	"latest":   {maxReplyManga, "manga"},
	"search":   {maxReplyManga, "manga"},
	"details":  {},
	"chapters": {maxReplyChapters, "chapters"},
	"pages":    {maxReplyPages, "pages"},
}

// checkReply walks b, a result already known to be valid JSON, and reports
// the first limit it passes. It allocates only for nesting.
func checkReply(b []byte, list replyList) error {
	type frame struct {
		obj, want bool
		n, limit  int
		what      string
	}
	var st []frame
	var key []byte // the last key read
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch c {
		case ' ', '\t', '\n', '\r', ':':
			continue
		case ',':
			st[len(st)-1].want = true
			continue
		case ']', '}':
			st = st[:len(st)-1]
			continue
		}
		// c starts a value, or a key in an object.
		isKey := false
		if len(st) > 0 {
			if f := &st[len(st)-1]; f.want {
				f.want = false
				if f.n++; f.n > f.limit {
					if f.what == "" {
						return fmt.Errorf("a list or object has more than %d entries", f.limit)
					}
					return fmt.Errorf("more than %d %s", f.limit, f.what)
				}
				isKey = f.obj
			}
		}
		switch c {
		case '[', '{':
			f := frame{obj: c == '{', want: true, limit: maxReplyEntries}
			if c == '[' && list.limit > 0 && (len(st) == 0 || len(st) == 1 && st[0].obj && strings.EqualFold(string(key), "manga")) {
				f.limit, f.what = list.limit, list.what
			}
			st = append(st, f)
		case '"':
			end, n := scanString(b, i)
			if n > maxReplyString {
				return fmt.Errorf("a string is longer than %d bytes", maxReplyString)
			}
			if isKey {
				key = b[i+1 : end]
			}
			i = end
		default: // number, true, false or null
			for i+1 < len(b) && !isDelim(b[i+1]) {
				i++
			}
		}
	}
	return nil
}

func isDelim(c byte) bool {
	switch c {
	case ',', ']', '}', ' ', '\t', '\n', '\r':
		return true
	}
	return false
}

// scanString returns the index of the closing quote of the string that
// opens at b[i] and the bytes it decodes to. A surrogate pair counts as
// six, two more than it decodes to.
func scanString(b []byte, i int) (end, n int) {
	for j := i + 1; j < len(b); {
		switch b[j] {
		case '"':
			return j, n
		case '\\':
			if b[j+1] == 'u' {
				var r rune
				for _, h := range b[j+2 : j+6] {
					r = r<<4 | rune(unhex(h))
				}
				if r >= 0xD800 && r < 0xE000 {
					n += 3
				} else {
					n += utf8.RuneLen(r)
				}
				j += 6
			} else {
				n++
				j += 2
			}
		default:
			n++
			j++
		}
	}
	return len(b), n
}

func unhex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	}
	return c - '0'
}
