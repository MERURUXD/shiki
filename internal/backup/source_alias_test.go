package backup

import (
	"bytes"
	"testing"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
)

func zeroSourceWireRoundTrip(t *testing.T, b *mihon.Backup) *mihon.Backup {
	t.Helper()
	var wire bytes.Buffer
	if err := mihon.Encode(&wire, b); err != nil {
		t.Fatal(err)
	}
	decoded, err := mihon.Decode(&wire, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestMihonZeroSourceRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	b := &mihon.Backup{
		Sources: []mihon.Source{{SourceID: 0, Name: "Offline library"}},
		Manga: []mihon.Manga{{
			Source: 0, URL: "offline-title", Title: "Offline title", Favorite: true,
			Chapters: []mihon.Chapter{{URL: "chapter1", Name: "Chapter 1", Read: true, Bookmark: true, LastPageRead: 7}},
			History:  []mihon.History{{URL: "chapter1", LastRead: 1700000000000, ReadDuration: 60000}},
		}},
	}
	rep := e.mustImport(t, e.alice, zeroSourceWireRoundTrip(t, b))
	if rep.Manga != 1 || rep.Chapters != 1 {
		t.Fatalf("imported manga=%d chapters=%d, want one each", rep.Manga, rep.Chapters)
	}
	out := zeroSourceWireRoundTrip(t, e.mustExport(t, e.alice))
	if len(out.Sources) != 1 || out.Sources[0].SourceID != 0 || out.Sources[0].Name != "Offline library" {
		t.Fatalf("sources = %+v, want Offline library with ID 0", out.Sources)
	}
	m := byKey(out)[[2]any{int64(0), "offline-title"}]
	c := chapter(m, "chapter1")
	if !m.Favorite || !c.Read || !c.Bookmark || c.LastPageRead != 7 {
		t.Fatalf("exported favorite=%v, chapter=%+v", m.Favorite, c)
	}
	if len(m.History) != 1 || m.History[0].URL != "chapter1" || m.History[0].LastRead != 1700000000000 || m.History[0].ReadDuration != 60000 {
		t.Fatalf("history = %+v, want the imported reading record", m.History)
	}
}
