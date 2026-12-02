//go:build !windows

package datadir

import "path/filepath"

func canonicalPath(path string) (string, error) { return filepath.EvalSymlinks(path) }
