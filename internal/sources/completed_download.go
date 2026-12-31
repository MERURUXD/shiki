package sources

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/MERURUXD/shiki/internal/images"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

var (
	// ErrDownloadChanged requires a new selection. Temporary disk failures
	// leave a matching task available for retry.
	ErrDownloadChanged = fmt.Errorf("%w: completed download changed", model.ErrConflict)
	// ErrDownloadUnreadable is specific to one file on a mounted volume.
	ErrDownloadUnreadable = fmt.Errorf("%w: cannot read completed download", model.ErrUnavailable)
)

const downloadFingerprintSize = 16

// DownloadSnapshot identifies both the committed file and its ZIP directory.
// A repair keeps the task ID, so check the file identity before opening it.
type DownloadSnapshot [2 * downloadFingerprintSize]byte

type completedArchive struct {
	download store.Download
	file     *os.File
	entries  []*zip.File
	snapshot DownloadSnapshot
}

// CompletedDownloadPages pins the page list to the archive, even if a
// subsequent repair completes under the same task ID.
func (m *Manager) CompletedDownloadPages(ctx context.Context, task store.DownloadTask) (int, DownloadSnapshot, error) {
	a, err := m.openCompletedDownload(ctx, task, nil)
	if err != nil {
		return 0, DownloadSnapshot{}, err
	}
	defer a.file.Close()
	return len(a.entries), a.snapshot, nil
}

// CompletedDownloadPage reads from the same open file used to check the
// snapshot. A failed transfer must never fall back to the reader cache or site.
func (m *Manager) CompletedDownloadPage(ctx context.Context, task store.DownloadTask, index int, snapshot DownloadSnapshot) (*images.Image, error) {
	a, err := m.openCompletedDownload(ctx, task, &snapshot)
	if err != nil {
		return nil, err
	}
	defer a.file.Close()
	if a.snapshot != snapshot {
		return nil, ErrDownloadChanged
	}
	if index < 0 || index >= len(a.entries) {
		return nil, model.ErrNotFound
	}
	im, err := readDownloadedPage(a.download, a.entries, index)
	if err != nil {
		return nil, ErrDownloadUnreadable
	}
	return im, nil
}

func (m *Manager) openCompletedDownload(ctx context.Context, task store.DownloadTask, expected *DownloadSnapshot) (*completedArchive, error) {
	d, err := m.cfg.DB.Download(ctx, task.Chapter)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return nil, err
	}
	if d.State != store.DownloadDone || d.TaskID != task.TaskID {
		return nil, ErrDownloadChanged
	}
	var snapshot DownloadSnapshot
	fileID := sha256.Sum256([]byte(fmt.Sprintf("%d:%q:%q:%d", d.ChapterID, d.TaskID, d.File, d.CompletedAt.UnixMilli())))
	copy(snapshot[:downloadFingerprintSize], fileID[:])
	if expected != nil && !bytes.Equal(expected[:downloadFingerprintSize], snapshot[:downloadFingerprintSize]) {
		return nil, ErrDownloadChanged
	}
	if err := m.CheckDownloadVolume(ctx); err != nil {
		return nil, err
	}
	if m.dl.dir == "" || !filepath.IsLocal(d.File) || filepath.Base(d.File) != d.File || d.Pages <= 0 {
		return nil, ErrDownloadUnreadable
	}
	info, err := os.Lstat(filepath.Join(m.dl.dir, d.File))
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrDownloadUnreadable
	}
	f, err := os.OpenInRoot(m.dl.dir, d.File)
	if err != nil {
		return nil, ErrDownloadUnreadable
	}
	stat, err := f.Stat()
	if err != nil || !os.SameFile(info, stat) || d.Size > 0 && stat.Size() != d.Size {
		f.Close()
		return nil, ErrDownloadUnreadable
	}
	zr, err := zip.NewReader(f, stat.Size())
	if err != nil || len(zr.File) != d.Pages {
		f.Close()
		return nil, ErrDownloadUnreadable
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d:%d", stat.Size(), stat.ModTime().UnixNano())
	for _, e := range zr.File {
		if e.UncompressedSize64 == 0 || e.UncompressedSize64 > maxImage {
			f.Close()
			return nil, ErrDownloadUnreadable
		}
		fmt.Fprintf(h, "/%d:%d", e.CRC32, e.UncompressedSize64)
	}
	copy(snapshot[downloadFingerprintSize:], h.Sum(nil))
	return &completedArchive{download: d, file: f, entries: zr.File, snapshot: snapshot}, nil
}
