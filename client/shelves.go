package client

import (
	"context"
	"fmt"

	"github.com/MERURUXD/shiki/api"
)

// Shelves returns all definitions and their evaluated library membership.
func (c *Client) Shelves(ctx context.Context) ([]api.ShelfResult, error) {
	var v []api.ShelfResult
	return v, c.get(ctx, "/api/v1/shelves", &v)
}

// ShelvesForDevice also counts complete device copies from the current
// account and instance. An empty list works with older servers.
func (c *Client) ShelvesForDevice(ctx context.Context, chapterIDs []int64) ([]api.ShelfResult, error) {
	if len(chapterIDs) == 0 {
		return c.Shelves(ctx)
	}
	var v []api.ShelfResult
	req := api.EvaluateShelves{DeviceChapterIDs: chapterIDs}
	return v, c.call(ctx, "POST", "/api/v1/shelves/evaluate", jsonBody(req), &v)
}

// PreviewShelf evaluates draft rules and their effect on membership without saving.
func (c *Client) PreviewShelf(ctx context.Context, req api.PreviewShelf) (api.ShelfPreview, error) {
	var v api.ShelfPreview
	return v, c.call(ctx, "POST", "/api/v1/shelves/preview", jsonBody(req), &v)
}

func (c *Client) CreateShelf(ctx context.Context, req api.SaveShelf) (api.Shelf, error) {
	var v api.Shelf
	return v, c.call(ctx, "POST", "/api/v1/shelves", jsonBody(req), &v)
}
func (c *Client) ReplaceShelf(ctx context.Context, id int64, req api.SaveShelf) (api.Shelf, error) {
	var v api.Shelf
	return v, c.call(ctx, "PUT", fmt.Sprintf("/api/v1/shelves/%d", id), jsonBody(req), &v)
}

// SetShelfOverrides includes, excludes or ("clear") returns manga to a
// shelf's rules.
func (c *Client) SetShelfOverrides(ctx context.Context, id int64, req api.ShelfOverrides) error {
	return c.call(ctx, "PUT", fmt.Sprintf("/api/v1/shelves/%d/overrides", id), jsonBody(req), nil)
}
func (c *Client) DeleteShelf(ctx context.Context, id, revision int64) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/api/v1/shelves/%d?revision=%d", id, revision), body{}, nil)
}
