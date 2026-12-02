//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !illumos && !windows

package datadir

import (
	"fmt"
	"os"
	"runtime"
)

var errUnsupported = fmt.Errorf("data directory locking is unsupported on %s", runtime.GOOS)

func openLockFile(string) (*os.File, error) { return nil, errUnsupported }

func tryLock(*os.File) error { return errUnsupported }
