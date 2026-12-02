package shikitest_test

import (
	"context"
	"testing"

	"github.com/MERURUXD/shiki/shikitest"
)

func TestStartSetsUpAdminAndImports(t *testing.T) {
	s := shikitest.Start(t)
	if s.InstanceID == "" {
		t.Fatal("no instance id")
	}
	reader := s.AddUser("reader", "reader-pass")
	c := s.Login("reader", "reader-pass")
	me, err := c.Me(context.Background())
	if err != nil || me.ID != reader {
		t.Fatalf("me = %+v, %v", me, err)
	}
	r := s.Import(c, shikitest.Backup{
		Sources: []shikitest.Source{{Name: "虚构源", SourceID: 42}},
		Manga: []shikitest.Manga{{Source: 42, URL: "/comic/1", Title: "甲", Favorite: true,
			Chapters: []shikitest.Chapter{{URL: "/comic/1/1", Name: "第 1 话", ChapterNumber: 1}}}},
	})
	lib, err := c.Library(context.Background())
	if err != nil || len(lib.Entries) != 1 {
		t.Fatalf("library = %+v, %v (import %+v)", lib, err, r)
	}
}
