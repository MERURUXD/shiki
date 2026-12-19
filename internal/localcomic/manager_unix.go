//go:build unix

package localcomic

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

func directDirectory(p string) bool {
	resolved, err := filepath.EvalSymlinks(p)
	// macOS exposes its system temporary directories through these aliases.
	return err == nil && (resolved == p || runtime.GOOS == "darwin" && (strings.HasPrefix(p, "/var/") || strings.HasPrefix(p, "/tmp/")) && resolved == "/private"+p)
}
