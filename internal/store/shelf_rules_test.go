package store

import (
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

func TestShelfEvaluation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	f := shelfFacts{Started: true, Complete: true, Unread: 5, DownloadedUnread: 1, Downloaded: 2, LastRead: now.Add(-48 * time.Hour), Categories: []model.CategoryID{3}, Sources: []model.SourceID{4}, Genres: []string{"Drama"}, Tags: []string{"Blue"}, Authors: []string{"Writer"}}
	rules := []ShelfRule{
		{Field: "started", Op: "is"}, {Field: "later", Op: "isNot"}, {Field: "unread", Op: "gte", Number: 5},
		{Field: "downloadedUnread", Op: "eq", Number: 1}, {Field: "lastReadDays", Op: "lte", Number: 2},
		{Field: "author", Op: "is", Text: "writer"}, {Field: "genre", Op: "is", Text: "drama"}, {Field: "tag", Op: "is", Text: "Blue"},
		{Field: "category", Op: "is", Number: 3}, {Field: "source", Op: "is", Number: 4},
	}
	s := Shelf{Name: "Catch up", Match: "all", Rules: rules}
	if err := validateShelf(s); err != nil {
		t.Fatal(err)
	}
	if s.matches(&f, now) != shelfYes || s.BackgroundBlock() != "downloadDependent" {
		t.Fatal("unexpected download rule result")
	}
	f.Unread = 4
	if s.matches(&f, now) != shelfNo {
		t.Fatal("four unread met a five-chapter threshold")
	}
	f.Complete = false
	if s.matches(&f, now) != shelfUnknown {
		t.Fatal("incomplete data returned a definite count")
	}
	s.Match = "any"
	s.Rules = []ShelfRule{{Field: "estimatedMinutes", Op: "lte", Number: 30}, {Field: "started", Op: "is"}}
	if s.matches(&f, now) != shelfYes || s.BackgroundBlock() != "clientOnly" {
		t.Fatal("client-only branch permitted background use")
	}
	s.InvalidCategory = true
	if s.matches(&f, now) != shelfUnknown || s.BackgroundBlock() != "missingCategory" {
		t.Fatal("stale category allowed a match")
	}
	s.InvalidCategory = false
	for _, r := range []ShelfRule{{Field: "unsupported", Op: "is"}, {Field: "category", Op: "is"}, {Field: "unread", Op: "is"}, {Field: "tag", Op: "is", Text: " "}} {
		s.Rules = []ShelfRule{r}
		if validateShelf(s) == nil || s.BackgroundBlock() != "invalidRule" {
			t.Fatalf("unsafe rule %+v", r)
		}
	}
}
