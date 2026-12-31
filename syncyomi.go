package shiki

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/netproxy"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/syncyomi"
)

// SyncYomiConfig is supplied per call. The embedding host owns credential
// storage. Set Confirm only after the user agrees to share this library
// and its reading history with the selected service and key.
type SyncYomiConfig struct {
	URL     string
	Token   string `json:"-"`
	Confirm bool
}

type SyncYomiCoverage struct{ Manga, Skipped, Categories int }

type syncYomiHost struct {
	user   model.UserID
	cancel context.CancelFunc // protected by Server.gate
}

var (
	ErrSyncYomiConsent = store.ErrSyncConsent
	ErrSyncYomiBusy    = errors.New("syncyomi: already running")
	errSyncUnavailable = errors.New("syncyomi: requires a running embedded server")
)

func syncStorageError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrSyncYomiConsent) {
		return ErrSyncYomiConsent
	}
	return errors.New("syncyomi: local transaction failed")
}

// PreviewSyncYomi counts mapped and skipped personal manga without contacting a server.
func (s *Server) PreviewSyncYomi(ctx context.Context) (SyncYomiCoverage, error) {
	if s.syncHost.user == 0 || !s.enter() {
		return SyncYomiCoverage{}, errSyncUnavailable
	}
	defer s.inFlight.Done()
	m, n, c, err := s.db.SyncCoverage(ctx, s.syncHost.user)
	if err != nil {
		return SyncYomiCoverage{}, syncStorageError(ctx, err)
	}
	return SyncYomiCoverage{Manga: m, Skipped: n, Categories: c}, nil
}

// SyncYomi runs a single v2 exchange. Cancel ctx to stop. The optional
// callback runs synchronously and receives only phase names.
func (s *Server) SyncYomi(ctx context.Context, cfg SyncYomiConfig, progress func(string)) error {
	s.gate.Lock()
	uid := s.syncHost.user
	if uid == 0 || s.draining {
		s.gate.Unlock()
		return errSyncUnavailable
	}
	if s.syncHost.cancel != nil {
		s.gate.Unlock()
		return ErrSyncYomiBusy
	}
	ctx, cancel := context.WithCancel(ctx)
	s.syncHost.cancel = cancel
	s.inFlight.Add(1)
	s.gate.Unlock()
	defer func() {
		cancel()
		s.gate.Lock()
		s.syncHost.cancel = nil
		s.gate.Unlock()
		s.inFlight.Done()
	}()
	if progress == nil {
		progress = func(string) {}
	}
	base, err := syncyomi.NormalizeURL(cfg.URL)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return errors.New("syncyomi: missing key")
	}
	scope := sha256.Sum256([]byte(base + "\x00" + token))
	device, err := s.db.SyncDevice(ctx, uid, scope[:], cfg.Confirm)
	if err != nil {
		return syncStorageError(ctx, err)
	}
	client := syncyomi.Client{URL: base, Token: token, Device: device, Transport: s.outbound}
	// HTTP is allowed only on loopback. Never let a proxy resolve a
	// local address or receive the unencrypted token.
	if strings.HasPrefix(base, "http://") {
		direct := (*netproxy.Proxy)(nil).Transport()
		defer direct.CloseIdleConnections()
		client.Transport = direct
	}
	progress("probe")
	if err = client.Probe(ctx); err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		progress("prepare")
		round, err := s.db.PrepareSync(ctx, uid, scope[:])
		if err != nil {
			if errors.Is(err, store.ErrSyncConflict) && attempt == 0 {
				continue
			}
			return syncStorageError(ctx, err)
		}
		progress("merge")
		res, err := client.Merge(ctx, round.Request)
		if err != nil {
			return err
		}
		if res.FullRequested {
			continue
		}
		progress("apply")
		if err = s.db.CommitSync(ctx, round, res); err != nil {
			if errors.Is(err, store.ErrSyncConflict) && attempt == 0 {
				continue
			}
			return syncStorageError(ctx, err)
		}
		s.api.SyncApplied(uid)
		return nil
	}
	return errors.New("syncyomi: server still requests full sync")
}
