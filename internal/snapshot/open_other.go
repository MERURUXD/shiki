//go:build !windows

package snapshot

import "os"

// openShared opens a file for reading; it may be removed while open.
func openShared(path string) (*os.File, error) { return os.Open(path) }
