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
