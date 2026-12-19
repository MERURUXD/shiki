package localcomic

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func directoryID(f *os.File) (string, error) {
	var s syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &s) != nil {
		return "", errRoot
	}
	return fmt.Sprintf("%d:%d:%d", s.VolumeSerialNumber, s.FileIndexHigh, s.FileIndexLow), nil
}

// Windows normalizes case and expands short names in EvalSymlinks. Inspect
// each component directly and reject junctions and other reparse points.
func directDirectory(p string) bool {
	for {
		name, err := syscall.UTF16PtrFromString(p)
		if err != nil {
			return false
		}
		attr, err := syscall.GetFileAttributes(name)
		if err != nil || attr&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return false
		}
		parent := filepath.Dir(p)
		if parent == p {
			return true
		}
		p = parent
	}
}
