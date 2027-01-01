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
	return db.forecasts(ctx, uid, work, manga, at, nil)
}

const (
	calendarForecastPrefilterThreshold = 32

	calendarForecastMemberCount = `SELECT COUNT(*) FROM (SELECT 1 FROM (` + shelfMemberRows + `) LIMIT ?2)`

	calendarForecastMembers = `WITH all_members AS (` + shelfMemberRows + `),
	matched_members AS MATERIALIZED (
		SELECT b.work_id, b.mid
		FROM all_members b
		JOIN manga m ON m.id = b.mid
		WHERE EXISTS (
			SELECT 1 FROM chapter c
			WHERE c.manga_id = b.mid
				AND c.missing_since IS NULL
				AND c.uploaded_at IS NOT NULL
				AND (CASE WHEN c.fetched_at > 0 AND c.fetched_at < c.uploaded_at THEN c.fetched_at ELSE c.uploaded_at END) <= ?2
				AND (
					(
						(CASE WHEN c.fetched_at > 0 AND c.fetched_at < c.uploaded_at THEN c.fetched_at ELSE c.uploaded_at END) >= ?3
						AND (CASE WHEN c.fetched_at > 0 AND c.fetched_at < c.uploaded_at THEN c.fetched_at ELSE c.uploaded_at END) < ?4
					)
					OR (
						m.status NOT IN (?6, ?7, ?8, ?9)
						AND (CASE WHEN c.fetched_at > 0 AND c.fetched_at < c.uploaded_at THEN c.fetched_at ELSE c.uploaded_at END) >= ?5
					)
				)
		)
	),
	members AS (
		SELECT b.work_id, b.mid, b.preferred
		FROM all_members b
		WHERE (b.work_id = 0 AND b.mid IN (SELECT mid FROM matched_members WHERE work_id = 0))
			OR (b.work_id <> 0 AND b.work_id IN (SELECT work_id FROM matched_members WHERE work_id <> 0))
	) `
)

// calendarForecastExcludedStatuses must match the statuses for which
// forecastStatus returns a non-empty reason.
var calendarForecastExcludedStatuses = [...]model.MangaStatus{
	model.StatusCompleted,
	model.StatusPublishingFinished,
	model.StatusCancelled,
	model.StatusOnHiatus,
}

