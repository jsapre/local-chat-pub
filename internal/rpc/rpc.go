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
	"slices"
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

// Service implements AuthService, RoomService, ChatService and AdminService.
type Service struct {
	store *store.Store
	hub   *chat.Hub
	auth  *auth.Auth
	blobs BlobPruner
	log   *slog.Logger
}

// BlobPruner removes uploaded blobs that no file record uses any more
// (files.Handler implements it).
type BlobPruner interface {
	PruneBlobs(ctx context.Context, sha256s []string)
}

var (
	_ chatv1connect.AuthServiceHandler  = (*Service)(nil)
	_ chatv1connect.RoomServiceHandler  = (*Service)(nil)
	_ chatv1connect.ChatServiceHandler  = (*Service)(nil)
	_ chatv1connect.AdminServiceHandler = (*Service)(nil)
)

// New returns a Service. blobs may be nil, in which case a deleted room's
// uploads stay on disk (unreachable, as their records are gone).
func New(st *store.Store, hub *chat.Hub, a *auth.Auth, blobs BlobPruner, log *slog.Logger) *Service {
	return &Service{store: st, hub: hub, auth: a, blobs: blobs, log: log}
}

// Register mounts all services on mux behind the auth interceptor, which also
// restricts AdminService to admin users.
func (s *Service) Register(mux *http.ServeMux) {
	opts := []connect.HandlerOption{
		connect.WithInterceptors(s.auth.Interceptor()),
		connect.WithReadMaxBytes(maxRequestBytes),
	}
	mux.Handle(chatv1connect.NewAuthServiceHandler(s, opts...))
	mux.Handle(chatv1connect.NewRoomServiceHandler(s, opts...))
	mux.Handle(chatv1connect.NewChatServiceHandler(s, opts...))
	mux.Handle(chatv1connect.NewAdminServiceHandler(s, opts...))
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
	case errors.Is(err, auth.ErrDisabled):
		s.log.WarnContext(ctx, "join rejected: user disabled", "nickname", nickname, "ip", ip)
		return nil, connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, auth.ErrNicknameTaken):
		return nil, connect.NewError(connect.CodeAlreadyExists, err)
	case err != nil:
		return nil, s.internal(ctx, "join", err)
	}
	s.log.InfoContext(ctx, "user joined", "user_id", u.ID, "nickname", u.Nickname, "admin", u.IsAdmin, "ip", ip)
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

func (s *Service) Logout(ctx context.Context, req *connect.Request[chatv1.LogoutRequest]) (*connect.Response[chatv1.LogoutResponse], error) {
	u, err := currentUser(ctx)
	if err != nil {
		return nil, err
	}
	cookie, err := s.auth.Logout(ctx, req.Header().Get("Cookie"))
	if err != nil {
		return nil, s.internal(ctx, "log out", err)
	}
	// The session row is gone; also end live streams opened with it (other
	// devices of the same user are unaffected).
	if session, ok := auth.SessionFrom(ctx); ok {
		s.hub.EndSession(session, "You signed out.")
	}
	s.log.InfoContext(ctx, "user signed out", "user_id", u.ID, "nickname", u.Nickname)
	res := connect.NewResponse(&chatv1.LogoutResponse{})
	res.Header().Add("Set-Cookie", cookie.String())
	return res, nil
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
	if errors.Is(err, store.ErrUserDisabled) { // disabled after the session check
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	if errors.Is(err, store.ErrNotFound) { // room deleted after requireRoom
		return nil, connect.NewError(connect.CodeNotFound, errors.New("room not found"))
	}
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
	session, _ := auth.SessionFrom(ctx)
	sub := s.hub.SubscribeSession(req.Msg.GetRoomId(), u, session)
	defer s.hub.Unsubscribe(sub)
	// An admin may have signed this user out between the interceptor's
	// session check and Subscribe, after hub.SignOut ran. The sign-out
	// commits before hub.SignOut, so checking again here closes that gap.
	if _, err := s.auth.UserFromCookieHeader(ctx, req.Header().Get("Cookie")); err != nil {
		return connect.NewError(connect.CodeUnauthenticated, auth.ErrUnauthenticated)
	}
	// Likewise, the room may have been deleted (and hub.DeleteRoom run)
	// between requireRoom above and registering with the hub.
	if err := s.requireRoom(ctx, req.Msg.GetRoomId()); err != nil {
		return err
	}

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
			if ev.SignedOut != nil || (ev.RoomDeleted != nil && ev.RoomDeleted.RoomID == sub.RoomID) {
				return nil
			}
		}
	}
}

// ---------- AdminService ----------
// The auth interceptor already rejects non-admins; currentAdmin re-checks so a
// handler can't be reached without it.

