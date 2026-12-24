package sources

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestIsDiskFullWindows(t *testing.T) {
	t.Parallel()
	for _, errno := range []windows.Errno{windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL, windows.ERROR_DISK_QUOTA_EXCEEDED} {
		if err := fmt.Errorf("write: %w", &os.PathError{Op: "write", Path: "x", Err: errno}); !isDiskFull(err) {
			t.Errorf("%v not seen as a full disk", errno)
		}
	}
	if isDiskFull(&os.PathError{Op: "write", Path: "x", Err: windows.ERROR_ACCESS_DENIED}) {
		t.Error("access denied seen as a full disk")
	}
}
