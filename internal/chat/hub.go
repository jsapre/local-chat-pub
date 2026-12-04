// Package chat is the in-memory pub/sub hub that fans live events out to
// subscribed clients. Persist first (internal/store), then publish here.
package chat

import (
	"sort"
	"sync"

	"tnchi.com/local-chat/internal/store"
)

// Event is one live update. Exactly one field is set.
type Event struct {
	Message     *store.Message
	Presence    []store.User
	RoomCreated *store.Room
}

// Subscriber receives events for one room on C. C is closed when the
// subscriber is removed: by Unsubscribe, by the hub closing, or because it
// fell too far behind (slow consumer).
type Subscriber struct {
	RoomID string
	User   store.User
	C      <-chan Event
	c      chan Event
}

// Hub routes events to subscribers. The zero value is not usable; use NewHub.
type Hub struct {
	mu     sync.Mutex
	rooms  map[string]map[*Subscriber]struct{}
	buf    int
	closed bool
}

// NewHub returns a hub whose subscribers each get a buffer of buf events.
func NewHub(buf int) *Hub {
	if buf < 1 {
		buf = 1
	}
	return &Hub{rooms: make(map[string]map[*Subscriber]struct{}), buf: buf}
}

// Subscribe registers u for roomID's events. The caller must call
// Unsubscribe (typically deferred) when its context ends.
func (h *Hub) Subscribe(roomID string, u store.User) *Subscriber {
	c := make(chan Event, h.buf)
	s := &Subscriber{RoomID: roomID, User: u, C: c, c: c}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		close(c)
		return s
	}
	subs := h.rooms[roomID]
	if subs == nil {
		subs = make(map[*Subscriber]struct{})
		h.rooms[roomID] = subs
	}
	subs[s] = struct{}{}
	h.broadcastPresenceLocked(roomID)
	return s
}

// Unsubscribe removes s. Safe to call more than once.
func (h *Hub) Unsubscribe(s *Subscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.removeLocked(s) {
		h.broadcastPresenceLocked(s.RoomID)
	}
}

// PublishMessage sends m to every subscriber of m.RoomID.
func (h *Hub) PublishMessage(m store.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sendLocked(m.RoomID, Event{Message: &m})
}

// PublishRoomCreated tells every subscriber, in any room, about a new room.
func (h *Hub) PublishRoomCreated(r store.Room) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for roomID := range h.rooms {
		h.sendLocked(roomID, Event{RoomCreated: &r})
	}
}

// Presence returns the distinct users subscribed to roomID, sorted by nickname.
func (h *Hub) Presence(roomID string) []store.User {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.presenceLocked(roomID)
}

// Close disconnects every subscriber. Further Subscribe calls get a closed channel.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for _, subs := range h.rooms {
		for s := range subs {
			close(s.c)
		}
	}
	h.rooms = make(map[string]map[*Subscriber]struct{})
}

func (h *Hub) removeLocked(s *Subscriber) bool {
	subs := h.rooms[s.RoomID]
	if _, ok := subs[s]; !ok {
		return false
	}
	delete(subs, s)
	if len(subs) == 0 {
		delete(h.rooms, s.RoomID)
	}
	close(s.c)
	return true
}

// sendLocked delivers ev without blocking. A subscriber whose buffer is full
// is dropped so one slow client cannot stall the room; its client reconnects.
func (h *Hub) sendLocked(roomID string, ev Event) {
	var dropped bool
	for s := range h.rooms[roomID] {
		select {
		case s.c <- ev:
		default:
			h.removeLocked(s)
			dropped = true
		}
	}
	if dropped {
		h.broadcastPresenceLocked(roomID)
	}
}

func (h *Hub) broadcastPresenceLocked(roomID string) {
	if len(h.rooms[roomID]) == 0 {
		return
	}
	h.sendLocked(roomID, Event{Presence: h.presenceLocked(roomID)})
}

func (h *Hub) presenceLocked(roomID string) []store.User {
	seen := make(map[string]bool)
	var users []store.User
	for s := range h.rooms[roomID] {
		if !seen[s.User.ID] {
			seen[s.User.ID] = true
			users = append(users, s.User)
		}
	}
	sort.Slice(users, func(i, j int) bool {
		if users[i].Nickname != users[j].Nickname {
			return users[i].Nickname < users[j].Nickname
		}
		return users[i].ID < users[j].ID
	})
	return users
}
