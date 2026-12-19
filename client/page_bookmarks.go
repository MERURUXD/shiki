package client

import (
	"context"
	"net/url"
	"strconv"

	"github.com/MERURUXD/shiki/api"
)

// PageBookmarkQuery intersects optional work and manga filters.
type PageBookmarkQuery struct {
	WorkID, MangaID int64
	Cursor          string
	Limit           int
}

// PageBookmarks lists the caller's saved pages newest first. Keep the same
// filters and pass Next as Cursor until Next is empty.
func (c *Client) PageBookmarks(ctx context.Context, q PageBookmarkQuery) (api.PageBookmarkPage, error) {
	v := url.Values{}
	if q.WorkID != 0 {
		v.Set("workId", strconv.FormatInt(q.WorkID, 10))
	}
	if q.MangaID != 0 {
		v.Set("mangaId", strconv.FormatInt(q.MangaID, 10))
	}
	if q.Cursor != "" {
		v.Set("cursor", q.Cursor)
	}
	if q.Limit != 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	var out api.PageBookmarkPage
	return out, c.get(ctx, "/api/v1/page-bookmarks?"+v.Encode(), &out)
}
