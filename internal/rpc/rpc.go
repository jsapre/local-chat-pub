// Package rpc implements the Connect services defined in proto/tnchi/chat/v1.
// Handlers stay thin: validate input, call store/hub, map errors to codes.
package rpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"

	chatv1 "tnchi.com/local-chat/gen/tnchi/chat/v1"
	"tnchi.com/local-chat/gen/tnchi/chat/v1/chatv1connect"
	"tnchi.com/local-chat/internal/auth"
	"tnchi.com/local-chat/internal/chat"
	"tnchi.com/local-chat/internal/store"
)

const (
	maxNicknameRunes = 32
	maxRoomRunes     = 64
	maxMessageRunes  = 4000
	defaultPageSize  = 50
	maxPageSize      = 200
	maxRequestBytes  = 64 << 10
)

// Service implements AuthService, RoomService and ChatService.
type Service struct {
	store *store.Store
	hub   *chat.Hub
	auth  *auth.Auth
	log   *slog.Logger
}

var (
	_ chatv1connect.AuthServiceHandler = (*Service)(nil)
	_ chatv1connect.RoomServiceHandler = (*Service)(nil)
	_ chatv1connect.ChatServiceHandler = (*Service)(nil)
)

// New returns a Service.
func New(st *store.Store, hub *chat.Hub, a *auth.Auth, log *slog.Logger) *Service {
	return &Service{store: st, hub: hub, auth: a, log: log}
}

// Register mounts all three services on mux behind the auth interceptor.
func (s *Service) Register(mux *http.ServeMux) {
	opts := []connect.HandlerOption{
		connect.WithInterceptors(s.auth.Interceptor()),
		connect.WithReadMaxBytes(maxRequestBytes),
	}
	mux.Handle(chatv1connect.NewAuthServiceHandler(s, opts...))
	mux.Handle(chatv1connect.NewRoomServiceHandler(s, opts...))
	mux.Handle(chatv1connect.NewChatServiceHandler(s, opts...))
}

// ---------- AuthService ----------

func (s *Service) Join(ctx context.Context, req *connect.Request[chatv1.JoinRequest]) (*connect.Response[chatv1.JoinResponse], error) {
	nickname, err := cleanName(req.Msg.GetNickname(), maxNicknameRunes, "nickname")
	if err != nil {
		return nil, err
	}
	ip := req.Peer().Addr
	u, cookie, err := s.auth.Join(ctx, req.Msg.GetPin(), nickname, ip) // auth derives the rate-limit key
	if host, _, splitErr := net.SplitHostPort(ip); splitErr == nil {
		ip = host // for logs
	}
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	case errors.Is(err, auth.ErrBadPIN):
		s.log.WarnContext(ctx, "join rejected: bad PIN", "ip", ip)
		return nil, connect.NewError(connect.CodePermissionDenied, err)
	case err != nil:
		return nil, s.internal(ctx, "join", err)
	}
	s.log.InfoContext(ctx, "user joined", "user_id", u.ID, "nickname", u.Nickname, "ip", ip)
	res := connect.NewResponse(&chatv1.JoinResponse{User: toUser(u)})
	res.Header().Add("Set-Cookie", cookie.String())
	return res, nil
}

func (s *Service) Me(ctx context.Context, _ *connect.Request[chatv1.MeRequest]) (*connect.Response[chatv1.MeResponse], error) {
	u, err := currentUser(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&chatv1.MeResponse{User: toUser(u)}), nil
}

// ---------- RoomService ----------

func (s *Service) CreateRoom(ctx context.Context, req *connect.Request[chatv1.CreateRoomRequest]) (*connect.Response[chatv1.CreateRoomResponse], error) {
	u, err := currentUser(ctx)
	if err != nil {
		return nil, err
	}
	name, err := cleanName(req.Msg.GetName(), maxRoomRunes, "room name")
	if err != nil {
		return nil, err
	}
	r, err := s.store.CreateRoom(ctx, name, u.ID)
	if errors.Is(err, store.ErrConflict) {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("room %q already exists", name))
	}
	if err != nil {
		return nil, s.internal(ctx, "create room", err)
	}
	s.hub.PublishRoomCreated(r)
	return connect.NewResponse(&chatv1.CreateRoomResponse{Room: toRoom(r)}), nil
}

