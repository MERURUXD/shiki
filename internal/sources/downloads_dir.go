package sources

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/datadir"
	"github.com/MERURUXD/shiki/internal/fsutil"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// The downloads directory may be a volume of its own, and then an empty
// directory stands in its place while the volume is not mounted. Taking
// that for the real one would forget every download, and the next start
// with the volume back would sweep their files as leftovers.
//
// So the directory carries a marker holding the time Shiki last claimed it,
// which the database records too. Every start claims it anew: a copy of the
// marker left under a mount point, by moving downloads to a volume, is then
// stale. While finished downloads are recorded, a directory with neither the
// current marker nor any of their files is not claimed. Instead downloads
// are held: rows and files stay as they are and nothing downloads until the
// files are back or an admin confirms that they are gone.
const (
	downloadsMarker = ".shiki-downloads"
	// downloadsClaim names the claim among the database's task runs.
	downloadsClaim = "downloads.claim"
)

var errDownloadsMissing = fmt.Errorf("%w: none of the downloaded files are in the downloads directory; "+
	"mount its volume and resume downloads or restart Shiki, or confirm that the files are gone", model.ErrConflict)

// DownloadsMissing reports whether downloads are held because the files of
// all finished ones are missing.
func (m *Manager) DownloadsMissing() bool {
	m.dl.mu.Lock()
	defer m.dl.mu.Unlock()
	return m.dl.missing
}

func (m *Manager) setMissing(missing bool) bool {
	m.dl.mu.Lock()
	changed := m.dl.missing != missing
	m.dl.missing = missing
	if missing {
		for _, cancel := range m.dl.running {
			cancel()
		}
	}
	m.dl.mu.Unlock()
	return changed
}

