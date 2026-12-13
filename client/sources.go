package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"

	"github.com/MERURUXD/shiki/api"
)

// Sources and browsing.

func (c *Client) Sources(ctx context.Context) ([]api.Source, error) {
	var v []api.Source
	return v, c.get(ctx, "/api/v1/sources", &v)
}

// Browse lists one page of a source; the returned manga are stored and
// can be opened with Manga.
func (c *Client) Browse(ctx context.Context, source int64, req api.BrowseRequest) (api.BrowsePage, error) {
	var v api.BrowsePage
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/sources/%d/browse", source), jsonBody(req), &v)
}

// RefreshManga fetches details and chapters from the source.
func (c *Client) RefreshManga(ctx context.Context, manga int64) (api.MangaDetail, error) {
	var v api.MangaDetail
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/manga/%d/refresh", manga), body{}, &v)
}

func (c *Client) Pages(ctx context.Context, chapter int64) ([]api.Page, error) {
	var v []api.Page
	return v, c.get(ctx, fmt.Sprintf("/api/v1/chapters/%d/pages", chapter), &v)
}

// Admin: source settings.

func (c *Client) SourceSettings(ctx context.Context, source int64) ([]api.Setting, error) {
	var v []api.Setting
	return v, c.get(ctx, fmt.Sprintf("/api/v1/sources/%d/settings", source), &v)
}

// SetSourceSettings changes the given keys; a nil value resets one.
func (c *Client) SetSourceSettings(ctx context.Context, source int64, values map[string]*string) error {
	return c.call(ctx, "PATCH", fmt.Sprintf("/api/v1/sources/%d/settings", source), jsonBody(values), nil)
}

// SourceLogin logs a source in to its site account with its filled login
// form; see api.Source.Login.
func (c *Client) SourceLogin(ctx context.Context, source int64, values map[string]string) error {
	return c.call(ctx, "POST", fmt.Sprintf("/api/v1/sources/%d/login", source), jsonBody(api.SourceLogin{Values: values}), nil)
}

// Admin: plugin repositories and plugins.

func (c *Client) Repos(ctx context.Context) ([]api.Repo, error) {
	var v []api.Repo
	return v, c.get(ctx, "/api/v1/repos", &v)
}

// AddRepo adds a repository. An empty publicKey has the server take the
// one the repository publishes; see api.AddRepoRequest.
func (c *Client) AddRepo(ctx context.Context, indexURL, publicKey string) (api.Repo, error) {
	var v api.Repo
	return v, c.call(ctx, "POST", "/api/v1/repos", jsonBody(api.AddRepoRequest{URL: indexURL, PublicKey: publicKey}), &v)
}

func (c *Client) RefreshRepo(ctx context.Context, id int64) (api.Repo, error) {
	var v api.Repo
	return v, c.call(ctx, "POST", fmt.Sprintf("/api/v1/repos/%d/refresh", id), body{}, &v)
}

// SetRepoKey replaces the pinned key replaces with publicKey, the answer to
// a CodeKeyChanged error the admin has accepted.
func (c *Client) SetRepoKey(ctx context.Context, id int64, publicKey, replaces string) (api.Repo, error) {
	var v api.Repo
	return v, c.call(ctx, "PUT", fmt.Sprintf("/api/v1/repos/%d/key", id), jsonBody(api.RepoKeyRequest{PublicKey: publicKey, Replaces: replaces}), &v)
}

func (c *Client) DeleteRepo(ctx context.Context, id int64) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/api/v1/repos/%d", id), body{}, nil)
}

func (c *Client) Plugins(ctx context.Context) ([]api.Plugin, error) {
	var v []api.Plugin
	return v, c.get(ctx, "/api/v1/plugins", &v)
}

// InstallPlugin installs a plugin from a repository.
func (c *Client) InstallPlugin(ctx context.Context, repo int64, id string) (api.InstallResult, error) {
	var v api.InstallResult
	return v, c.call(ctx, "POST", "/api/v1/plugins", jsonBody(api.InstallRequest{RepoID: repo, ID: id}), &v)
}

// UploadPlugin installs or updates a plugin from a module file.
func (c *Client) UploadPlugin(ctx context.Context, wasm []byte) (api.InstallResult, error) {
	var v api.InstallResult
	in := body{r: func() io.Reader { return bytes.NewReader(wasm) }, contentType: "application/wasm"}
	return v, c.call(ctx, "POST", "/api/v1/plugins/upload", in, &v)
}

func (c *Client) UpdatePlugin(ctx context.Context, id string) (api.InstallResult, error) {
	var v api.InstallResult
	return v, c.call(ctx, "POST", "/api/v1/plugins/"+url.PathEscape(id)+"/update", body{}, &v)
}

func (c *Client) UninstallPlugin(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", "/api/v1/plugins/"+url.PathEscape(id), body{}, nil)
}
