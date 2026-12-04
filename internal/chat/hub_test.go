package chat

import (
	"fmt"
	"sync"
	"testing"

	"tnchi.com/local-chat/internal/store"
)

// drain reads everything currently buffered on s.C.
func drain(s *Subscriber) []Event {
	var out []Event
	for {
		select {
		case ev, ok := <-s.C:
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestFanOutIsPerRoom(t *testing.T) {
	h := NewHub(16)
	a := h.Subscribe("r1", store.User{ID: "a", Nickname: "alice"})
	b := h.Subscribe("r1", store.User{ID: "b", Nickname: "bob"})
	c := h.Subscribe("r2", store.User{ID: "c", Nickname: "carol"})
	drain(a)
	drain(b)
	drain(c)

	h.PublishMessage(store.Message{ID: "m1", RoomID: "r1", Text: "hi"})

	for _, s := range []*Subscriber{a, b} {
		evs := drain(s)
		if len(evs) != 1 || evs[0].Message == nil || evs[0].Message.ID != "m1" {
			t.Fatalf("subscriber %s got %+v", s.User.Nickname, evs)
		}
	}
	if evs := drain(c); len(evs) != 0 {
		t.Fatalf("other room received %+v", evs)
	}

	h.PublishRoomCreated(store.Room{ID: "r3", Name: "new"})
	for _, s := range []*Subscriber{a, b, c} {
		evs := drain(s)
		if len(evs) != 1 || evs[0].RoomCreated == nil {
			t.Fatalf("room_created not broadcast to %s: %+v", s.User.Nickname, evs)
		}
	}
}

func TestPresenceDedupAndUnsubscribe(t *testing.T) {
	h := NewHub(16)
	alice := store.User{ID: "a", Nickname: "alice"}
	a1 := h.Subscribe("r", alice)
	a2 := h.Subscribe("r", alice) // second tab
	b := h.Subscribe("r", store.User{ID: "b", Nickname: "bob"})

	if got := h.Presence("r"); len(got) != 2 || got[0].Nickname != "alice" {
		t.Fatalf("presence = %+v", got)
	}
	h.Unsubscribe(b)
	h.Unsubscribe(b) // idempotent
	for range b.C {  // terminates only if Unsubscribe closed the channel
	}
	evs := drain(a1)
	last := evs[len(evs)-1]
	if last.Presence == nil || len(last.Presence) != 1 {
		t.Fatalf("expected presence update with only alice, got %+v", last)
	}
	h.Unsubscribe(a1)
	h.Unsubscribe(a2)
	if got := h.Presence("r"); len(got) != 0 {
		t.Fatalf("presence after all left = %+v", got)
	}
}

func TestSlowConsumerDropped(t *testing.T) {
	h := NewHub(2)
	slow := h.Subscribe("r", store.User{ID: "s", Nickname: "slow"})
	// Buffer holds the initial presence event; fill and overflow it.
	for i := range 5 {
		h.PublishMessage(store.Message{ID: fmt.Sprint(i), RoomID: "r"})
	}
	n := 0
	for range slow.C { // must terminate: channel closed on drop
		n++
	}
	if n > 2 {
		t.Fatalf("read %d events from a buffer of 2", n)
	}
	if got := h.Presence("r"); len(got) != 0 {
		t.Fatalf("slow consumer still present: %+v", got)
	}
}

func TestCloseDisconnectsAll(t *testing.T) {
	h := NewHub(4)
	s := h.Subscribe("r", store.User{ID: "x"})
	h.Close()
	for range s.C {
	}
	late := h.Subscribe("r", store.User{ID: "y"})
	if _, ok := <-late.C; ok {
		t.Fatal("subscribe after Close should yield closed channel")
	}
	h.Unsubscribe(s) // no panic
}

func TestConcurrentUse(t *testing.T) {
	h := NewHub(64)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			s := h.Subscribe("r", store.User{ID: fmt.Sprint(i)})
			go func() {
				for range s.C {
				}
			}()
			for j := range 20 {
				h.PublishMessage(store.Message{ID: fmt.Sprint(i, j), RoomID: "r"})
			}
			h.Unsubscribe(s)
		})
	}
	wg.Wait()
}
