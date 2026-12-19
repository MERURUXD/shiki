package client

import (
	"context"
	"time"

	"github.com/MERURUXD/shiki/api"
)

// ForecastQuery requests a library calendar over [Since,Until) or a single
// work's details by WorkID or a member MangaID. For details dates are optional.
type ForecastQuery struct {
	WorkID, MangaID int64
	Since, Until    time.Time
}

func (c *Client) UpdateForecasts(ctx context.Context, q ForecastQuery) ([]api.UpdateForecast, error) {
	v := readingValues(q.Since, q.Until, q.WorkID, q.MangaID, 0)
	var out []api.UpdateForecast
	return out, c.get(ctx, "/api/v1/updates/forecasts?"+v.Encode(), &out)
}
