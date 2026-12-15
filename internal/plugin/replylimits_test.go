package plugin

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// replyOf wraps a result in the reply envelope the guest returns.
func replyOf(result string) []byte { return []byte(`{"result":` + result + `}`) }

func jsonList(n int, elem func(i int) string) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(elem(i))
	}
	b.WriteByte(']')
	return b.String()
}

func chapterJSON(i int) string { return fmt.Sprintf(`{"url":"/c/%d","name":"第%d话"}`, i, i) }
func mangaJSON(i int) string   { return fmt.Sprintf(`{"url":"/m/%d","title":"甲%d"}`, i, i) }
func pageJSON(i int) string    { return fmt.Sprintf(`{"url":"https://img.test/%d.jpg"}`, i) }

func TestReplyLimits(t *testing.T) {
	p := &Plugin{man: Manifest{ID: "test"}}
	long := strings.Repeat("x", maxReplyString)
	// Escapes count as the bytes they decode to: é is two.
	escaped := strings.Repeat(`é`, maxReplyString/2)
	cases := []struct {
		name, method, result string
		ok                   bool
	}{
		{"chapters at limit", "chapters", jsonList(maxReplyChapters, chapterJSON), true},
		{"chapters over limit", "chapters", jsonList(maxReplyChapters+1, chapterJSON), false},
		{"manga at limit", "popular", `{"hasNext":true,"manga":` + jsonList(maxReplyManga, mangaJSON) + `}`, true},
		{"manga over limit", "search", `{"hasNext":true,"manga":` + jsonList(maxReplyManga+1, mangaJSON) + `}`, false},
		{"pages at limit", "pages", jsonList(maxReplyPages, pageJSON), true},
		{"pages over limit", "pages", jsonList(maxReplyPages+1, pageJSON), false},
		{"string at limit", "details", `{"url":"/m/1","title":"甲","description":"` + long + `"}`, true},
		{"string over limit", "details", `{"url":"/m/1","title":"甲","description":"` + long + `x"}`, false},
		{"escaped string at limit", "chapters", `[{"url":"/c/1","name":"` + escaped + `"}]`, true},
		{"escaped string over limit", "chapters", `[{"url":"/c/1","name":"` + escaped + `\n"}]`, false},
		{"long key", "pages", `[{"url":"https://img.test/1.jpg","headers":{"` + long + `x":"v"}}]`, false},
		{"genres over limit", "details", `{"url":"/m/1","title":"甲","genres":` + jsonList(maxReplyEntries+1, func(int) string { return `"g"` }) + `}`, false},
		{"text lines over limit", "pages", `[{"text":{"lines":` + jsonList(maxReplyEntries+1, func(int) string { return `""` }) + `}}]`, false},
		{"null chapters", "chapters", `null`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out any
			switch c.method {
			case "chapters":
				out = new([]Chapter)
			case "pages":
				out = new([]Page)
			case "details":
				out = new(Manga)
			default:
				out = new(MangaPage)
			}
			err := p.decodeReply(c.method, replyOf(c.result), nil, out)
			if c.ok {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				return
			}
			var pe *Error
			if !errors.As(err, &pe) || pe.Code != "failed" || !strings.Contains(pe.Message, "invalid result") {
				t.Fatalf("err = %v, want an invalid result error", err)
			}
		})
	}
}

func TestReplyLimitMessage(t *testing.T) {
	p := &Plugin{man: Manifest{ID: "test"}}
	err := p.decodeReply("chapters", replyOf(jsonList(maxReplyChapters+1, chapterJSON)), nil, new([]Chapter))
	if want := fmt.Sprintf("more than %d chapters", maxReplyChapters); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want it to say %q", err, want)
	}
}
