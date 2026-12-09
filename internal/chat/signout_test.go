package chat

import (
	"testing"

	"tnchi.com/local-chat/internal/store"
)

func TestSignOutClosesOnlyThatUsersSubscriptions(t *testing.T) {
	h := NewHub(16)
	alice := store.User{ID: "a", Nickname: "alice"}
	bob := store.User{ID: "b", Nickname: "bob"}
	a1 := h.Subscribe("r1", alice)
	a2 := h.Subscribe("r2", alice)
	b1 := h.Subscribe("r1", bob)
	drain(a1)
	drain(a2)
	drain(b1)

	if got := h.Online(); len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" {
		t.Fatalf("Online = %+v", got)
	}

	h.SignOut("a", "bye")

	for _, s := range []*Subscriber{a1, a2} {
		evs := drain(s)
		if len(evs) != 1 || evs[0].SignedOut == nil || evs[0].SignedOut.Reason != "bye" {
			t.Fatalf("signed-out subscriber got %+v", evs)
		}
		if _, ok := <-s.C; ok {
			t.Fatal("channel must be closed after SignedOut")
		}
	}
	evs := drain(b1)
	if len(evs) != 1 || len(evs[0].Presence) != 1 || evs[0].Presence[0].ID != "b" {
		t.Fatalf("bob should see presence without alice, got %+v", evs)
	}
	if got := h.Online(); len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("Online after sign-out = %+v", got)
	}
	h.Unsubscribe(a1) // already removed: must be a no-op
}

func TestEndSessionClosesOnlyThatSession(t *testing.T) {
	h := NewHub(16)
	alice := store.User{ID: "a", Nickname: "alice"}
	phone := h.SubscribeSession("r", alice, "s1")
	laptop := h.SubscribeSession("r", alice, "s2")
	anon := h.Subscribe("r", alice) // no session recorded
	drain(phone)
	drain(laptop)
	drain(anon)

	h.EndSession("", "ignored") // must not match subscribers without a session
	if evs := drain(anon); len(evs) != 0 {
		t.Fatalf("empty session matched: %+v", evs)
	}

	h.EndSession("s1", "bye")
	evs := drain(phone)
	if len(evs) != 1 || evs[0].SignedOut == nil {
		t.Fatalf("phone got %+v", evs)
	}
	if _, ok := <-phone.C; ok {
		t.Fatal("phone channel must be closed")
	}
	for _, s := range []*Subscriber{laptop, anon} {
		for _, ev := range drain(s) {
			if ev.SignedOut != nil {
				t.Fatalf("other session signed out: %+v", ev)
			}
		}
	}
}

func TestSignOutWithFullBufferStillCloses(t *testing.T) {
	h := NewHub(1)
	s := h.Subscribe("r", store.User{ID: "a"}) // presence fills the buffer
	h.SignOut("a", "bye")
	evs := drain(s)
	if len(evs) != 1 || evs[0].Presence == nil {
		t.Fatalf("want only the buffered presence, got %+v", evs)
	}
	if _, ok := <-s.C; ok {
		t.Fatal("channel must be closed")
	}
}

func TestDeleteRoomClosesThatRoomAndNotifiesOthers(t *testing.T) {
	h := NewHub(16)
	alice := store.User{ID: "a", Nickname: "alice"}
	bob := store.User{ID: "b", Nickname: "bob"}
	inGone1 := h.Subscribe("gone", alice)
	inGone2 := h.Subscribe("gone", bob)
	elsewhere := h.Subscribe("other", bob)
	for _, s := range []*Subscriber{inGone1, inGone2, elsewhere} {
		drain(s)
	}

	h.DeleteRoom("gone")

	for _, s := range []*Subscriber{inGone1, inGone2} {
		evs := drain(s)
		if len(evs) != 1 || evs[0].RoomDeleted == nil || evs[0].RoomDeleted.RoomID != "gone" {
			t.Fatalf("subscriber of the deleted room got %+v", evs)
		}
		if _, ok := <-s.C; ok {
			t.Fatal("channel must be closed after RoomDeleted")
		}
	}
	evs := drain(elsewhere)
	if len(evs) != 1 || evs[0].RoomDeleted == nil || evs[0].RoomDeleted.RoomID != "gone" {
		t.Fatalf("subscriber of another room got %+v", evs)
	}
	if got := h.Presence("gone"); len(got) != 0 {
		t.Fatalf("presence of deleted room = %+v", got)
	}
	if got := h.Online(); len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("Online = %+v", got)
	}
	h.Unsubscribe(inGone1) // already removed: must be a no-op
	h.DeleteRoom("nobody-here")
	if evs := drain(elsewhere); len(evs) != 1 || evs[0].RoomDeleted.RoomID != "nobody-here" {
		t.Fatalf("delete of an unwatched room: %+v", evs)
	}
}

func TestDeleteRoomWithFullBufferStillCloses(t *testing.T) {
	h := NewHub(1)
	s := h.Subscribe("r", store.User{ID: "a"}) // buffer now holds the presence event
	h.DeleteRoom("r")
	if evs := drain(s); len(evs) != 1 || evs[0].Presence == nil {
		t.Fatalf("got %+v", evs)
	}
	if _, ok := <-s.C; ok {
		t.Fatal("channel must be closed")
	}
}
