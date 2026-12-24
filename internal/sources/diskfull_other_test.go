//go:build !windows

package sources

import (
	"fmt"
	"os"
	"syscall"
	"testing"
)

func TestIsDiskFull(t *testing.T) {
	t.Parallel()
	for _, errno := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT} {
		if err := fmt.Errorf("write: %w", &os.PathError{Op: "write", Path: "x", Err: errno}); !isDiskFull(err) {
			t.Errorf("%v not seen as a full disk", errno)
		}
	}
	if isDiskFull(&os.PathError{Op: "write", Path: "x", Err: syscall.EACCES}) {
		t.Error("access denied seen as a full disk")
	}
}
