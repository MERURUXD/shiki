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
	"time"

	"github.com/MERURUXD/shiki/internal/model"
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
	cfg    Config
	mu     sync.Mutex // one backup at a time
	cancel context.CancelFunc
	done   chan struct{}
}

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
	m := &Manager{cfg: cfg, cancel: cancel, done: make(chan struct{})}
	if cfg.Every > 0 {
		go m.schedule(ctx)
	} else {
		close(m.done)
	}
	return m, nil
}

// Close stops the schedule and waits for a backup it is making.
func (m *Manager) Close() {
	m.cancel()
	<-m.done
}

// schedule makes a backup whenever the newest scheduled one is Every old,
// so restarts do not push backups back.
func (m *Manager) schedule(ctx context.Context) {
	defer close(m.done)
	var failed time.Time
	for {
		wait := time.Duration(0)
		if last, ok := m.lastAuto(); ok {
			wait = time.Until(last.Add(m.cfg.Every))
		}
		if !failed.IsZero() {
			wait = max(wait, time.Until(failed.Add(min(m.cfg.Every, time.Hour))))
		}
		t := time.NewTimer(max(wait, 0))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		b, err := m.create(ctx, true)
		if err != nil {
			if ctx.Err() == nil {
				m.cfg.Log.Error("scheduled backup failed", "err", err)
			}
			failed = time.Now()
			continue
		}
		failed = time.Time{}
		m.cfg.Log.Info("scheduled backup made", "name", b.Name, "size", b.Size)
		if err := m.prune(); err != nil {
			m.cfg.Log.Warn("removing old backups failed", "err", err)
		}
	}
}

func (m *Manager) lastAuto() (time.Time, bool) {
	all, err := m.List()
	if err != nil {
		m.cfg.Log.Warn("listing backups failed", "err", err)
		return time.Now(), true // try again after a full period
	}
	for _, b := range all {
		if b.Auto {
			return b.CreatedAt, true
		}
	}
	return time.Time{}, false
}

// Create makes a backup now.
func (m *Manager) Create(ctx context.Context) (Backup, error) { return m.create(ctx, false) }

func (m *Manager) create(ctx context.Context, auto bool) (Backup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := "shiki-"
	if auto {
		prefix += "auto-"
	}
	name := prefix + time.Now().UTC().Format(stamp) + ".zip"
	if _, err := Write(ctx, m.cfg.Source, filepath.Join(m.cfg.Dir, name)); err != nil {
		return Backup{}, err
	}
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

// Open opens a backup for download.
func (m *Manager) Open(name string) (*os.File, Backup, error) {
	b, err := m.stat(name)
	if err != nil {
		return nil, b, err
	}
	f, err := os.Open(filepath.Join(m.cfg.Dir, name))
	return f, b, err
}

func (m *Manager) Delete(name string) error {
	if _, err := m.stat(name); err != nil {
		return err
	}
	return os.Remove(filepath.Join(m.cfg.Dir, name))
}

// prune removes scheduled backups beyond the newest Keep.
func (m *Manager) prune() error {
	all, err := m.List()
	if err != nil {
		return err
	}
	var errs []error
	kept := 0
	for _, b := range all {
		if !b.Auto {
			continue
		}
		if kept++; kept > m.cfg.Keep {
			errs = append(errs, os.Remove(filepath.Join(m.cfg.Dir, b.Name)))
		}
	}
	return errors.Join(errs...)
}
