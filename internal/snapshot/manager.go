package snapshot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/schedule"
)

// Backup is an archive in the backups directory.
type Backup struct {
	Name      string
	Size      int64
	CreatedAt time.Time
	Auto      bool // made on schedule, and pruned by it
}

// Config configures a Manager.
type Config struct {
	Source
	// Dir holds the archives.
	Dir string
	// Every makes a backup on that schedule; zero makes none.
	Every time.Duration
	// Keep is how many scheduled backups to keep; older ones are removed
	// after a new one succeeds. Backups made by hand are never removed
	// by the schedule.
	Keep int
	Log  *slog.Logger
}

// Manager makes, lists and removes the server's backups and runs the
// schedule.
type Manager struct {
	cfg   Config
	sem   chan struct{} // one backup at a time
	keep  atomic.Int64
	sched *schedule.Loop

	ctx     context.Context
	cancel  context.CancelFunc
	stateMu sync.Mutex
	closed  bool
	wg      sync.WaitGroup

	failure atomic.Pointer[Failure]
}

// Failure is a backup that could not be made.
type Failure struct {
	At   time.Time
	Auto bool // on schedule
	// DamagedPlugins are the plugins whose module files have to be repaired
	// first; empty when something else went wrong.
	DamagedPlugins []string
}

// LastFailure returns why the last backup was not made, or nil if it was. It
// covers backups by hand and on schedule since the server started.
func (m *Manager) LastFailure() *Failure { return m.failure.Load() }

const stamp = "20060102-150405.000"

var nameRE = regexp.MustCompile(`^shiki-(auto-)?(\d{8}-\d{6}\.\d{3})\.zip$`)

