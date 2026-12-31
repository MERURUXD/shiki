package sources

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// VerifyReport is the outcome of VerifyDownloads.
type VerifyReport struct {
	Checked  int
	Requeued int // damaged, queued to download again
	// Kept lists damaged downloads left as they are: the source no longer
	// lists the chapter, so the file is all there is.
	Kept []model.ChapterID
	// Unreadable counts files that could not be read for another reason,
	// such as being in use, and are left alone.
	Unreadable int
}

// errDamaged marks a download whose file is missing or whose archive is
// broken: not a zip, a bad checksum, or other pages than recorded.
var errDamaged = errors.New("damaged download")

// VerifyDownloads reads every finished download through and queues the
// damaged ones to download again, removing their files. A read failure
// that does not show the file is damaged leaves it alone, since a file
// that is only in use is still good. It fails with model.ErrConflict while
// downloads are held for missing files.
func (m *Manager) VerifyDownloads(ctx context.Context, progress func(done, total int)) (VerifyReport, error) {
	var rep VerifyReport
	if err := m.downloadsEnabled(); err != nil {
		return rep, err
	}
	if err := m.checkDownloadsDir(ctx); err != nil {
		return rep, err
	}
	list, err := m.cfg.DB.Downloads(ctx, store.DownloadDone)
	if err != nil {
		return rep, err
	}
	seenManga := map[model.MangaID]struct{}{}
	defer func() {
		if rep.Requeued == 0 {
			return
		}
		m.queueChanged()
		if len(seenManga) > 0 {
			m.mangaChanged(slices.Sorted(maps.Keys(seenManga)))
		}
	}()
	for i, d := range list {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		progress(i, len(list))
		rep.Checked++
		err := m.checkArchive(d)
		switch {
		case err == nil:
		case errors.Is(err, errDamaged):
			// The volume may have gone away since the last file.
			if err := m.checkDownloadsDir(ctx); err != nil {
				return rep, err
			}
			m.log.Warn("damaged download", "chapter", d.ChapterID, "err", err)
			ok, err := m.requeueDamaged(ctx, d)
			if err != nil {
				return rep, err
			}
			if ok {
				rep.Requeued++
				seenManga[d.MangaID] = struct{}{}
			} else {
				rep.Kept = append(rep.Kept, d.ChapterID)
			}
		default:
			m.log.Warn("cannot read download to check it", "chapter", d.ChapterID, "err", err)
			rep.Unreadable++
		}
	}
	progress(len(list), len(list))
	return rep, nil
}

func (m *Manager) requeueDamaged(ctx context.Context, d store.Download) (bool, error) {
	m.dl.measure.Lock()
	defer m.dl.measure.Unlock()
	var ok bool
	var err error
	func() {
		m.dl.transitionMu.Lock()
		defer m.dl.transitionMu.Unlock()
		ok, err = m.cfg.DB.RequeueDamagedDownload(ctx, d.ChapterID, d.File)
		if ok {
			m.invalidateDownloadReports([]model.ChapterID{d.ChapterID})
		}
	}()
	if ok {
		m.removeFile(d)
	}
	return ok, err
}

// checkArchive reads every page of a download, which checks each page's
// CRC. It wraps errDamaged when the file is shown to be broken.
func (m *Manager) checkArchive(d store.Download) error {
	f, err := os.Open(filepath.Join(m.dl.dir, d.File))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: file is gone", errDamaged)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// Any failure of the archive is the content's fault, whatever form
	// the zip and flate readers give it (a bad format, checksum, deflate
	// stream, or an entry past the end), unless reading the file itself
	// failed: then the file may be fine, only out of reach for now.
	file := &readErrors{r: f}
	damaged := func(err error) error {
		if file.err != nil {
			return file.err
		}
		return fmt.Errorf("%w: %w", errDamaged, err)
	}
	zr, err := zip.NewReader(file, info.Size())
	if err != nil {
		return damaged(err)
	}
	if len(zr.File) != d.Pages {
		return fmt.Errorf("%w: %d pages, %d recorded", errDamaged, len(zr.File), d.Pages)
	}
	for i, e := range zr.File {
		if e.UncompressedSize64 == 0 {
			return fmt.Errorf("%w: page %d is empty", errDamaged, i+1)
		}
		if e.UncompressedSize64 > maxImage {
			return fmt.Errorf("%w: page %d is too large", errDamaged, i+1)
		}
		rc, err := e.Open()
		if err != nil {
			return damaged(err)
		}
		var head headDiscard
		total, err := io.Copy(&head, io.LimitReader(rc, maxImage+1))
		closeErr := rc.Close()
		if err != nil {
			return damaged(err)
		}
		if closeErr != nil {
			return damaged(closeErr)
		}
		if file.err != nil {
			return file.err
		}
		if total == 0 {
			return fmt.Errorf("%w: page %d is empty", errDamaged, i+1)
		}
		if total > maxImage {
			return fmt.Errorf("%w: page %d is too large", errDamaged, i+1)
		}
		if uint64(total) != e.UncompressedSize64 {
			return fmt.Errorf("%w: page %d size mismatch (%d != %d)", errDamaged, i+1, total, e.UncompressedSize64)
		}
		if archiveEntryImageType(e, head.buf[:head.n]) == "" {
			return fmt.Errorf("%w: page %d is not an image", errDamaged, i+1)
		}
	}
	return nil
}

// headDiscard keeps up to the first 512 bytes written and discards the rest,
// so checkArchive can sniff the image type while streaming the whole entry
// through io.Copy without losing underlying zip truncation errors.
type headDiscard struct {
	buf [512]byte
	n   int
}

func (w *headDiscard) Write(p []byte) (int, error) {
	if w.n < len(w.buf) {
		w.n += copy(w.buf[w.n:], p)
	}
	return len(p), nil
}

// readErrors keeps the first error reading the file gave, other than
// reaching its end, which only a damaged archive asks to read past.
type readErrors struct {
	r   io.ReaderAt
	err error
}

func (r *readErrors) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.r.ReadAt(p, off)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}
