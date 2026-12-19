package localcomic

import (
	"fmt"
	"os"
	"syscall"
)

func directoryID(f *os.File) (string, error) {
	var s syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &s) != nil {
		return "", errRoot
	}
	return fmt.Sprintf("%d:%d:%d", s.VolumeSerialNumber, s.FileIndexHigh, s.FileIndexLow), nil
}
