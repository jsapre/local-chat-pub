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
