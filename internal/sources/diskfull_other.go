//go:build !windows

package sources

import (
	"errors"
	"syscall"
)

// errDiskFull is what the system reports writing to a full disk.
var errDiskFull error = syscall.ENOSPC

// isDiskFull reports whether err comes of a full disk or a used-up quota.
func isDiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