func (s *Service) ListUsers(ctx context.Context, _ *connect.Request[chatv1.ListUsersRequest]) (*connect.Response[chatv1.ListUsersResponse], error) {
	if _, err := currentAdmin(ctx); err != nil {
		return nil, err
	}
	disabled, err := s.store.ListDisabledUsers(ctx)
	if err != nil {
		return nil, s.internal(ctx, "list users", err)
	}
	out := make([]*chatv1.UserStatus, 0, len(disabled))
	for _, u := range s.hub.Online() {
		out = append(out, &chatv1.UserStatus{User: toUser(u), Online: true})
	}
	for _, u := range disabled {
		// Disabled users are signed out, so they are never in the online list.
		out = append(out, &chatv1.UserStatus{User: toUser(u), Disabled: true})
	}
	slices.SortStableFunc(out, func(a, b *chatv1.UserStatus) int {
		return strings.Compare(strings.ToLower(a.GetUser().GetNickname()), strings.ToLower(b.GetUser().GetNickname()))
	})
	return connect.NewResponse(&chatv1.ListUsersResponse{Users: out}), nil
}

func (s *Service) LogoutUser(ctx context.Context, req *connect.Request[chatv1.LogoutUserRequest]) (*connect.Response[chatv1.LogoutUserResponse], error) {
	admin, err := currentAdmin(ctx)
	if err != nil {
		return nil, err
	}
	target, err := s.manageableUser(ctx, admin, req.Msg.GetUserId())
	if err != nil {
		return nil, err
	}
	n, err := s.store.DeleteUserSessions(ctx, target.ID)
	if err != nil {
		return nil, s.internal(ctx, "log out user", err)
	}
	s.hub.SignOut(target.ID, "An admin signed you out.")
	s.log.InfoContext(ctx, "admin signed user out", "admin_id", admin.ID, "user_id", target.ID, "nickname", target.Nickname, "sessions", n)
	return connect.NewResponse(&chatv1.LogoutUserResponse{}), nil
}

func (s *Service) SetUserDisabled(ctx context.Context, req *connect.Request[chatv1.SetUserDisabledRequest]) (*connect.Response[chatv1.SetUserDisabledResponse], error) {
	admin, err := currentAdmin(ctx)
	if err != nil {
		return nil, err
	}
	target, err := s.manageableUser(ctx, admin, req.Msg.GetUserId())
	if err != nil {
		return nil, err
	}
	disabled := req.Msg.GetDisabled()
	err = s.store.SetUserDisabled(ctx, target.ID, disabled)
	if errors.Is(err, store.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("user not found"))
	}
	if err != nil {
		return nil, s.internal(ctx, "set user disabled", err)
	}
	if disabled {
		s.hub.SignOut(target.ID, "An admin disabled your account.")
	}
	s.log.InfoContext(ctx, "admin changed user access", "admin_id", admin.ID, "user_id", target.ID, "nickname", target.Nickname, "disabled", disabled)
	return connect.NewResponse(&chatv1.SetUserDisabledResponse{}), nil
}

func (s *Service) DeleteRoom(ctx context.Context, req *connect.Request[chatv1.DeleteRoomRequest]) (*connect.Response[chatv1.DeleteRoomResponse], error) {
	admin, err := currentAdmin(ctx)
	if err != nil {
		return nil, err
	}
	roomID := req.Msg.GetRoomId()
	if roomID == "" {
		return nil, invalid("room_id is required")
	}
	// Not cancellable: a cancelled context can make the driver report an error
	// for a commit that happened, and then subscribers would never be told and
	// the room's blobs never pruned.
	ctx = context.WithoutCancel(ctx)
	shas, err := s.store.DeleteRoom(ctx, roomID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("room not found"))
	}
	if err != nil {
		return nil, s.internal(ctx, "delete room", err)
	}
	// Committed: now move everyone out of the room and update room lists.
	s.hub.DeleteRoom(roomID)
	if s.blobs != nil && len(shas) > 0 {
		s.blobs.PruneBlobs(ctx, shas)
	}
	s.log.InfoContext(ctx, "admin deleted room", "admin_id", admin.ID, "room_id", roomID, "blobs", len(shas))
	return connect.NewResponse(&chatv1.DeleteRoomResponse{}), nil
}

// manageableUser loads the target of an admin action. Admins (including the
// caller) can't be signed out or disabled.
func (s *Service) manageableUser(ctx context.Context, admin store.User, id string) (store.User, error) {
	if id == "" {
		return store.User{}, invalid("user_id is required")
	}
	if id == admin.ID {
		return store.User{}, connect.NewError(connect.CodeInvalidArgument, errors.New("you can't do that to yourself"))
	}
	u, err := s.store.GetUser(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return store.User{}, connect.NewError(connect.CodeNotFound, errors.New("user not found"))
	}
	if err != nil {
		return store.User{}, s.internal(ctx, "get user", err)
	}
	if u.IsAdmin {
		return store.User{}, connect.NewError(connect.CodePermissionDenied, errors.New("admin users can't be signed out or disabled"))
	}
	return u, nil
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

func currentAdmin(ctx context.Context) (store.User, error) {
	u, err := currentUser(ctx)
	if err != nil {
		return store.User{}, err
	}
	if !u.IsAdmin {
		return store.User{}, connect.NewError(connect.CodePermissionDenied, errors.New("admins only"))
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