func New(cfg Config) (*Manager, error) {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Keep <= 0 {
		cfg.Keep = 7
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	// Left by a backup cut off by a stop.
	if tmps, err := filepath.Glob(filepath.Join(cfg.Dir, ".tmp-*")); err == nil {
		for _, t := range tmps {
			os.RemoveAll(t)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:    cfg,
		sem:    make(chan struct{}, 1),
		ctx:    ctx,
		cancel: cancel,
	}
	m.keep.Store(int64(cfg.Keep))
	// The newest scheduled backup times the next, so restarts do not push
	// backups back.
	m.sched = schedule.Start(cfg.Every, m.lastAuto, m.scheduled)
	return m, nil
}

// SetSchedule changes how often backups are made, zero for never, and
// how many scheduled ones to keep. A smaller keep removes the surplus at
// once.
func (m *Manager) SetSchedule(every time.Duration, keep int) {
	if keep > 0 && int64(keep) < m.keep.Swap(int64(keep)) {
		if err := m.prune(); err != nil {
			m.cfg.Log.Warn("removing old backups failed", "err", err)
		}
	}
	m.sched.SetEvery(every)
}

// Close stops the schedule, cancels any backups in progress or waiting,
// and waits for them to finish.
func (m *Manager) Close() {
	m.stateMu.Lock()
	m.closed = true
	m.cancel()
	m.stateMu.Unlock()
	m.sched.Close()
	m.wg.Wait()
}

func (m *Manager) scheduled(ctx context.Context) error {
	b, err := m.create(ctx, true)
	if err != nil {
		if ctx.Err() == nil && m.ctx.Err() == nil {
			m.cfg.Log.Error("scheduled backup failed", "err", err)
		}
		return err
	}
	m.cfg.Log.Info("scheduled backup made", "name", b.Name, "size", b.Size)
	if err := m.prune(); err != nil {
		m.cfg.Log.Warn("removing old backups failed", "err", err)
	}
	return nil
}

func (m *Manager) lastAuto() (time.Time, bool) {
	all, err := m.List()
	if err != nil {
		m.cfg.Log.Warn("listing backups failed", "err", err)
		return time.Now(), true // try again after a full period
	}
	for _, b := range autoBackups(all) {
		if !b.CreatedAt.After(time.Now()) {
			return b.CreatedAt, true
		}
	}
	return time.Time{}, false
}

// autoBackups returns the scheduled backups in all, newest first, with
// those named after a time still to come last: they were made while the
// clock was ahead, and must neither put off the next backup nor be kept
// for ever as the newest.
func autoBackups(all []Backup) []Backup {
	now := time.Now()
	var past, future []Backup
	for _, b := range all {
		switch {
		case !b.Auto:
		case b.CreatedAt.After(now):
			future = append(future, b)
		default:
			past = append(past, b)
		}
	}
	return append(past, future...)
}

// Create makes a backup now.
func (m *Manager) Create(ctx context.Context) (Backup, error) { return m.create(ctx, false) }

func (m *Manager) create(ctx context.Context, auto bool) (Backup, error) {
	m.stateMu.Lock()
	if m.closed {
		m.stateMu.Unlock()
		return Backup{}, m.ctx.Err()
	}
	m.wg.Add(1)
	m.stateMu.Unlock()
	defer m.wg.Done()

	runCtx, stop := context.WithCancel(ctx)
	stopAfter := context.AfterFunc(m.ctx, stop)
	defer func() {
		stopAfter()
		stop()
	}()

	select {
	case <-runCtx.Done():
		return Backup{}, runCtx.Err()
	default:
	}
	if err := m.ctx.Err(); err != nil {
		return Backup{}, err
	}

	select {
	case m.sem <- struct{}{}:
	case <-runCtx.Done():
		return Backup{}, runCtx.Err()
	}
	defer func() { <-m.sem }()

	if err := runCtx.Err(); err != nil {
		return Backup{}, err
	}
	if err := m.ctx.Err(); err != nil {
		return Backup{}, err
	}

	prefix := "shiki-"
	if auto {
		prefix += "auto-"
	}
	name := prefix + time.Now().UTC().Format(stamp) + ".zip"
	if _, err := Write(runCtx, m.cfg.Source, filepath.Join(m.cfg.Dir, name)); err != nil {
		// One given up, by its caller or a stopping server, says nothing
		// about the next.
		if runCtx.Err() == nil && m.ctx.Err() == nil {
			f := &Failure{At: time.Now().UTC(), Auto: auto}
			if damaged := (*DamagedPluginsError)(nil); errors.As(err, &damaged) {
				f.DamagedPlugins = damaged.IDs
				m.cfg.Log.Error("plugin modules are missing or damaged", "plugins", damaged.IDs, "err", damaged.Err)
			}
			m.failure.Store(f)
		}
		return Backup{}, err
	}
	m.failure.Store(nil)
	return m.stat(name)
}

func (m *Manager) stat(name string) (Backup, error) {
	sm := nameRE.FindStringSubmatch(name)
	if sm == nil {
		return Backup{}, fmt.Errorf("%w: no backup %q", model.ErrNotFound, name)
	}
	info, err := os.Stat(filepath.Join(m.cfg.Dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return Backup{}, fmt.Errorf("%w: no backup %q", model.ErrNotFound, name)
	}
	if err != nil {
		return Backup{}, err
	}
	at, _ := time.Parse(stamp, sm[2])
	return Backup{Name: name, Size: info.Size(), CreatedAt: at, Auto: sm[1] != ""}, nil
}

// List returns the backups, newest first. Files that are not backups are
// left alone and not listed.
func (m *Manager) List() ([]Backup, error) {
	entries, err := os.ReadDir(m.cfg.Dir)
	if err != nil {
		return nil, err
	}
	var out []Backup
	for _, e := range entries {
		if !e.Type().IsRegular() || !nameRE.MatchString(e.Name()) {
			continue
		}
		b, err := m.stat(e.Name())
		if err != nil {
			continue // removed meanwhile
		}
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b Backup) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

// Open opens a backup for download. The backup can still be deleted or
// pruned meanwhile; its file goes once the download closes it.
func (m *Manager) Open(name string) (*os.File, Backup, error) {
	b, err := m.stat(name)
	if err != nil {
		return nil, b, err
	}
	f, err := openShared(filepath.Join(m.cfg.Dir, name))
	return f, b, err
}

func (m *Manager) Delete(name string) error {
	if _, err := m.stat(name); err != nil {
		return err
	}
	return os.Remove(filepath.Join(m.cfg.Dir, name))
}

// prune removes scheduled backups beyond the newest keep.
func (m *Manager) prune() error {
	all, err := m.List()
	if err != nil {
		return err
	}
	keep := int(m.keep.Load())
	var errs []error
	kept := 0
	for _, b := range autoBackups(all) {
		if kept++; kept > keep {
			// Another prune may have got there first.
			if err := os.Remove(filepath.Join(m.cfg.Dir, b.Name)); !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
