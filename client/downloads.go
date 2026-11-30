package client

import (
	"context"

	"github.com/MERURUXD/shiki/api"
)

// Downloads lists the download queue: chapters queued, downloading or
// failed.
func (c *Client) Downloads(ctx context.Context) ([]api.Download, error) {
	var v []api.Download
	return v, c.get(ctx, "/api/v1/downloads", &v)
}

// EnqueueDownloads queues chapters and reports how many were newly queued.
func (c *Client) EnqueueDownloads(ctx context.Context, chapters ...int64) (int, error) {
	var v api.DownloadEnqueued
	err := c.call(ctx, "POST", "/api/v1/downloads", jsonBody(api.DownloadRequest{ChapterIDs: chapters}), &v)
	return v.Queued, err
}

// CancelDownloads drops chapters from the queue; finished downloads stay.
func (c *Client) CancelDownloads(ctx context.Context, chapters ...int64) error {
	return c.call(ctx, "POST", "/api/v1/downloads/cancel", jsonBody(api.DownloadRequest{ChapterIDs: chapters}), nil)
}

// DeleteDownloads (admin) also deletes finished downloads and their files.
func (c *Client) DeleteDownloads(ctx context.Context, chapters ...int64) error {
	return c.call(ctx, "POST", "/api/v1/downloads/delete", jsonBody(api.DownloadRequest{ChapterIDs: chapters}), nil)
}
