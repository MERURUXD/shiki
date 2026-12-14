package client

import (
	"context"
	"fmt"

	"github.com/MERURUXD/shiki/api"
)

func (c *Client) LibraryWorks(ctx context.Context) (api.WorkLibrary, error) {
	var v api.WorkLibrary
	return v, c.get(ctx, "/api/v1/library/works", &v)
}

func (c *Client) Work(ctx context.Context, id int64) (api.Work, error) {
	var v api.Work
	return v, c.get(ctx, fmt.Sprintf("/api/v1/works/%d", id), &v)
}

func (c *Client) WorkForManga(ctx context.Context, mangaID int64) (api.Work, error) {
	var v api.Work
	return v, c.get(ctx, fmt.Sprintf("/api/v1/works?mangaId=%d", mangaID), &v)
}

func (c *Client) CreateWork(ctx context.Context, work api.SaveWork) (api.Work, error) {
	var v api.Work
	return v, c.call(ctx, "POST", "/api/v1/works", jsonBody(work), &v)
}

func (c *Client) ReplaceWork(ctx context.Context, id int64, work api.SaveWork) (api.Work, error) {
	var v api.Work
	return v, c.call(ctx, "PUT", fmt.Sprintf("/api/v1/works/%d", id), jsonBody(work), &v)
}

func (c *Client) DeleteWork(ctx context.Context, id, revision int64) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/api/v1/works/%d?revision=%d", id, revision), body{}, nil)
}

func (c *Client) WorkMarks(ctx context.Context) (api.WorkMarks, error) {
	var v api.WorkMarks
	return v, c.get(ctx, "/api/v1/work-marks", &v)
}

func (c *Client) SetWorkMarks(ctx context.Context, entries []api.WorkMarkEdit) error {
	return c.call(ctx, "PUT", "/api/v1/work-marks", jsonBody(entries), nil)
}

func (c *Client) MergeWorks(ctx context.Context, id int64, req api.MergeWorks) (api.Work, error) {
	var v api.Work
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/works/%d/merge", id), jsonBody(req), &v)
}

func (c *Client) UndoWorkLink(ctx context.Context, id, revision int64) error {
	return c.call(ctx, "POST", fmt.Sprintf("/api/v1/works/%d/undo-link?revision=%d", id, revision), body{}, nil)
}

func (c *Client) EditWorkLibrary(ctx context.Context, edit api.WorkLibraryEdit) error {
	return c.call(ctx, "POST", "/api/v1/library/works", jsonBody(edit), nil)
}
