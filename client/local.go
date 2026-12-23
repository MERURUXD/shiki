package client

import (
	"context"
	"net/url"

	"github.com/MERURUXD/shiki/api"
)

func (c *Client) LocalRoots(ctx context.Context) ([]api.LocalRoot, error) {
	var roots []api.LocalRoot
	return roots, c.get(ctx, "/api/v1/local/roots", &roots)
}

// AddLocalRoot registers a directory on the server. Remote servers must
// explicitly allow it at launch. ScanLocalRoot starts indexing.
func (c *Client) AddLocalRoot(ctx context.Context, path string) (api.LocalRoot, error) {
	var out api.LocalRoot
	return out, c.call(ctx, "POST", "/api/v1/local/roots", jsonBody(api.AddLocalRoot{Path: path}), &out)
}

func (c *Client) RemoveLocalRoot(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", "/api/v1/local/roots/"+url.PathEscape(id), body{}, nil)
}

// ScanLocalRoot needs an admin. It starts a shared admin-only "local.scan"
// job whose result is an api.LocalScanResult.
func (c *Client) ScanLocalRoot(ctx context.Context, id string) (api.Job, error) {
	var out api.Job
	return out, c.call(ctx, "POST", "/api/v1/local/roots/"+url.PathEscape(id)+"/scan", body{}, &out)
}
