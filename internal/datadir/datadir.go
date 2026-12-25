// Package datadir coordinates exclusive access to a Shiki data directory.
package datadir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// ErrInUse indicates that the data directory already has an active lease.
var ErrInUse = errors.New("data directory is already in use")

// DownloadsRestoredFile is the file a restore leaves in the data directory
// to tell the next start that the downloads the database lists were not in
// the backup, so that it forgets them instead of waiting for their files.
const DownloadsRestoredFile = "downloads.restored"

// Lock holds an exclusive lease on a data directory.
type Lock struct {
	path  string
	close func() error
}

// Acquire obtains a data directory lease without waiting for another holder.
// It creates missing parent directories. The caller can create or replace
// the data directory at Lock.Path while holding the lease.
func Acquire(path string) (*Lock, error) {
	target, err := leaseTarget(path)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory parent: %w", err)
	}

	// Restore can replace the data directory. The lock must stay at the same
	// path and keep its identity across directory swaps and lease releases.
	return acquireLock(target, filepath.Join(parent, "."+filepath.Base(target)+".shiki.lock"))
}

// AcquireInPlace leases a directory using a lock file inside it. The
// directory must already exist and stay in place while the lock is held.
func AcquireInPlace(path string) (*Lock, error) {
	target, err := leaseTarget(path)
	if err != nil {
		return nil, err
	}
	return acquireLock(target, filepath.Join(target, ".shiki.lock"))
}

func leaseTarget(path string) (string, error) {
	if path == "" {
		return "", errors.New("data directory path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve data directory %q: %w", path, err)
	}
	target, err := resolveDirectory(abs)
	if err != nil {
		return "", fmt.Errorf("resolve data directory %q: %w", abs, err)
	}
	if target == filepath.Dir(target) {
		return "", fmt.Errorf("cannot lease a filesystem root %q", target)
	}
	return target, nil
}

func acquireLock(target, lockPath string) (*Lock, error) {
	file, err := openLockFile(lockPath)
	if err != nil {
		return nil, fmt.Errorf("open data directory lock %q: %w", lockPath, err)
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("lock file is not a regular file")
	}
	if err == nil {
		err = tryLock(file)
	}
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("lock data directory %q: %w", target, err)
	}
	return &Lock{path: target, close: sync.OnceValue(file.Close)}, nil
}

// Path returns the absolute canonical data directory path.
func (l *Lock) Path() string { return l.path }

// Close releases the lease by closing the lock file once. Repeated calls
// return the result of the first close.
func (l *Lock) Close() error { return l.close() }

// resolveDirectory resolves existing components and permits a missing suffix.
// Lstat distinguishes a missing component from a dangling symlink before the
// caller creates any parents.
func resolveDirectory(path string) (string, error) {
	_, err := os.Lstat(path)
	if err == nil {
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fmt.Errorf("%q is not a directory", path)
		}
		return canonicalPath(path)
	}
	parent := filepath.Dir(path)
	if !errors.Is(err, os.ErrNotExist) || parent == path {
		return "", err
	}
	base := filepath.Base(path)
	if runtime.GOOS == "windows" && (!filepath.IsLocal(base) || strings.TrimRight(base, ". ") != base) {
		return "", fmt.Errorf("invalid Windows directory name %q", base)
	}
	resolved, err := resolveDirectory(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, base), nil
}
