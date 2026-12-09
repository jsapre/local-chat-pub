package rpc

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	chatv1 "tnchi.com/local-chat/gen/tnchi/chat/v1"
)

const adminPIN = "99999999" // see setup

func join(t *testing.T, c clients, pin, nick string) *chatv1.User {
	t.Helper()
	res, err := c.auth.Join(context.Background(), connect.NewRequest(&chatv1.JoinRequest{Pin: pin, Nickname: nick}))
	if err != nil {
		t.Fatalf("join %s: %v", nick, err)
	}
	return res.Msg.GetUser()
}

func TestAdminSignOutAndDisable(t *testing.T) {
	newClient := setup(t)
	// All clients share 127.0.0.1's join rate limit (burst 5): keep joins few.
	admin, bob := newClient(), newClient()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if u := join(t, admin, adminPIN, "boss"); !u.GetIsAdmin() {
		t.Fatalf("admin join: %+v", u)
	}
	bobUser := join(t, bob, "4242", "bob")

	rooms, err := bob.room.ListRooms(ctx, connect.NewRequest(&chatv1.ListRoomsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	roomID := rooms.Msg.GetRooms()[0].GetId()
	stream, err := bob.chat.Subscribe(ctx, connect.NewRequest(&chatv1.SubscribeRequest{RoomId: roomID}))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if !stream.Receive() || stream.Msg().GetPresence() == nil {
		t.Fatalf("expected presence, got %v / %v", stream.Msg(), stream.Err())
	}

	// Non-admins can't use AdminService.
	if _, err := bob.admin.ListUsers(ctx, connect.NewRequest(&chatv1.ListUsersRequest{})); code(err) != connect.CodePermissionDenied {
		t.Fatalf("non-admin ListUsers: %v", err)
	}
	if _, err := bob.admin.SetUserDisabled(ctx, connect.NewRequest(&chatv1.SetUserDisabledRequest{UserId: bobUser.GetId(), Disabled: true})); code(err) != connect.CodePermissionDenied {
		t.Fatalf("non-admin SetUserDisabled: %v", err)
	}

	list, err := admin.admin.ListUsers(ctx, connect.NewRequest(&chatv1.ListUsersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if us := list.Msg.GetUsers(); len(us) != 1 || us[0].GetUser().GetId() != bobUser.GetId() || !us[0].GetOnline() {
		t.Fatalf("online users = %v", us)
	}

	// Sign bob out: his stream gets SignedOut and ends, his session is gone.
	if _, err := admin.admin.LogoutUser(ctx, connect.NewRequest(&chatv1.LogoutUserRequest{UserId: bobUser.GetId()})); err != nil {
		t.Fatal(err)
	}
	if !stream.Receive() || stream.Msg().GetSignedOut() == nil {
		t.Fatalf("expected signed_out, got %v / %v", stream.Msg(), stream.Err())
	}
	if stream.Receive() {
		t.Fatalf("stream must end after signed_out, got %v", stream.Msg())
	}
	if _, err := bob.auth.Me(ctx, connect.NewRequest(&chatv1.MeRequest{})); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("Me after logout: %v", err)
	}

	// Signed out, not disabled: bob can join again as the same user.
	if u := join(t, bob, "4242", "Bob"); u.GetId() != bobUser.GetId() {
		t.Fatalf("rejoin created a new user: %+v", u)
	}

	// Disable: session ends and joining is refused until re-enabled.
	if _, err := admin.admin.SetUserDisabled(ctx, connect.NewRequest(&chatv1.SetUserDisabledRequest{UserId: bobUser.GetId(), Disabled: true})); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.auth.Me(ctx, connect.NewRequest(&chatv1.MeRequest{})); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("Me after disable: %v", err)
	}
	if _, err := bob.auth.Join(ctx, connect.NewRequest(&chatv1.JoinRequest{Pin: "4242", Nickname: "bob"})); code(err) != connect.CodePermissionDenied {
		t.Fatalf("join while disabled: %v", err)
	}
	list, err = admin.admin.ListUsers(ctx, connect.NewRequest(&chatv1.ListUsersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if us := list.Msg.GetUsers(); len(us) != 1 || !us[0].GetDisabled() || us[0].GetOnline() {
		t.Fatalf("users after disable = %v", us)
	}
	if _, err := admin.admin.SetUserDisabled(ctx, connect.NewRequest(&chatv1.SetUserDisabledRequest{UserId: bobUser.GetId(), Disabled: false})); err != nil {
		t.Fatal(err)
	}
	join(t, bob, "4242", "bob")
}

// A user signs out on this device, then joins as an admin from it.
func TestLogoutThenJoinAsAdmin(t *testing.T) {
	newClient := setup(t)
	phone, laptop := newClient(), newClient()
	ctx := context.Background()
	bob := join(t, phone, "4242", "bob")
	join(t, laptop, "4242", "bob") // same user, another device

	rooms, err := phone.room.ListRooms(ctx, connect.NewRequest(&chatv1.ListRoomsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	roomID := rooms.Msg.GetRooms()[0].GetId()
	open := func(c clients) *connect.ServerStreamForClient[chatv1.SubscribeResponse] {
		st, err := c.chat.Subscribe(ctx, connect.NewRequest(&chatv1.SubscribeRequest{RoomId: roomID}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		if !st.Receive() || st.Msg().GetPresence() == nil {
			t.Fatalf("expected presence, got %v / %v", st.Msg(), st.Err())
		}
		return st
	}
	phoneStream, laptopStream := open(phone), open(laptop)

	res, err := phone.auth.Logout(ctx, connect.NewRequest(&chatv1.LogoutRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	setCookie := res.Header().Get("Set-Cookie")
	for _, want := range []string{"tnchi_session=;", "Path=/", "Max-Age=0", "HttpOnly", "Secure", "SameSite=Strict"} {
		if !strings.Contains(setCookie, want) {
			t.Errorf("Set-Cookie %q lacks %q", setCookie, want)
		}
	}
	// This session's stream ends; the laptop's stream (same user) stays.
	var signedOut bool
	for phoneStream.Receive() {
		if phoneStream.Msg().GetSignedOut() != nil {
			signedOut = true
		} else if phoneStream.Msg().GetPresence() == nil || signedOut {
			t.Fatalf("unexpected event on phone: %v", phoneStream.Msg())
		}
	}
	if !signedOut || phoneStream.Err() != nil {
		t.Fatalf("phone stream: signed_out=%v err=%v", signedOut, phoneStream.Err())
	}
	// The laptop sees only presence updates, then keeps working: it gets bob's
	// own message afterwards.
	if _, err := laptop.chat.SendMessage(ctx, connect.NewRequest(&chatv1.SendMessageRequest{RoomId: roomID, Text: "still here"})); err != nil {
		t.Fatalf("laptop send: %v", err)
	}
	for laptopStream.Receive() {
		if m := laptopStream.Msg(); m.GetSignedOut() != nil {
			t.Fatal("laptop stream was signed out")
		} else if m.GetMessage().GetText() == "still here" {
			break
		}
	}
	if err := laptopStream.Err(); err != nil {
		t.Fatalf("laptop stream: %v", err)
	}
	if _, err := phone.auth.Me(ctx, connect.NewRequest(&chatv1.MeRequest{})); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("Me after logout: %v", err)
	}
	if me, err := laptop.auth.Me(ctx, connect.NewRequest(&chatv1.MeRequest{})); err != nil || me.Msg.GetUser().GetId() != bob.GetId() {
		t.Fatalf("other device must stay signed in: %v, %v", me, err)
	}
	if u := join(t, phone, adminPIN, "boss"); !u.GetIsAdmin() {
		t.Fatalf("admin join after logout: %+v", u)
	}
	if _, err := phone.admin.ListUsers(ctx, connect.NewRequest(&chatv1.ListUsersRequest{})); err != nil {
		t.Fatalf("admin call after switching: %v", err)
	}
}

func TestAdminTargetsRejected(t *testing.T) {
	newClient := setup(t)
	a1, a2 := newClient(), newClient()
	ctx := context.Background()
	me := join(t, a1, adminPIN, "boss")
	other := join(t, a2, adminPIN, "boss2")

	if _, err := a2.auth.Join(ctx, connect.NewRequest(&chatv1.JoinRequest{Pin: "4242", Nickname: "BOSS"})); code(err) != connect.CodeAlreadyExists {
		t.Fatalf("join PIN with admin nickname: %v", err)
	}
	tests := []struct {
		name string
		id   string
		want connect.Code
	}{
		{"self", me.GetId(), connect.CodeInvalidArgument},
		{"other admin", other.GetId(), connect.CodePermissionDenied},
		{"missing", "nope", connect.CodeNotFound},
		{"empty", "", connect.CodeInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := a1.admin.LogoutUser(ctx, connect.NewRequest(&chatv1.LogoutUserRequest{UserId: tt.id}))
			if code(err) != tt.want {
				t.Errorf("LogoutUser: %v, want %v", err, tt.want)
			}
			_, err = a1.admin.SetUserDisabled(ctx, connect.NewRequest(&chatv1.SetUserDisabledRequest{UserId: tt.id, Disabled: true}))
			if code(err) != tt.want {
				t.Errorf("SetUserDisabled: %v, want %v", err, tt.want)
			}
		})
	}
}

func TestAdminDeleteRoom(t *testing.T) {
	newClient := setup(t)
	admin, bob, carol := newClient(), newClient(), newClient()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	join(t, admin, adminPIN, "boss")
	join(t, bob, "4242", "bob")
	join(t, carol, "4242", "carol")

	created, err := bob.room.CreateRoom(ctx, connect.NewRequest(&chatv1.CreateRoomRequest{Name: "doomed"}))
	if err != nil {
		t.Fatal(err)
	}
	doomed := created.Msg.GetRoom().GetId()
	rooms, err := carol.room.ListRooms(ctx, connect.NewRequest(&chatv1.ListRoomsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	general := rooms.Msg.GetRooms()[0].GetId()
	if _, err := bob.chat.SendMessage(ctx, connect.NewRequest(&chatv1.SendMessageRequest{RoomId: doomed, Text: "hi"})); err != nil {
		t.Fatal(err)
	}

	open := func(c clients, roomID string) *connect.ServerStreamForClient[chatv1.SubscribeResponse] {
		st, err := c.chat.Subscribe(ctx, connect.NewRequest(&chatv1.SubscribeRequest{RoomId: roomID}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		if !st.Receive() || st.Msg().GetPresence() == nil {
			t.Fatalf("expected presence, got %v / %v", st.Msg(), st.Err())
		}
		return st
	}
	inRoom := open(bob, doomed)
	elsewhere := open(carol, general)

	// Only admins may delete rooms.
	if _, err := bob.admin.DeleteRoom(ctx, connect.NewRequest(&chatv1.DeleteRoomRequest{RoomId: doomed})); code(err) != connect.CodePermissionDenied {
		t.Fatalf("non-admin DeleteRoom: %v", err)
	}
	for _, tt := range []struct {
		id   string
		want connect.Code
	}{{"", connect.CodeInvalidArgument}, {"missing", connect.CodeNotFound}} {
		if _, err := admin.admin.DeleteRoom(ctx, connect.NewRequest(&chatv1.DeleteRoomRequest{RoomId: tt.id})); code(err) != tt.want {
			t.Fatalf("DeleteRoom(%q): %v, want %v", tt.id, err, tt.want)
		}
	}

	if _, err := admin.admin.DeleteRoom(ctx, connect.NewRequest(&chatv1.DeleteRoomRequest{RoomId: doomed})); err != nil {
		t.Fatal(err)
	}

	// Bob, in the room, gets room_deleted and his stream ends.
	if !inRoom.Receive() || inRoom.Msg().GetRoomDeleted().GetRoomId() != doomed {
		t.Fatalf("expected room_deleted, got %v / %v", inRoom.Msg(), inRoom.Err())
	}
	if inRoom.Receive() {
		t.Fatalf("stream must end after room_deleted, got %v", inRoom.Msg())
	}
	if err := inRoom.Err(); err != nil {
		t.Fatalf("stream ended with %v", err)
	}
	// Carol, elsewhere, is told so her room list updates, and stays connected.
	for elsewhere.Receive() {
		if d := elsewhere.Msg().GetRoomDeleted(); d != nil {
			if d.GetRoomId() != doomed {
				t.Fatalf("room_deleted for %q", d.GetRoomId())
			}
			break
		}
	}
	if _, err := carol.chat.SendMessage(ctx, connect.NewRequest(&chatv1.SendMessageRequest{RoomId: general, Text: "still here"})); err != nil {
		t.Fatal(err)
	}
	if !elsewhere.Receive() || elsewhere.Msg().GetMessage().GetText() != "still here" {
		t.Fatalf("other room's stream broken: %v / %v", elsewhere.Msg(), elsewhere.Err())
	}

	// New sessions don't see the room, and it can't be used.
	rooms, err = carol.room.ListRooms(ctx, connect.NewRequest(&chatv1.ListRoomsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rooms.Msg.GetRooms() {
		if r.GetId() == doomed {
			t.Fatal("deleted room still listed")
		}
	}
	if _, err := bob.chat.SendMessage(ctx, connect.NewRequest(&chatv1.SendMessageRequest{RoomId: doomed, Text: "x"})); code(err) != connect.CodeNotFound {
		t.Fatalf("send to deleted room: %v", err)
	}
	if _, err := bob.chat.ListMessages(ctx, connect.NewRequest(&chatv1.ListMessagesRequest{RoomId: doomed})); code(err) != connect.CodeNotFound {
		t.Fatalf("history of deleted room: %v", err)
	}
	st, err := bob.chat.Subscribe(ctx, connect.NewRequest(&chatv1.SubscribeRequest{RoomId: doomed}))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if st.Receive() || code(st.Err()) != connect.CodeNotFound {
		t.Fatalf("subscribe to deleted room: %v / %v", st.Msg(), st.Err())
	}
}
