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
