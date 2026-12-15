package sources_test

import (
	"io"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

const benchPages, benchSize = 40, 1 << 20

// benchEnv is newImageEnv with a chapter of benchPages pages of benchSize
// bytes, served with their length as image hosts do.
func benchEnv(b *testing.B, cache bool) *imageEnv {
	e := newImageEnv(b, benchPages, cache)
	e.site.pageSize = benchSize
	if cache {
		e.cache.SetMax(1 << 30)
	}
	return e
}

// downloadNow downloads the chapter and waits until it is done.
func (e *imageEnv) downloadNow(b *testing.B) {
	if _, err := e.m.EnqueueDownloads(e.ctx, []model.ChapterID{e.chapter}); err != nil {
		b.Fatal(err)
	}
	for {
		d, err := e.db.Download(e.ctx, e.chapter)
		if err == nil && d.State == store.DownloadDone {
			return
		}
		if err == nil && d.State == store.DownloadFailed {
			b.Fatal(d.Error)
		}
		time.Sleep(time.Millisecond)
	}
}

func BenchmarkDownloadChapter(b *testing.B) {
	benchmarkDownloadChapter(b, 0)
}

// BenchmarkDownloadChapterLatency serves each page after a delay, as a
// remote image host would.
func BenchmarkDownloadChapterLatency(b *testing.B) {
	benchmarkDownloadChapter(b, 20*time.Millisecond)
}

func benchmarkDownloadChapter(b *testing.B, latency time.Duration) {
	e := benchEnv(b, false)
	if latency > 0 {
		e.site.latency = func(string) time.Duration { return latency }
	}
	b.SetBytes(benchPages * benchSize)
	for b.Loop() {
		e.downloadNow(b)
		b.StopTimer()
		if err := e.m.RemoveDownloads(e.ctx, []model.ChapterID{e.chapter}, true); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// readPages reads the chapter's pages in turn, as the reader would.
func readPages(b *testing.B, e *imageEnv) {
	b.SetBytes(benchSize)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		im, err := e.m.PageImage(e.ctx, e.chapter, i%benchPages)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, im.Body); err != nil {
			b.Fatal(err)
		}
		im.Close()
		i++
	}
}

func BenchmarkDownloadedPage(b *testing.B) {
	e := benchEnv(b, false)
	e.downloadNow(b)
	readPages(b, e)
}

func BenchmarkCachedPage(b *testing.B) {
	e := benchEnv(b, true)
	for i := range benchPages {
		im, err := e.m.PageImage(e.ctx, e.chapter, i)
		if err != nil {
			b.Fatal(err)
		}
		im.Close()
	}
	time.Sleep(100 * time.Millisecond) // let prefetches settle
	readPages(b, e)
}
