package plugin

import (
	"strings"
	"testing"
)

func TestCheckTextPage(t *testing.T) {
	t.Parallel()
	p := &Plugin{man: Manifest{ID: "test"}}

	if err := p.checkTextPage(&TextPage{Title: "章末吐槽：", Lines: []string{"好看"}}); err != nil {
		t.Fatalf("valid text page rejected: %v", err)
	}
	if err := p.checkTextPage(&TextPage{Lines: []string{"仅正文"}}); err != nil {
		t.Fatalf("body-only text page rejected: %v", err)
	}
	if err := p.checkTextPage(&TextPage{}); err == nil {
		t.Error("empty text page accepted")
	}
	if err := p.checkTextPage(&TextPage{Lines: []string{""}}); err == nil {
		t.Error("blank-line-only text page accepted")
	}
	tooMany := make([]string, maxTextPageLines+1)
	for i := range tooMany {
		tooMany[i] = "a"
	}
	if err := p.checkTextPage(&TextPage{Lines: tooMany}); err == nil {
		t.Error("text page exceeding line limit accepted")
	}
	if err := p.checkTextPage(&TextPage{Lines: []string{strings.Repeat("x", maxTextPageBytes+1)}}); err == nil {
		t.Error("text page exceeding byte limit accepted")
	}
	if err := p.checkTextPage(&TextPage{Title: strings.Repeat("x", maxTextPageBytes+1)}); err == nil {
		t.Error("title-only text page exceeding byte limit accepted")
	}
}
