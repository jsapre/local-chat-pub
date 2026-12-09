package rpc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"

	chatv1 "tnchi.com/local-chat/gen/tnchi/chat/v1"
	"tnchi.com/local-chat/gen/tnchi/chat/v1/chatv1connect"
	"tnchi.com/local-chat/internal/auth"
	"tnchi.com/local-chat/internal/chat"
	"tnchi.com/local-chat/internal/store"
)

type clients struct {
	auth  chatv1connect.AuthServiceClient
	room  chatv1connect.RoomServiceClient
	chat  chatv1connect.ChatServiceClient
	admin chatv1connect.AdminServiceClient
}

func setup(t *testing.T) (newClient func() clients) {
	t.Helper()
	st, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hub := chat.NewHub(16)
	svc := New(st, hub, auth.New("4242", "99999999", st), nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	svc.Register(mux)
	srv := httptest.NewTLSServer(mux) // TLS so the Secure cookie round-trips
	t.Cleanup(func() {
		hub.Close()
		srv.Close()
		st.Close()
	})

	return func() clients {
		jar, _ := cookiejar.New(nil)
		// srv.Client() is shared; copy its TLS transport into a client with its own jar.
		hc := &http.Client{Transport: srv.Client().Transport, Jar: jar}
		return clients{
			auth:  chatv1connect.NewAuthServiceClient(hc, srv.URL),
			room:  chatv1connect.NewRoomServiceClient(hc, srv.URL),
			chat:  chatv1connect.NewChatServiceClient(hc, srv.URL),
			admin: chatv1connect.NewAdminServiceClient(hc, srv.URL),
		}
	}
}

func code(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return 0
}

func TestUnauthenticatedRejected(t *testing.T) {
	c := setup(t)()
	ctx := context.Background()
	if _, err := c.room.ListRooms(ctx, connect.NewRequest(&chatv1.ListRoomsRequest{})); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("ListRooms without session: %v", err)
	}
	if _, err := c.auth.Me(ctx, connect.NewRequest(&chatv1.MeRequest{})); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("Me without session: %v", err)
	}
}

func TestJoinValidation(t *testing.T) {
	c := setup(t)()
	ctx := context.Background()
	tests := []struct {
		name string
		req  *chatv1.JoinRequest
		want connect.Code
	}{
		{"bad pin", &chatv1.JoinRequest{Pin: "0000", Nickname: "x"}, connect.CodePermissionDenied},
		{"empty nickname", &chatv1.JoinRequest{Pin: "4242", Nickname: "  "}, connect.CodeInvalidArgument},
		{"control chars", &chatv1.JoinRequest{Pin: "4242", Nickname: "a\x00b"}, connect.CodeInvalidArgument},
		{"too long", &chatv1.JoinRequest{Pin: "4242", Nickname: "abcdefghijklmnopqrstuvwxyz0123456789"}, connect.CodeInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.auth.Join(ctx, connect.NewRequest(tt.req))
			if code(err) != tt.want {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestChatFlow(t *testing.T) {
	newClient := setup(t)
	alice, bob := newClient(), newClient()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for name, c := range map[string]clients{"alice": alice, "bob": bob} {
		if _, err := c.auth.Join(ctx, connect.NewRequest(&chatv1.JoinRequest{Pin: "4242", Nickname: name})); err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
	}
	me, err := alice.auth.Me(ctx, connect.NewRequest(&chatv1.MeRequest{}))
	if err != nil || me.Msg.GetUser().GetNickname() != "alice" {
		t.Fatalf("Me = %v, %v", me, err)
	}

	room, err := alice.room.CreateRoom(ctx, connect.NewRequest(&chatv1.CreateRoomRequest{Name: "dev"}))
	if err != nil {
		t.Fatal(err)
	}
	roomID := room.Msg.GetRoom().GetId()
	if _, err := bob.room.CreateRoom(ctx, connect.NewRequest(&chatv1.CreateRoomRequest{Name: "DEV"})); code(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate room: %v", err)
	}

	// Bob subscribes; first event is presence containing bob.
	stream, err := bob.chat.Subscribe(ctx, connect.NewRequest(&chatv1.SubscribeRequest{RoomId: roomID}))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if !stream.Receive() || stream.Msg().GetPresence() == nil {
		t.Fatalf("expected presence first, got %v / %v", stream.Msg(), stream.Err())
	}

	if _, err := alice.chat.SendMessage(ctx, connect.NewRequest(&chatv1.SendMessageRequest{RoomId: roomID, Text: "hello"})); err != nil {
		t.Fatal(err)
	}
	for stream.Receive() {
		if m := stream.Msg().GetMessage(); m != nil {
			if m.GetText() != "hello" || m.GetAuthor().GetNickname() != "alice" {
				t.Fatalf("got message %v", m)
			}
			break
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}

	hist, err := bob.chat.ListMessages(ctx, connect.NewRequest(&chatv1.ListMessagesRequest{RoomId: roomID}))
	if err != nil || len(hist.Msg.GetMessages()) != 1 {
		t.Fatalf("history = %v, %v", hist, err)
	}

	if _, err := alice.chat.SendMessage(ctx, connect.NewRequest(&chatv1.SendMessageRequest{RoomId: "missing", Text: "x"})); code(err) != connect.CodeNotFound {
		t.Fatalf("send to missing room: %v", err)
	}
	if _, err := alice.chat.SendMessage(ctx, connect.NewRequest(&chatv1.SendMessageRequest{RoomId: roomID, Text: "   "})); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty message: %v", err)
	}
}
