package rpc

import (
	chatv1 "tnchi.com/local-chat/gen/tnchi/chat/v1"
	"tnchi.com/local-chat/internal/chat"
	"tnchi.com/local-chat/internal/store"
)

func toUser(u store.User) *chatv1.User {
	return &chatv1.User{Id: u.ID, Nickname: u.Nickname, IsAdmin: u.IsAdmin}
}

func toRoom(r store.Room) *chatv1.Room {
	return &chatv1.Room{Id: r.ID, Name: r.Name, CreatedAtMs: r.CreatedAt}
}

func toMessage(m store.Message) *chatv1.Message {
	out := &chatv1.Message{
		Id:          m.ID,
		RoomId:      m.RoomID,
		Author:      toUser(m.Author),
		Text:        m.Text,
		CreatedAtMs: m.CreatedAt,
	}
	if m.File != nil {
		out.File = &chatv1.FileRef{
			Id:       m.File.ID,
			Name:     m.File.Name,
			Size:     m.File.Size,
			MimeType: m.File.MIMEType,
		}
	}
	return out
}

func toEvent(ev chat.Event) *chatv1.SubscribeResponse {
	switch {
	case ev.Message != nil:
		return &chatv1.SubscribeResponse{Event: &chatv1.SubscribeResponse_Message{Message: toMessage(*ev.Message)}}
	case ev.SignedOut != nil:
		return &chatv1.SubscribeResponse{Event: &chatv1.SubscribeResponse_SignedOut{SignedOut: &chatv1.SignedOut{Reason: ev.SignedOut.Reason}}}
	case ev.RoomDeleted != nil:
		return &chatv1.SubscribeResponse{Event: &chatv1.SubscribeResponse_RoomDeleted{RoomDeleted: &chatv1.RoomDeleted{RoomId: ev.RoomDeleted.RoomID}}}
	case ev.RoomCreated != nil:
		return &chatv1.SubscribeResponse{Event: &chatv1.SubscribeResponse_RoomCreated{RoomCreated: toRoom(*ev.RoomCreated)}}
	default:
		users := make([]*chatv1.User, len(ev.Presence))
		for i, u := range ev.Presence {
			users[i] = toUser(u)
		}
		return &chatv1.SubscribeResponse{Event: &chatv1.SubscribeResponse_Presence{Presence: &chatv1.Presence{Users: users}}}
	}
}
