package events

import (
	"testing"

	"github.com/MERURUXD/shiki/api"
)

func TestPublishReachesOnlyOwner(t *testing.T) {
	b := NewBus()
	a1, stopA1 := b.Subscribe(1)
	a2, stopA2 := b.Subscribe(1)
	other, stopOther := b.Subscribe(2)
	defer stopA1()
	defer stopA2()
	defer stopOther()

	b.Publish(1, api.Event{Type: "job"})
	for _, ch := range []<-chan api.Event{a1, a2} {
		if ev := <-ch; ev.Type != "job" {
			t.Fatalf("got %+v", ev)
		}
	}
	select {
	case ev := <-other:
		t.Fatalf("other user got %+v", ev)
	default:
	}
}

func TestSlowSubscriberIsCutOff(t *testing.T) {
	b := NewBus()
	ch, stop := b.Subscribe(1)
	defer stop()
	for range buffer + 1 {
		b.Publish(1, api.Event{Type: "job"})
	}
	n := 0
	for range ch {
		n++
	}
	if n != buffer {
		t.Fatalf("received %d events before close, want %d", n, buffer)
	}
}

func TestStopAndClose(t *testing.T) {
	b := NewBus()
	ch, stop := b.Subscribe(1)
	stop()
	stop() // idempotent
	if _, ok := <-ch; ok {
		t.Fatal("stopped channel still open")
	}
	ch2, stop2 := b.Subscribe(1)
	defer stop2()
	b.Close()
	if _, ok := <-ch2; ok {
		t.Fatal("Close left a channel open")
	}
	ch3, stop3 := b.Subscribe(1)
	defer stop3()
	if _, ok := <-ch3; ok {
		t.Fatal("subscription after Close is open")
	}
	b.Publish(1, api.Event{}) // no panic on closed bus
}

func TestSubscribeWithCancel(t *testing.T) {
	b := NewBus()

	var manualCanceled int
	chManual, stopManual := b.SubscribeWithCancel(1, func() { manualCanceled++ })
	stopManual()
	if _, ok := <-chManual; ok {
		t.Fatal("stopped channel still open")
	}
	if manualCanceled != 0 {
		t.Fatalf("manual stop invoked cancel %d times, want 0", manualCanceled)
	}

	var evicted int
	chEvict, stopEvict := b.SubscribeWithCancel(1, func() { evicted++ })
	defer stopEvict()
	for range buffer + 1 {
		b.Publish(1, api.Event{Type: "burst"})
	}
	if evicted != 1 {
		t.Fatalf("eviction invoked cancel %d times, want 1", evicted)
	}
	for range chEvict {
	}

	var closedActive int
	chClose, stopClose := b.SubscribeWithCancel(1, func() { closedActive++ })
	defer stopClose()
	b.Close()
	if closedActive != 1 {
		t.Fatalf("Bus.Close invoked cancel %d times, want 1", closedActive)
	}
	if _, ok := <-chClose; ok {
		t.Fatal("closed channel still open")
	}

	var closedFuture int
	chFuture, stopFuture := b.SubscribeWithCancel(1, func() { closedFuture++ })
	defer stopFuture()
	if closedFuture != 1 {
		t.Fatalf("SubscribeWithCancel on closed bus invoked cancel %d times, want 1", closedFuture)
	}
	if _, ok := <-chFuture; ok {
		t.Fatal("future channel on closed bus still open")
	}
}

func TestPublishAdmins(t *testing.T) {
	b := NewBus()
	admin1, stopAdmin1 := b.SubscribeWithRole(1, true, nil)
	admin2, stopAdmin2 := b.SubscribeWithRole(2, true, nil)
	reader, stopReader := b.SubscribeWithRole(3, false, nil)
	legacy, stopLegacy := b.Subscribe(4)
	defer stopAdmin1()
	defer stopAdmin2()
	defer stopReader()
	defer stopLegacy()

	b.PublishAdmins(api.Event{Type: api.EventJob})
	for _, ch := range []<-chan api.Event{admin1, admin2} {
		select {
		case ev := <-ch:
			if ev.Type != api.EventJob {
				t.Fatalf("admin got %+v, want job event", ev)
			}
		default:
			t.Fatal("admin subscriber did not receive PublishAdmins event")
		}
	}
	for _, ch := range []<-chan api.Event{reader, legacy} {
		select {
		case ev := <-ch:
			t.Fatalf("non-admin subscriber got %+v", ev)
		default:
		}
	}

	// Slow admin subscriber is cut off and its cancel callback is invoked.
	var evicted int
	slowAdmin, stopSlow := b.SubscribeWithRole(5, true, func() { evicted++ })
	defer stopSlow()
	for range buffer + 1 {
		b.PublishAdmins(api.Event{Type: api.EventJob})
	}
	if evicted != 1 {
		t.Fatalf("slow admin eviction invoked cancel %d times, want 1", evicted)
	}
	n := 0
	for range slowAdmin {
		n++
	}
	if n != buffer {
		t.Fatalf("slow admin received %d events before close, want %d", n, buffer)
	}
	// Reader still received nothing during the admin burst.
	select {
	case ev := <-reader:
		t.Fatalf("reader received event during admin burst: %+v", ev)
	default:
	}
}
