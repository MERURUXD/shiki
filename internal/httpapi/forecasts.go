package httpapi

import (
	"net/http"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/store"
)

func (s *server) updateForecasts(w http.ResponseWriter, r *http.Request) error {
	q, err := readingQuery(r.URL.Query())
	if err != nil {
		return err
	}
	detail := q.Work != 0 || q.Manga != 0
	if q.Chapter != 0 || q.Manga != 0 && q.Work != 0 {
		return badRequest("specify only workId or mangaId")
	}
	bounded := !q.Since.IsZero() || !q.Until.IsZero()
	if (!detail || bounded) && (q.Since.IsZero() || q.Until.IsZero() || !q.Since.Before(q.Until) || q.Until.Sub(q.Since) > 366*24*time.Hour) {
		return badRequest("supply a positive calendar range of at most 366 days")
	}
	if q.Manga != 0 {
		if _, err := s.localMedia(r, q.Manga, 0); err != nil {
			return err
		}
	}
	uid, at := currentUser(r).ID, time.Now().UTC()
	var forecasts []store.Forecast
	if detail {
		forecasts, err = s.DB.Forecasts(r.Context(), uid, q.Work, q.Manga, at)
	} else {
		forecasts, err = s.DB.CalendarForecasts(r.Context(), uid, q.Since, q.Until, at)
	}
	if err != nil {
		return err
	}
	checks, err := s.Settings.ForecastChecks(r.Context(), uid, forecasts, at)
	if err != nil {
		return err
	}
	out := []api.UpdateForecast{}
	for _, f := range forecasts {
		hidden := false
		for _, p := range f.Predictions {
			if s.hiddenSource(r, p.Source) {
				hidden = true
				break
			}
		}
		if hidden {
			continue
		}
		card := api.UpdateForecast{WorkID: int64(f.Work), PrimaryMangaID: int64(f.Primary), History: []api.ChapterRelease{}, Predictions: []api.UpdatePrediction{}}
		for _, h := range f.History {
			if bounded && (h.At.Before(q.Since) || !h.At.Before(q.Until)) {
				continue
			}
			card.History = append(card.History, api.ChapterRelease{SourceID: int64(h.Source), MangaID: int64(h.Manga), ChapterID: int64(h.Chapter), At: h.At.UTC()})
		}
		show := detail || len(card.History) > 0
		for _, p := range f.Predictions {
			if !p.Start.IsZero() && p.Start.Before(q.Until) && !p.End.Before(q.Since) {
				show = true
			}
			card.Predictions = append(card.Predictions, api.UpdatePrediction{SourceID: int64(p.Source), MangaID: int64(p.Manga), Start: optTime(p.Start), End: optTime(p.End), Reason: p.Reason, Samples: p.Samples, NextCheck: optTime(checks[p.Manga])})
		}
		if show {
			out = append(out, card)
		}
	}
	return writeJSON(w, http.StatusOK, out)
}
