//go:build unix

package localcomic

import (
	"fmt"
	"os"
	"syscall"
)

func directoryID(f *os.File) (string, error) {
	st, err := f.Stat()
	if err != nil {
		return "", errRoot
	}
	s := st.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", s.Dev, s.Ino), nil
}
