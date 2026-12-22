// Package events fans server events out to each user's live subscribers.
package events

import (
	"context"
	"sync"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
)

// buffer is how many events a subscriber may lag behind before it is cut
// off. A cut-off subscriber sees its channel close and should reconnect and
// reload state, rather than silently miss events.
const buffer = 64

type Bus struct {
	mu     sync.Mutex
	subs   map[*sub]struct{}
	closed bool
}

type sub struct {
	user    model.UserID
	admin   bool
	ch      chan api.Event
	onClose context.CancelFunc
}

func NewBus() *Bus { return &Bus{subs: map[*sub]struct{}{}} }

// Subscribe returns the user's event stream and a function that ends it.
func (b *Bus) Subscribe(user model.UserID) (<-chan api.Event, func()) {
	return b.SubscribeWithCancel(user, nil)
}

// SubscribeWithCancel is like Subscribe, and calls cancel when the bus cuts
// off the subscriber or closes. Caller-initiated unsubscribes via the returned
// stop function do not call cancel.
func (b *Bus) SubscribeWithCancel(user model.UserID, cancel context.CancelFunc) (<-chan api.Event, func()) {
	return b.SubscribeWithRole(user, false, cancel)
}

// SubscribeWithRole is like SubscribeWithCancel and marks whether the
// subscriber receives admin-only events sent via PublishAdmins.
func (b *Bus) SubscribeWithRole(user model.UserID, admin bool, cancel context.CancelFunc) (<-chan api.Event, func()) {
	s := &sub{user: user, admin: admin, ch: make(chan api.Event, buffer), onClose: cancel}
	b.mu.Lock()
	closed := b.closed
	if closed {
		close(s.ch)
	} else {
		b.subs[s] = struct{}{}
	}
	b.mu.Unlock()
	if closed && cancel != nil {
		cancel()
	}
	return s.ch, func() { b.drop(s) }
}

func (b *Bus) drop(s *sub) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.subs[s]; ok {
		delete(b.subs, s)
		close(s.ch)
	}
}

// Publish sends ev to the user's subscribers without blocking.
func (b *Bus) Publish(user model.UserID, ev api.Event) {
	b.send(ev, func(s *sub) bool { return s.user == user })
}

// Broadcast sends ev to every subscriber without blocking, for events
// about shared data.
func (b *Bus) Broadcast(ev api.Event) {
	b.send(ev, func(*sub) bool { return true })
}

// PublishAdmins sends ev to every admin subscriber without blocking, for
// events about shared admin maintenance tasks.
func (b *Bus) PublishAdmins(ev api.Event) {
	b.send(ev, func(s *sub) bool { return s.admin })
}

func (b *Bus) send(ev api.Event, to func(*sub) bool) {
	var evicted []context.CancelFunc
	b.mu.Lock()
	for s := range b.subs {
		if !to(s) {
			continue
		}
		select {
		case s.ch <- ev:
		default:
			delete(b.subs, s)
			close(s.ch)
			if s.onClose != nil {
				evicted = append(evicted, s.onClose)
			}
		}
	}
	b.mu.Unlock()
	for _, cancel := range evicted {
		cancel()
	}
}

// Close ends every subscription, present and future.
func (b *Bus) Close() {
	var callbacks []context.CancelFunc
	b.mu.Lock()
	b.closed = true
	for s := range b.subs {
		delete(b.subs, s)
		close(s.ch)
		if s.onClose != nil {
			callbacks = append(callbacks, s.onClose)
		}
	}
	b.mu.Unlock()
	for _, cancel := range callbacks {
		cancel()
	}
}
