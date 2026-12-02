package datadir

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func windowsPathPointer(path string) (*uint16, error) {
	// The lock name can exceed Win32's legacy path limit even if the
	// corresponding directory path is shorter.
	namePath := path
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if strings.HasPrefix(path, `\\`) {
			namePath = `\\?\UNC\` + path[2:]
		} else {
			namePath = `\\?\` + path
		}
	}
	return windows.UTF16PtrFromString(namePath)
}

func openLockFile(path string) (*os.File, error) {
	name, err := windowsPathPointer(path)
	if err != nil {
		return nil, err
	}
	// Withhold delete sharing so the lock file cannot be replaced while open.
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

func tryLock(file *os.File) error {
	var offset windows.Overlapped
	err := windows.LockFileEx(windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrInUse
	}
	return err
}

// Get the normalized path from the directory handle so junctions, short names,
// and long paths all resolve to the same sibling lock.
func canonicalPath(path string) (string, error) {
	name, err := windowsPathPointer(path)
	if err != nil {
		return "", err
	}
	// A canonicalization probe must allow the lease holder to rename the directory.
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	dir := os.NewFile(uintptr(handle), path)
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil {
		return "", err
	}
	if !opened.IsDir() {
		return "", fmt.Errorf("%q is not a directory", path)
	}

	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n >= uint32(len(buf)) {
			buf = make([]uint16, n+1)
			continue
		}
		// The handle can report the new name after a restore moves the
		// directory. Use that name only if the input still names this directory.
		current, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if !os.SameFile(opened, current) {
			return "", fmt.Errorf("directory %q changed while resolving its path", path)
		}
		resolved := windows.UTF16ToString(buf[:n])
		if unc, ok := strings.CutPrefix(resolved, `\\?\UNC\`); ok {
			return `\\` + unc, nil
		}
		if drive, ok := strings.CutPrefix(resolved, `\\?\`); ok && len(drive) >= 3 && drive[1:3] == `:\` {
			return drive, nil
		}
		return resolved, nil
	}
}
