package plugin_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
)

// BenchmarkPoolGrowth runs four calls at once on a plugin that has one idle
// instance, so three start instances of their own, and reports how long
// the fastest and the slowest call took.
func BenchmarkPoolGrowth(b *testing.B) {
	ctx := context.Background()
	wasm := plugintest.Fiction(b, nil)
	q := plugin.SearchQuery{Query: "pref:mirror", Page: 1}
	var fastest, slowest time.Duration
	for b.Loop() {
		b.StopTimer()
		rt, err := plugin.NewRuntime(ctx, plugin.Config{CacheDir: plugintest.CacheDir(b), SharedCache: true, MaxInstances: 4})
		if err != nil {
			b.Fatal(err)
		}
		p, err := rt.Load(ctx, wasm)
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		var wg sync.WaitGroup
		var mu sync.Mutex
		lo, hi := time.Duration(1<<63-1), time.Duration(0)
		for range 4 {
			wg.Go(func() {
				t0 := time.Now()
				if _, err := p.Search(ctx, "fiction", nil, q); err != nil {
					b.Error(err)
				}
				d := time.Since(t0)
				mu.Lock()
				lo, hi = min(lo, d), max(hi, d)
				mu.Unlock()
			})
		}
		wg.Wait()
		b.StopTimer()
		rt.Close(ctx)
		b.StartTimer()
		fastest += lo
		slowest += hi
	}
	b.ReportMetric(float64(fastest.Nanoseconds())/float64(b.N), "fastest-ns/op")
	b.ReportMetric(float64(slowest.Nanoseconds())/float64(b.N), "slowest-ns/op")
}
