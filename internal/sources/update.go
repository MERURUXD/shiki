package sources

import (
	"context"
	"errors"
	"sync"

	"github.com/MERURUXD/shiki/internal/model"
)

// lockSourceUpdate waits until no other library update is refreshing
// src's manga, so that however many updates overlap (a user's and the
// scheduled one, or two users'), a site sees one refresh at a time.
func (m *Manager) lockSourceUpdate(ctx context.Context, src model.SourceID) (unlock func(), ok bool) {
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

// UpdateFailure is a manga a library update could not refresh.
type UpdateFailure struct {
	Manga model.Manga
	Err   string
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
// fails is reported and the rest go on; only cancelling ctx stops the
// update early, returning what was done so far with ctx's error.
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
			// Taken before a slot, so waiting for another update does not
			// hold one.
			unlock, ok := m.lockSourceUpdate(ctx, src)
			if !ok {
				return
			}
			defer unlock()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			for _, mg := range bySource[src] {
				if ctx.Err() != nil {
					return
				}
				res, err := m.Refresh(ctx, mg.ID)
				step(func() {
					switch {
					case err == nil:
						rep.Refreshed++
						if !res.First { // as the updates feed counts
							rep.NewChapters += res.Added - res.Transferred
						}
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