// holdChanged tells that a hold began or ended. Call it without dl.claim:
// the function told takes a lock that ResumeDownloads is called under.
func (m *Manager) holdChanged() {
	m.dl.mu.Lock()
	fn := m.dl.changed
	m.dl.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// checkDownloadsDir returns errDownloadsMissing, holding downloads, when the
// downloads directory does not look like the one the finished downloads are
// in. The volume can also go away while Shiki runs, so this comes before
// anything that writes to the directory or takes a missing file for lost.
func (m *Manager) checkDownloadsDir(ctx context.Context) error {
	if m.DownloadsMissing() {
		return errDownloadsMissing
	}
	changed, err := m.checkClaim(ctx)
	if changed {
		m.holdChanged()
	}
	return err
}

func (m *Manager) checkClaim(ctx context.Context) (bool, error) {
	m.dl.claim.Lock()
	defer m.dl.claim.Unlock()
	return m.checkClaimLocked(ctx)
}

func (m *Manager) checkClaimLocked(ctx context.Context) (bool, error) {
	if m.DownloadsMissing() {
		return false, errDownloadsMissing
	}
	hasMarker, err := m.hasCurrentMarker(ctx)
	if err != nil {
		return false, err
	}
	if hasMarker {
		return false, nil
	}
	gone, _, err := m.checkDoneFiles(ctx)
	if err != nil {
		return false, err
	}
	if gone {
		m.log.Error("none of the downloaded files are in the downloads directory; is its volume mounted? Keeping the records and holding downloads", "dir", m.dl.dir)
		return m.setMissing(true), errDownloadsMissing
	}
	return false, m.claimDownloadsDir(ctx)
}

func (m *Manager) hasCurrentMarker(ctx context.Context) (bool, error) {
	at, claimed, err := m.cfg.DB.TaskRun(ctx, downloadsClaim)
	if err != nil || !claimed {
		return false, err
	}
	b, err := os.ReadFile(filepath.Join(m.dl.dir, downloadsMarker))
	if err != nil {
		return false, nil
	}
	return strings.TrimSpace(string(b)) == strconv.FormatInt(at.UnixMilli(), 10), nil
}

// checkDoneFiles inspects finished downloads on disk. gone is true when there
// are finished downloads and every one of their files is missing (a file that
// cannot be checked is not gone). found is true when at least one finished
// download file is confirmed present on disk.
func (m *Manager) checkDoneFiles(ctx context.Context) (gone, found bool, err error) {
	done, err := m.cfg.DB.Downloads(ctx, store.DownloadDone)
	if err != nil {
		return false, false, err
	}
	if len(done) == 0 {
		return false, false, nil
	}
	allGone := true
	for _, d := range done {
		err := m.statDownloadFile(d.File)
		if err == nil {
			return false, true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			allGone = false
		}
	}
	return allGone, false, nil
}

func (m *Manager) statDownloadFile(file string) error {
	stat := m.dl.statFile
	if stat == nil {
		stat = os.Stat
	}
	_, err := stat(filepath.Join(m.dl.dir, file))
	return err
}

// DownloadFileAvailable checks size and read access without unpacking the archive.
// Never delete, requeue or forget a download because of a read-side failure.
func (m *Manager) DownloadFileAvailable(file string, size int64) bool {
	if m.dl.dir == "" || !filepath.IsLocal(file) {
		return false
	}
	path := filepath.Join(m.dl.dir, file)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || size > 0 && info.Size() != size {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	return f.Close() == nil
}

// CheckDownloadVolume detects an unmount even if the downloader is idle.
// The usual resume action rechecks the volume and lifts the hold.
func (m *Manager) CheckDownloadVolume(ctx context.Context) error {
	if m.dl.dir == "" {
		return nil
	}
	return m.checkDownloadsDir(ctx)
}

func (m *Manager) downloadFileGone(file string) bool {
	return errors.Is(m.statDownloadFile(file), fs.ErrNotExist)
}

func (m *Manager) fileGone(d store.Download) bool {
	return m.downloadFileGone(d.File)
}

func (m *Manager) missingOrphans(ctx context.Context) ([]string, error) {
	orphans, err := m.cfg.DB.DownloadOrphans(ctx)
	if err != nil {
		return nil, err
	}
	var lost []string
	for file := range orphans {
		if m.downloadFileGone(file) {
			lost = append(lost, file)
		}
	}
	return lost, nil
}

// claimDownloadsDir marks the directory as the one downloads are in. The
// database goes first: if the marker cannot be written, no directory has a
// current one, which at worst holds downloads that need not be.
func (m *Manager) claimDownloadsDir(ctx context.Context) error {
	at := time.UnixMilli(time.Now().UnixMilli())
	last, ok, err := m.cfg.DB.TaskRun(ctx, downloadsClaim)
	if err != nil {
		return err
	}
	if ok && !at.After(last) {
		at = last.Add(time.Millisecond)
	}
	if err := m.cfg.DB.SetTaskRun(ctx, downloadsClaim, at); err != nil {
		return err
	}
	marker := strconv.FormatInt(at.UnixMilli(), 10) + "\n"
	if err := fsutil.WriteFileAtomic(filepath.Join(m.dl.dir, downloadsMarker), []byte(marker), 0o600); err != nil {
		m.log.Warn("marking the downloads directory failed", "err", err)
	}
	return nil
}

// openDownloadsDir is checkDownloadsDir for a start. After a restore of a
// server backup, which holds no downloads, missing files are expected.
func (m *Manager) openDownloadsDir(ctx context.Context) error {
	if _, err := os.Lstat(m.restoredFlag()); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := m.checkDownloadsDir(ctx); err != nil {
			return err
		}
	}
	return m.claimDownloadsDir(ctx)
}

func (m *Manager) restoredFlag() string {
	return filepath.Join(filepath.Dir(m.dl.dir), datadir.DownloadsRestoredFile)
}

// recheckDownloadsDir ends the hold if any of the files is back. It forgets
// no finished download and removes no file, and only clears stale orphan
// ledger rows when the directory is confirmed to be the real downloads volume
// (either a finished download file is present on disk or the current marker
// matches).
func (m *Manager) recheckDownloadsDir(ctx context.Context) error {
	m.dl.claim.Lock()
	defer m.dl.claim.Unlock()
	if !m.DownloadsMissing() {
		return nil
	}
	gone, found, err := m.checkDoneFiles(ctx)
	if err != nil {
		return err
	}
	if gone {
		return errDownloadsMissing
	}
	confirmedVolume := found
	if !confirmedVolume {
		confirmedVolume, err = m.hasCurrentMarker(ctx)
		if err != nil {
			return err
		}
	}
	if confirmedVolume {
		lostOrphans, err := m.missingOrphans(ctx)
		if err != nil {
			return err
		}
		if err := m.cfg.DB.ClearDownloadOrphans(ctx, lostOrphans); err != nil {
			return err
		}
	}
	if err := m.claimDownloadsDir(ctx); err != nil {
		return err
	}
	m.setMissing(false) // the caller reports the new state
	return nil
}

// ForgetMissingDownloads ends the hold once an admin has confirmed that the
// files are gone: it forgets the finished downloads and orphan ledger entries
// whose files are missing and returns how many downloads were forgotten, with
// their manga. Without a hold it does nothing. It removes no file.
func (m *Manager) ForgetMissingDownloads(ctx context.Context) (int, []model.MangaID, error) {
	if err := m.downloadsEnabled(); err != nil {
		return 0, nil, err
	}
	gone, err := m.forgetMissing(ctx)
	if err != nil || gone == nil {
		return 0, nil, err
	}
	m.holdChanged()
	ids := make([]model.ChapterID, len(gone))
	for i, d := range gone {
		ids[i] = d.ChapterID
	}
	m.reportReloadFor(ids)
	m.wakeDownloads()
	return len(gone), downloadedMangaIDs(gone), nil
}

// forgetMissing returns the forgotten downloads, or nil without a hold.
func (m *Manager) forgetMissing(ctx context.Context) ([]store.Download, error) {
	m.dl.claim.Lock()
	defer m.dl.claim.Unlock()
	if !m.DownloadsMissing() {
		return nil, nil
	}
	done, err := m.cfg.DB.Downloads(ctx, store.DownloadDone)
	if err != nil {
		return nil, err
	}
	var lost []model.ChapterID
	for _, d := range done {
		if m.fileGone(d) {
			lost = append(lost, d.ChapterID)
		}
	}
	lostOrphans, err := m.missingOrphans(ctx)
	if err != nil {
		return nil, err
	}
	var gone []store.Download
	func() {
		m.dl.transitionMu.Lock()
		defer m.dl.transitionMu.Unlock()
		gone, err = m.cfg.DB.ForgetMissingDownloads(ctx, lost, lostOrphans)
		if err == nil && len(gone) > 0 {
			ids := make([]model.ChapterID, len(gone))
			for i, d := range gone {
				ids[i] = d.ChapterID
			}
			m.invalidateDownloadReports(ids)
		}
	}()
	if err != nil {
		return nil, err
	}
	// The rows are gone, so the rest must not fail with the request.
	if err := m.claimDownloadsDir(m.ctx); err != nil {
		m.log.Warn("claiming the downloads directory failed", "err", err)
	}
	m.log.Info("forgot downloads whose files are gone", "count", len(gone), "orphans", len(lostOrphans))
	m.setMissing(false)
	return append([]store.Download{}, gone...), nil
}
