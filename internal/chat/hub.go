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
	SignedOut   *SignedOut   // last event before the subscription closes
	RoomDeleted *RoomDeleted // last event for subscribers of that room
}

// RoomDeleted tells a subscriber that an admin deleted a room. Subscribers of
// that room are closed after it; others only update their room list.
type RoomDeleted struct {
	RoomID string
}

// SignedOut tells a subscriber that an admin ended its user's sessions.
type SignedOut struct {
	Reason string
}

// Subscriber receives events for one room on C. C is closed when the
// subscriber is removed: by Unsubscribe, by the hub closing, or because it
// fell too far behind (slow consumer).
type Subscriber struct {
	RoomID  string
	User    store.User
	Session string // hash of the session token the stream was opened with, if known
	C       <-chan Event
	c       chan Event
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
	return h.SubscribeSession(roomID, u, "")
}

// SubscribeSession is Subscribe for a stream opened with the session whose
// token hash is session, so EndSession can close it.
func (h *Hub) SubscribeSession(roomID string, u store.User, session string) *Subscriber {
	c := make(chan Event, h.buf)
	s := &Subscriber{RoomID: roomID, User: u, Session: session, C: c, c: c}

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

// DeleteRoom tells every subscriber, in any room, that roomID is gone, and
// closes the subscriptions to roomID itself. Call it after the room is
// deleted from the store; a Subscribe racing with it must re-check the room
// after registering (see rpc.Subscribe).
func (h *Hub) DeleteRoom(roomID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ev := Event{RoomDeleted: &RoomDeleted{RoomID: roomID}}
	for s := range h.rooms[roomID] {
		select {
		case s.c <- ev: // buffered events are still delivered before the close
		default:
		}
		h.removeLocked(s)
	}
	// The room's subscribers are gone, so this only reaches the other rooms.
	for id := range h.rooms {
		h.sendLocked(id, ev)
	}
}

// SignOut closes every subscription of userID, in any room, after sending
// each one a SignedOut event (if its buffer has room), and updates presence.
func (h *Hub) SignOut(userID, reason string) {
	h.signOut(func(s *Subscriber) bool { return s.User.ID == userID }, reason)
}

// EndSession is SignOut for the subscriptions opened with one session (by
// its token hash) only: the user's other devices stay connected.
func (h *Hub) EndSession(session, reason string) {
	if session == "" {
		return
	}
	h.signOut(func(s *Subscriber) bool { return s.Session == session }, reason)
}

func (h *Hub) signOut(match func(*Subscriber) bool, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ev := Event{SignedOut: &SignedOut{Reason: reason}}
	for roomID, subs := range h.rooms {
		var removed bool
		for s := range subs {
			if !match(s) {
				continue
			}
			select {
			case s.c <- ev: // buffered events are still delivered before the close
			default:
			}
			removed = h.removeLocked(s) || removed
		}
		if removed {
			h.broadcastPresenceLocked(roomID)
		}
	}
}

// Online returns the distinct users subscribed to any room, sorted by nickname.
func (h *Hub) Online() []store.User {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := make(map[string]bool)
	var users []store.User
	for _, subs := range h.rooms {
		for s := range subs {
			if !seen[s.User.ID] {
				seen[s.User.ID] = true
				users = append(users, s.User)
			}
		}
	}
	sortUsers(users)
	return users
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
	sortUsers(users)
	return users
}

func sortUsers(users []store.User) {
	sort.Slice(users, func(i, j int) bool {
		if users[i].Nickname != users[j].Nickname {
			return users[i].Nickname < users[j].Nickname
		}
		return users[i].ID < users[j].ID
	})
}
