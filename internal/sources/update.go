package sources

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
)

// lockSource waits for src's turn to refresh a manga, so that however
// many refreshes overlap (library updates of several users and the
// scheduled one, a reader refreshing a manga, a migration), a site sees one
// at a time. Turns go in the order they were asked for, so a lone refresh
// waits for the manga in progress, not for a whole update.
func (m *Manager) lockSource(ctx context.Context, src model.SourceID) (unlock func(), ok bool) {
	m.updatingMu.Lock()
	lock, found := m.updating[src]
	if !found {
		lock = make(chan struct{}, 1)
		m.updating[src] = lock
	}
	m.updatingMu.Unlock()
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, true
	case <-ctx.Done():
		return nil, false
	}
}

// maxTimeouts is how many manga of a source may time out in a row before a
// library update leaves the source's others for the next update. A site that
// is down holds up each manga for as long as a request may take.
const maxTimeouts = 3

// UpdateFailure is a manga a library update could not refresh.
type UpdateFailure struct {
	Manga model.Manga
	Err   string
	// Skipped marks a manga that was not asked for, because its source
	// kept timing out.
	Skipped bool
}

// UpdateReport sums up a library update.
type UpdateReport struct {
	Refreshed   int
	NewChapters int
	// Unavailable counts manga whose source no installed plugin serves.
	Unavailable int
	Failed      []UpdateFailure
}

// UpdateManga refreshes the given manga from their sources. A manga that
// fails is reported and the rest go on, except that maxTimeouts timeouts in
// a row skip what is left of that source. Only cancelling ctx stops the
// whole update early, returning what was done so far with ctx's error.
func (m *Manager) UpdateManga(ctx context.Context, ids []model.MangaID, progress func(done, total int)) (UpdateReport, error) {
	var rep UpdateReport
	bySource := map[model.SourceID][]model.Manga{}
	var order []model.SourceID
	for _, id := range ids {
		mg, err := m.cfg.DB.Manga(ctx, id)
		if errors.Is(err, model.ErrNotFound) {
			continue
		}
		if err != nil {
			return rep, err
		}
		if _, ok := bySource[mg.SourceID]; !ok {
			order = append(order, mg.SourceID)
		}
		bySource[mg.SourceID] = append(bySource[mg.SourceID], mg)
	}
	total := 0
	for _, ms := range bySource {
		total += len(ms)
	}
	var mu sync.Mutex
	done := 0
	step := func(f func()) {
		mu.Lock()
		defer mu.Unlock()
		f()
		done++
		if progress != nil {
			progress(done, total)
		}
	}
	if progress != nil {
		progress(0, total)
	}

	// The parallelism is read once, so a change applies from the next
	// update on.
	sem := make(chan struct{}, m.updateSources.Load())
	var wg sync.WaitGroup
	for _, src := range order {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			// In a fixed order, a few manga that time out every time could
			// keep the ones behind them from ever being reached.
			ms := bySource[src]
			rand.Shuffle(len(ms), func(i, j int) { ms[i], ms[j] = ms[j], ms[i] })
			timeouts := 0
			for i, mg := range ms {
				if ctx.Err() != nil {
					return
				}
				if timeouts == maxTimeouts {
					m.log.Warn("source keeps timing out; skipping the rest of its library update", "source", src, "skipped", len(ms)-i)
					for _, mg := range ms[i:] {
						step(func() {
							rep.Failed = append(rep.Failed, UpdateFailure{Manga: mg, Skipped: true,
								Err: fmt.Sprintf("skipped: the source timed out %d times in a row", maxTimeouts)})
						})
					}
					return
				}
				res, err := m.Refresh(ctx, mg.ID)
				if errors.Is(err, plugin.ErrTimeout) {
					timeouts++
				} else {
					timeouts = 0
				}
				step(func() {
					switch {
					case err == nil:
						rep.Refreshed++
						rep.NewChapters += len(res.New)
					case ctx.Err() != nil:
					case errors.Is(err, model.ErrUnavailable):
						rep.Unavailable++
					default:
						rep.Failed = append(rep.Failed, UpdateFailure{Manga: mg, Err: err.Error()})
					}
				})
			}
		}()
	}
	wg.Wait()
	return rep, ctx.Err()
}
