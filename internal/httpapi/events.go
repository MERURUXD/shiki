package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
)

const (
	heartbeat              = 25 * time.Second
	eventWriteTimeout      = 5 * time.Second
	maxEventStreamsPerUser = 8
)

type eventStream struct {
	session string
	cancel  context.CancelFunc
}

// stopUserEventStreams runs after revocation commits. An empty session selects
// all sessions of the user.
func (s *server) stopUserEventStreams(user model.UserID, session string) {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	for stream := range s.eventStreams[user] {
		if session == "" || stream.session == session {
			stream.cancel()
		}
	}
}

func (s *server) registerEventStream(user model.UserID, stream *eventStream) (func(), error) {
	s.eventAdmission.RLock()
	defer s.eventAdmission.RUnlock()
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	select {
	case <-s.stopping:
		return nil, errStopping
	default:
	}
	streams := s.eventStreams[user]
	if len(streams) >= maxEventStreamsPerUser {
		return nil, &httpError{http.StatusTooManyRequests, api.CodeTooManyRequests, "too many open event streams"}
	}
	if s.eventStreams == nil {
		s.eventStreams = make(map[model.UserID]map[*eventStream]struct{})
	}
	if streams == nil {
		streams = make(map[*eventStream]struct{})
		s.eventStreams[user] = streams
	}
	streams[stream] = struct{}{}
	return func() {
		s.eventMu.Lock()
		defer s.eventMu.Unlock()
		delete(streams, stream)
		if len(streams) == 0 {
			delete(s.eventStreams, user)
		}
	}, nil
}

// events streams the user's events as server-sent events. When the stream
// ends, the client should reconnect and reload what it shows: events missed
// in between are not replayed.
func (s *server) events(w http.ResponseWriter, r *http.Request) error {
	u := currentUser(r)
	user := u.ID
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	session, _ := r.Context().Value(sessionKey{}).(string)
	leave, err := s.registerEventStream(user, &eventStream{session: session, cancel: cancel})
	if err != nil {
		return err
	}
	defer leave()

	// An auth lookup may race revocation. Register first so a stream either
	// observes the committed deletion here or is cancelled through the registry.
	if session != "" {
		exists, err := s.DB.SessionExists(ctx, user, session)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if !exists {
			return errInactiveAccessToken
		}
	}
	if pipe, ok := w.(interface {
		CloseOnContextDone(context.Context) func() bool
	}); ok {
		defer pipe.CloseOnContextDone(ctx)()
	}
	ch, stop := s.bus.SubscribeWithRole(user, u.Role == model.RoleAdmin, cancel)
	defer stop()
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	// The first comment tells the client the subscription is live.
	msg := ": ok\n\n"
	for {
		// Stop before writing a queued frame if cancellation raced with delivery.
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		if !sendEvent(w, rc, msg) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			msg = ": ping\n\n"
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			data, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			msg = "event: " + ev.Type + "\ndata: " + string(data) + "\n\n"
		}
	}
}

func sendEvent(w http.ResponseWriter, rc *http.ResponseController, msg string) bool {
	deadlineErr := rc.SetWriteDeadline(time.Now().Add(eventWriteTimeout))
	// The in-process pipe closes when the stream context ends.
	if deadlineErr != nil && !errors.Is(deadlineErr, http.ErrNotSupported) {
		return false
	}
	if _, err := io.WriteString(w, msg); err != nil || rc.Flush() != nil {
		return false
	}
	// Leave the deadline set on failure, but clear it while an open stream idles.
	return deadlineErr != nil || rc.SetWriteDeadline(time.Time{}) == nil
}