// CalendarForecasts selects library cards and leaves out those that have
// neither a release from since until before until nor a predicted window.
// Most of a large library ended or went quiet long ago, and matching the
// chapters of those cards took most of the time a calendar page needed.
func (db *DB) CalendarForecasts(ctx context.Context, uid model.UserID, since, until, at time.Time) ([]Forecast, error) {
	var n int
	if err := db.r.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM (SELECT 1 FROM library_entry WHERE user_id = ?1 LIMIT ?2)`,
		uid, calendarForecastPrefilterThreshold,
	).Scan(&n); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	keep := func(c *forecastCard) bool { return c.mayShow(since, until, at) }
	if n < calendarForecastPrefilterThreshold {
		// Every library_entry yields at least one shelfMemberRows row, so only
		// small libraries can expand past the threshold via multi-member works.
		if err := db.r.QueryRowContext(ctx,
			calendarForecastMemberCount,
			uid, calendarForecastPrefilterThreshold,
		).Scan(&n); err != nil {
			return nil, err
		}
		if n < calendarForecastPrefilterThreshold {
			return db.forecasts(ctx, uid, 0, 0, at, keep)
		}
	}
	// Relax upper bounds by +1 ms so sub-millisecond timestamps are never
	// dropped in SQL before Go's exact mayShow filter runs.
	args := []any{
		uid,
		at.UnixMilli() + 1,
		since.UnixMilli(),
		until.UnixMilli() + 1,
		at.Add(-maxForecastReach).UnixMilli(),
		calendarForecastExcludedStatuses[0],
		calendarForecastExcludedStatuses[1],
		calendarForecastExcludedStatuses[2],
		calendarForecastExcludedStatuses[3],
	}
	return db.queryForecasts(ctx, calendarForecastMembers, args, at, false, keep)
}

func (db *DB) forecasts(ctx context.Context, uid model.UserID, work model.WorkID, manga model.MangaID, at time.Time, keep func(*forecastCard) bool) ([]Forecast, error) {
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
	return db.queryForecasts(ctx, members, args, at, work != 0 || manga != 0, keep)
}

func (db *DB) queryForecasts(ctx context.Context, members string, args []any, at time.Time, requireFound bool, keep func(*forecastCard) bool) ([]Forecast, error) {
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
	finish := func() {
		if keep == nil || keep(&card) {
			out = append(out, card.finish(at))
		}
	}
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
				finish()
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
		finish()
	} else if requireFound {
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

// mayShow reports whether finish could give the card a release within the
// period or a predicted window. It errs towards true, as it does not know
// which releases finish will use.
func (c *forecastCard) mayShow(since, until, at time.Time) bool {
	predicted := make(map[model.MangaID]bool, len(c.Predictions))
	for _, p := range c.Predictions {
		predicted[p.Manga] = p.Reason == ""
	}
	for _, r := range c.releases {
		if r.At.IsZero() {
			continue
		}
		if !r.At.Before(since) && r.At.Before(until) || predicted[r.Manga] && at.Sub(r.At) <= maxForecastReach {
			return true
		}
	}
	return false
}

func (c *forecastCard) finish(at time.Time) Forecast {
	u := workch.Unify(int(c.Primary), c.sources, nil)
	const maxIntervals = 8
	dates := make(map[model.MangaID][]time.Time, len(c.Predictions))
	for i, source := range c.sources {
		if c.Predictions[i].Reason != "" {
			continue
		}
		var uLocal workch.Unified
		if len(c.sources) == 1 && int(c.Primary) == source.Manga {
			uLocal = u
		} else {
			uLocal = workch.Unify(source.Manga, []workch.Source{source}, nil)
		}
		if len(uLocal.Sequences) != 1 {
			continue
		}
		seq := uLocal.Sequences[0]
		var seenDays map[time.Time]bool
		for _, e := range slices.Backward(seq.Entries) {
			if e.Conflict != 0 || e.Match == workch.Ambiguous || !forecastKind(seq.Scheme, e.Key.Kind) {
				continue
			}
			r, ok := c.release(e.Versions)
			if !ok {
				continue
			}
			if len(dates[r.Manga]) == 0 {
				dates[r.Manga] = []time.Time{r.At}
				seenDays = map[time.Time]bool{}
				if !r.At.IsZero() {
					seenDays[releaseDay(r.At)] = true
				}
			} else if !r.At.IsZero() && !dates[r.Manga][0].IsZero() && len(dates[r.Manga]) <= maxIntervals && !seenDays[releaseDay(r.At)] {
				dates[r.Manga] = append(dates[r.Manga], r.At)
				seenDays[releaseDay(r.At)] = true
			}
		}
	}
	for _, seq := range u.Sequences {
		var history []Release
		for _, e := range slices.Backward(seq.Entries) {
			if e.Conflict != 0 || e.Match == workch.Ambiguous || !forecastKind(seq.Scheme, e.Key.Kind) {
				continue
			}
			if r, ok := c.release(e.Versions); ok {
				if !r.At.IsZero() && (len(history) == 0 || r.At.Before(history[len(history)-1].At)) {
					history = append(history, r)
				}
			}
		}
		slices.Reverse(history)
		c.History = append(c.History, history...)
	}
	slices.SortFunc(c.History, func(a, b Release) int { return a.At.Compare(b.At) })
	c.History = slices.CompactFunc(c.History, func(a, b Release) bool {
		return a.Chapter == b.Chapter && a.Manga == b.Manga
	})
	behind := make(map[model.MangaID]bool)
	if len(u.Sequences) == 1 {
		seq := u.Sequences[0]
		latest := 0
		tips := make(map[model.MangaID]int)
		for _, e := range seq.Entries {
			if e.Conflict != 0 || e.Match == workch.Ambiguous || !forecastKind(seq.Scheme, e.Key.Kind) {
				continue
			}
			latest++
			for _, v := range e.Versions {
				tips[model.MangaID(v.Manga)] = latest
			}
		}
		for mid, tip := range tips {
			behind[mid] = tip < latest
		}
	}
	for i := range c.Predictions {
		p := &c.Predictions[i]
		ts := dates[p.Manga]
		switch {
		case p.Reason != "":
			continue
		case behind[p.Manga]:
			p.Reason = "behind"
		case len(ts) == 0:
			p.Reason = "insufficient_samples"
		case ts[0].IsZero():
			p.Reason = "missing_date"
		default:
			p.estimate(ts, at)
		}
	}
	return c.Forecast
}

func forecastKind(scheme workch.Scheme, kind workch.Kind) bool {
	if scheme == workch.Volumes {
		return kind == workch.Volume
	}
	return kind == workch.Regular || kind == workch.Part || kind == workch.Decimal
}

func releaseDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

func (c *forecastCard) release(refs []workch.Ref) (Release, bool) {
	var out Release
	for _, ref := range refs {
		r, ok := c.releases[ref.Chapter]
		if !ok || r.At.IsZero() && !out.At.IsZero() {
			continue
		}
		if out.Chapter == 0 || !r.At.IsZero() && (out.At.IsZero() || r.At.Before(out.At)) {
			out = r
		}
	}
	return out, out.Chapter != 0
}

func medianInterval(values []time.Duration) time.Duration {
	slices.Sort(values)
	n := len(values)
	lo, hi := values[(n-1)/2], values[n/2]
	return lo + (hi-lo)/2
}

const (
	maxForecastPeriod = 90 * 24 * time.Hour
	// maxForecastReach is how long after its last release a manga can still
	// have a window: one period, and half of one for the window's width.
	maxForecastReach = maxForecastPeriod * 3 / 2
)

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
	if period > maxForecastPeriod || mad > period/3 {
		p.Reason = "irregular"
		return
	}
	center := ts[0].Add(period)
	width := max(min(period/4, 12*time.Hour), min(period/2, 2*mad))
	if at.After(center.Add(width)) {
		p.OverdueSince = center.Add(width)
		p.Reason = "overdue"
		if at.Sub(ts[0]) > max(3*period, 30*24*time.Hour) {
			p.Reason = "stale"
		}
		return
	}
	p.Start, p.End = center.Add(-width), center.Add(width)
}