func (s *Service) ListRooms(ctx context.Context, _ *connect.Request[chatv1.ListRoomsRequest]) (*connect.Response[chatv1.ListRoomsResponse], error) {
	rooms, err := s.store.ListRooms(ctx)
	if err != nil {
		return nil, s.internal(ctx, "list rooms", err)
	}
	out := make([]*chatv1.Room, len(rooms))
	for i, r := range rooms {
		out[i] = toRoom(r)
	}
	return connect.NewResponse(&chatv1.ListRoomsResponse{Rooms: out}), nil
}

// ---------- ChatService ----------

func (s *Service) SendMessage(ctx context.Context, req *connect.Request[chatv1.SendMessageRequest]) (*connect.Response[chatv1.SendMessageResponse], error) {
	u, err := currentUser(ctx)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(req.Msg.GetText())
	if text == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > maxMessageRunes {
		return nil, invalid("text must be 1-%d characters", maxMessageRunes)
	}
	if err := s.requireRoom(ctx, req.Msg.GetRoomId()); err != nil {
		return nil, err
	}
	m, err := s.store.CreateMessage(ctx, store.NewMessage{RoomID: req.Msg.GetRoomId(), AuthorID: u.ID, Text: text})
	if err != nil {
		return nil, s.internal(ctx, "send message", err)
	}
	s.hub.PublishMessage(m)
	return connect.NewResponse(&chatv1.SendMessageResponse{Message: toMessage(m)}), nil
}

func (s *Service) ListMessages(ctx context.Context, req *connect.Request[chatv1.ListMessagesRequest]) (*connect.Response[chatv1.ListMessagesResponse], error) {
	if err := s.requireRoom(ctx, req.Msg.GetRoomId()); err != nil {
		return nil, err
	}
	limit := int(req.Msg.GetLimit())
	if limit <= 0 {
		limit = defaultPageSize
	}
	limit = min(limit, maxPageSize)
	msgs, err := s.store.ListMessages(ctx, req.Msg.GetRoomId(), req.Msg.GetBeforeMs(), limit)
	if err != nil {
		return nil, s.internal(ctx, "list messages", err)
	}
	out := make([]*chatv1.Message, len(msgs))
	for i, m := range msgs {
		out[i] = toMessage(m)
	}
	return connect.NewResponse(&chatv1.ListMessagesResponse{Messages: out}), nil
}

func (s *Service) Subscribe(ctx context.Context, req *connect.Request[chatv1.SubscribeRequest], stream *connect.ServerStream[chatv1.SubscribeResponse]) error {
	u, err := currentUser(ctx)
	if err != nil {
		return err
	}
	if err := s.requireRoom(ctx, req.Msg.GetRoomId()); err != nil {
		return err
	}
	sub := s.hub.Subscribe(req.Msg.GetRoomId(), u)
	defer s.hub.Unsubscribe(sub)

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-sub.C:
			if !ok {
				// Dropped as a slow consumer or server shutting down; client reconnects.
				return connect.NewError(connect.CodeUnavailable, errors.New("subscription closed, reconnect"))
			}
			if err := stream.Send(toEvent(ev)); err != nil {
				return err
			}
		}
	}
}

// ---------- helpers ----------

func (s *Service) requireRoom(ctx context.Context, roomID string) error {
	if roomID == "" {
		return invalid("room_id is required")
	}
	_, err := s.store.GetRoom(ctx, roomID)
	if errors.Is(err, store.ErrNotFound) {
		return connect.NewError(connect.CodeNotFound, errors.New("room not found"))
	}
	if err != nil {
		return s.internal(ctx, "get room", err)
	}
	return nil
}

// internal logs err and returns a generic error so internals don't leak to clients.
func (s *Service) internal(ctx context.Context, op string, err error) error {
	s.log.ErrorContext(ctx, op+" failed", "err", err)
	return connect.NewError(connect.CodeInternal, errors.New(op+" failed"))
}

func currentUser(ctx context.Context) (store.User, error) {
	u, ok := auth.UserFrom(ctx)
	if !ok {
		return store.User{}, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	return u, nil
}

func invalid(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
}

// cleanName trims s and requires 1..maxRunes printable runes.
func cleanName(s string, maxRunes int, field string) (string, error) {
	s = strings.TrimSpace(s)
	n := utf8.RuneCountInString(s)
	if n == 0 || n > maxRunes || !utf8.ValidString(s) {
		return "", invalid("%s must be 1-%d characters", field, maxRunes)
	}
	if strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return "", invalid("%s contains invalid characters", field)
	}
	return s, nil
}
