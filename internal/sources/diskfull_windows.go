package sources

import (
	"errors"

	"golang.org/x/sys/windows"
)

// errDiskFull is what Windows reports writing to a full disk.
var errDiskFull error = windows.ERROR_DISK_FULL

// isDiskFull reports whether err comes of a full disk or a used-up quota.
func isDiskFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL) ||
		errors.Is(err, windows.ERROR_DISK_QUOTA_EXCEEDED)
}
