package store

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/workch"
)

type Forecast struct {
	Work        model.WorkID
	Primary     model.MangaID
	History     []Release
	Predictions []Prediction
}

type Release struct {
	Source  model.SourceID
	Manga   model.MangaID
	Chapter model.ChapterID
	At      time.Time
}

// Prediction has a window only when Reason is empty. Samples counts intervals.
// OverdueSince preserves the expired window end for scheduler backoff.
type Prediction struct {
	Source       model.SourceID
	Manga        model.MangaID
	Start, End   time.Time
	OverdueSince time.Time
	Reason       string
	Samples      int
}

// Forecasts selects library cards by default. Detail selectors resolve even
// uncollected members, but only through the caller's own work membership.
func (db *DB) Forecasts(ctx context.Context, uid model.UserID, work model.WorkID, manga model.MangaID, at time.Time) ([]Forecast, error) {
	if work < 0 || manga < 0 || work != 0 && manga != 0 {
		return nil, model.ErrInvalid
	}
	members, args := shelfMembers, []any{uid}
	if work != 0 {
		members = `WITH members AS (
			SELECT work_id, manga_id AS mid, is_primary AS preferred
			FROM work_member WHERE user_id = ?1 AND work_id = ?2
		) `
		args = append(args, work)
	} else if manga != 0 {
		members = `WITH target AS (
			SELECT work_id FROM work_member WHERE user_id = ?1 AND manga_id = ?2
		), members AS (
			SELECT work_id, manga_id AS mid, is_primary AS preferred
			FROM work_member WHERE user_id = ?1 AND work_id = (SELECT work_id FROM target)
			UNION ALL SELECT 0, ?2, 1 WHERE NOT EXISTS (SELECT 1 FROM target)
		) `
		args = append(args, manga)
	}
	rows, err := db.r.QueryContext(ctx, members+`
		SELECT b.work_id, b.mid, b.preferred, m.source_id, m.title, m.status,
			coalesce(c.id, 0), coalesce(c.name, ''), coalesce(c.scanlator, ''),
			c.uploaded_at, coalesce(c.fetched_at, 0)
		FROM members b JOIN manga m ON m.id = b.mid
		LEFT JOIN chapter c ON c.manga_id = b.mid AND c.missing_since IS NULL
		ORDER BY b.work_id, b.mid, c.source_order DESC, c.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Forecast
	var card forecastCard
	var last model.MangaID
	for rows.Next() {
		var w model.WorkID
		var mid model.MangaID
		var preferred bool
		var source model.SourceID
		var title string
		var status model.MangaStatus
		var ch workch.Chapter
		var uploaded sql.NullInt64
		var fetched int64
		if err := rows.Scan(&w, &mid, &preferred, &source, &title, &status, &ch.ID, &ch.Name, &ch.Scanlator, &uploaded, &fetched); err != nil {
			return nil, err
		}
		if mid != last {
			if last != 0 && (w == 0 || w != card.Work) {
				out = append(out, card.finish(at))
				card = forecastCard{}
			}
			last = mid
			card.Work = w
			if preferred {
				card.Primary = mid
			}
			card.sources = append(card.sources, workch.Source{Manga: int(mid), Title: title})
			card.Predictions = append(card.Predictions, Prediction{Source: source, Manga: mid, Reason: forecastStatus(status)})
			if card.releases == nil {
				card.releases = make(map[int]Release)
			}
		}
		if ch.ID == 0 {
			continue
		}
		s := &card.sources[len(card.sources)-1]
		s.Chapters = append(s.Chapters, ch)
		r := Release{Source: source, Manga: mid, Chapter: model.ChapterID(ch.ID)}
		// First discovery is an upper bound when a source redates a reupload.
		// An undated catalog import alone gives no publication date.
		if uploaded.Valid {
			if fetched > 0 {
				uploaded.Int64 = min(uploaded.Int64, fetched)
			}
			r.At = fromMillis(uploaded.Int64)
			if r.At.After(at) {
				r.At = time.Time{}
			}
		}
		card.releases[ch.ID] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if last != 0 {
		out = append(out, card.finish(at))
	} else if work != 0 || manga != 0 {
		return nil, model.ErrNotFound
	}
	return out, nil
}

func forecastStatus(status model.MangaStatus) string {
	switch status {
	case model.StatusCompleted, model.StatusPublishingFinished:
		return "completed"
	case model.StatusCancelled:
		return "cancelled"
	case model.StatusOnHiatus:
		return "hiatus"
	}
	return ""
}

// Only the current card retains chapter names and matching state.
type forecastCard struct {
	Forecast
	sources  []workch.Source
	releases map[int]Release
}

func (c *forecastCard) finish(at time.Time) Forecast {
	u := workch.Unify(int(c.Primary), c.sources, nil)
	conflict := len(u.Sequences) > 1
	const maxIntervals = 8
	var latest int
	tips := map[model.MangaID]int{}
	dates := map[model.MangaID][]time.Time{}
	row := map[model.MangaID]Release{}
	if len(u.Sequences) == 1 {
		seq := u.Sequences[0]
		for i, e := range slices.Backward(seq.Entries) {
			if e.Conflict != 0 || e.Match == workch.Ambiguous {
				conflict = true
				continue
			}
			if e.Key.Kind != workch.Regular && e.Key.Kind != workch.Volume {
				continue
			}
			latest = max(latest, i+1)
			var first Release
			clear(row)
			for _, v := range e.Versions {
				r := c.releases[v.Chapter]
				prev, ok := row[r.Manga]
				if !ok || !r.At.IsZero() && (prev.At.IsZero() || r.At.Before(prev.At)) {
					row[r.Manga] = r
				}
				// Equal timestamps prefer the primary member by Unify's version order.
				if !r.At.IsZero() && (first.At.IsZero() || r.At.Before(first.At)) {
					first = r
				}
			}
			for mid, r := range row {
				ts := dates[mid]
				// Walk backwards. Preserve an undated tip instead of projecting
				// from an older issue. Ignore late fills and collapse bursts.
				if len(ts) == 0 {
					tips[mid] = i + 1
					dates[mid] = []time.Time{r.At}
				} else if len(ts) <= maxIntervals && !r.At.IsZero() && ts[len(ts)-1].Sub(r.At) >= 12*time.Hour {
					dates[mid] = append(ts, r.At)
				}
			}
			if !first.At.IsZero() && (len(c.History) == 0 || first.At.Before(c.History[len(c.History)-1].At)) {
				c.History = append(c.History, first)
			}
		}
	}
	slices.Reverse(c.History)
	for i := range c.Predictions {
		p := &c.Predictions[i]
		ts := dates[p.Manga]
		switch {
		case p.Reason != "":
			continue
		case conflict:
			p.Reason = "conflict"
		case tips[p.Manga] == 0:
			p.Reason = "insufficient_samples"
		case tips[p.Manga] < latest:
			p.Reason = "behind"
		case ts[0].IsZero():
			p.Reason = "missing_date"
		default:
			p.estimate(ts, at)
		}
	}
	return c.Forecast
}

func medianInterval(values []time.Duration) time.Duration {
	slices.Sort(values)
	n := len(values)
	lo, hi := values[(n-1)/2], values[n/2]
	return lo + (hi-lo)/2
}

// Dates run newest first. Median absolute deviation tolerates an isolated
// delay followed by a short catch-up interval without shifting the cadence.
func (p *Prediction) estimate(ts []time.Time, at time.Time) {
	var gaps []time.Duration
	for i := 1; i < len(ts); i++ {
		gaps = append(gaps, ts[i-1].Sub(ts[i]))
	}
	p.Samples = len(gaps)
	if len(gaps) < 3 {
		p.Reason = "insufficient_samples"
		return
	}
	period := medianInterval(gaps)
	for i, d := range gaps {
		gaps[i] = max(d-period, period-d)
	}
	mad := medianInterval(gaps)
	if period > 90*24*time.Hour || mad > period/3 {
		p.Reason = "irregular"
		return
	}
	center := ts[0].Add(period)
	width := max(min(period/4, 12*time.Hour), min(period/2, 2*mad))
	if at.After(center.Add(width)) {
		p.OverdueSince = center.Add(width)
		p.Reason = "overdue"
		if at.Sub(ts[0]) > 3*period {
			p.Reason = "stale"
		}
		return
	}
	p.Start, p.End = center.Add(-width), center.Add(width)
}
