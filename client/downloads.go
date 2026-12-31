package client

import (
	"context"
	"net/url"
	"strconv"

	"github.com/MERURUXD/shiki/api"
)

// Downloads lists the download queue: chapters queued, downloading or
// failed.
func (c *Client) Downloads(ctx context.Context) ([]api.Download, error) {
	var v []api.Download
	return v, c.get(ctx, "/api/v1/downloads", &v)
}

// CompletedDownloads lists saved chapters (API level 29). Start with an
// empty before, then pass the previous page's Next. Limit 0 uses the server
// default. CodeConflict indicates that the downloads volume is missing.
func (c *Client) CompletedDownloads(ctx context.Context, before string, limit int) (api.CompletedDownloadPage, error) {
	q := url.Values{}
	if before != "" {
		q.Set("cursor", before)
	}
	if limit != 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var page api.CompletedDownloadPage
	return page, c.get(ctx, "/api/v1/downloads/completed?"+q.Encode(), &page)
}

// CompletedDownloadPages lists pages of a confirmed download (API level 31).
// Pass each URL unchanged to Open. CodeDownloadChanged requires a fresh
// selection. CodeConflict indicates an offline volume and CodeDownloadUnreadable
// a problem with the file. Never fall back to Pages or mix lists on retry.
func (c *Client) CompletedDownloadPages(ctx context.Context, task api.DownloadTask) ([]api.Page, error) {
	path := "/api/v1/downloads/completed/" + strconv.FormatInt(task.ChapterID, 10) + "/pages?taskId=" + url.QueryEscape(task.TaskID)
	var pages []api.Page
	return pages, c.get(ctx, path, &pages)
}

// QueueDownloads returns the newly queued count and, at API level 29,
// the identities of those tasks. Keep protects chapters from automatic
// removal and requires server support for EnqueueKeptDownloads.
func (c *Client) QueueDownloads(ctx context.Context, keep bool, chapters ...int64) (api.DownloadEnqueued, error) {
	path := "/api/v1/downloads"
	if keep {
		path += "/keep"
	}
	var v api.DownloadEnqueued
	err := c.call(ctx, "POST", path, jsonBody(api.DownloadRequest{ChapterIDs: chapters}), &v)
	return v, err
}

// EnqueueDownloads queues chapters and reports how many were newly queued.
func (c *Client) EnqueueDownloads(ctx context.Context, chapters ...int64) (int, error) {
	v, err := c.QueueDownloads(ctx, false, chapters...)
	return v.Queued, err
}

// CancelDownloads drops chapters from the queue; finished downloads stay.
func (c *Client) CancelDownloads(ctx context.Context, chapters ...int64) error {
	return c.call(ctx, "POST", "/api/v1/downloads/cancel", jsonBody(api.DownloadRequest{ChapterIDs: chapters}), nil)
}

// VerifyDownloads needs an admin. It starts a shared admin-only
// "downloads.verify" job whose result is an api.DownloadsVerified.
func (c *Client) VerifyDownloads(ctx context.Context) (api.Job, error) {
	var v api.Job
	return v, c.call(ctx, "POST", "/api/v1/downloads/verify", jsonBody(struct{}{}), &v)
}

// ForgetMissingDownloads (admin) confirms that the files of finished
// downloads are gone while api.Downloader.FilesMissing is set, and reports
// how many downloads the server forgot. It needs API level 26.
func (c *Client) ForgetMissingDownloads(ctx context.Context) (int, error) {
	var v api.DownloadsForgotten
	err := c.call(ctx, "POST", "/api/v1/downloads/forget-missing", jsonBody(struct{}{}), &v)
	return v.Forgotten, err
}

// MoveDownload moves a chapter to index to of the queue Downloads lists.
func (c *Client) MoveDownload(ctx context.Context, chapter int64, to int) error {
	return c.call(ctx, "POST", "/api/v1/downloads/move", jsonBody(api.DownloadMove{ChapterID: chapter, To: to}), nil)
}

func (c *Client) Downloader(ctx context.Context) (api.Downloader, error) {
	var v api.Downloader
	return v, c.get(ctx, "/api/v1/downloader", &v)
}

// SetDownloadsPaused pauses or resumes every download on the server.
func (c *Client) SetDownloadsPaused(ctx context.Context, paused bool) error {
	return c.call(ctx, "PUT", "/api/v1/downloader", jsonBody(api.DownloaderChange{Paused: paused}), nil)
}

// DeleteDownloads (admin) also deletes finished downloads and their files,
// and reports what stays downloaded of the chapters' manga.
func (c *Client) DeleteDownloads(ctx context.Context, chapters ...int64) ([]api.MangaDownloads, error) {
	var v api.DownloadsDeleted
	err := c.call(ctx, "POST", "/api/v1/downloads/delete", jsonBody(api.DownloadRequest{ChapterIDs: chapters}), &v)
	return v.Manga, err
}

// DeleteCompletedDownload (admin, level 30) deletes the confirmed file.
// CodeConflict means the task changed, disappeared, or is not complete.
// Never retry a conflict as an unconditional deletion by chapter.
func (c *Client) DeleteCompletedDownload(ctx context.Context, task api.DownloadTask) ([]api.MangaDownloads, error) {
	var v api.DownloadsDeleted
	err := c.call(ctx, "POST", "/api/v1/downloads/completed/delete", jsonBody(task), &v)
	return v.Manga, err
}

// EnqueueKeptDownloads protects shared downloads from automatic removal,
// including chapters already queued or downloaded. Admin deletion still applies.
func (c *Client) EnqueueKeptDownloads(ctx context.Context, chapters ...int64) (int, error) {
	v, err := c.QueueDownloads(ctx, true, chapters...)
	return v.Queued, err
}

// SetDownloadAhead replaces the caller's current read-ahead window.
// Pass anchor 0 with no chapters to release it completely; passing a positive
// anchor with no chapters keeps an in-flight download of the current chapter
// referenced. Open the returned IDs to use reused editions.
func (c *Client) SetDownloadAhead(ctx context.Context, anchor int64, chapters ...int64) (api.DownloadWindow, error) {
	var v api.DownloadWindow
	err := c.call(ctx, "PUT", "/api/v1/downloads/ahead", jsonBody(api.DownloadAhead{Anchor: anchor, ChapterIDs: chapters}), &v)
	return v, err
}
