//go:build unix

package localcomic

import "syscall"

// A regular file can be replaced with a FIFO between Lstat and open.
const nonblock = syscall.O_NONBLOCK
