package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestMigrationsFromZeroAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	s.Close()
	if fi, err := os.Stat(filepath.Join(dir, "chat.db")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("chat.db mode: %v %v", fi.Mode(), err)
	}
	s, err = Open(ctx, dir) // re-open must not re-apply migrations
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer s.Close()

	rooms, err := s.ListRooms(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rooms) != 1 || rooms[0].Name != "general" {
		t.Fatalf("want seeded general room, got %+v", rooms)
	}
}

func TestCreateRoom(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	u, _ := s.CreateUser(ctx, "alice")

	tests := []struct {
		name    string
		room    string
		wantErr error
	}{
		{"new room", "random", nil},
		{"duplicate exact", "random", ErrConflict},
		{"duplicate case-insensitive", "RANDOM", ErrConflict},
		{"seeded general taken", "General", ErrConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.CreateRoom(ctx, tt.room, u.ID)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("CreateRoom(%q) err = %v, want %v", tt.room, err, tt.wantErr)
			}
		})
	}
	if _, err := s.GetRoom(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRoom missing: %v", err)
	}
}

func TestSessions(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	u, _ := s.CreateUser(ctx, "bob")
	now := time.Now()

	if err := s.CreateSession(ctx, "h1", u.ID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession(ctx, "h2", u.ID, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err := s.UserBySession(ctx, "h1", now)
	if err != nil || got != u {
		t.Fatalf("UserBySession(h1) = %+v, %v", got, err)
	}
	if _, err := s.UserBySession(ctx, "h2", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session: %v", err)
	}
	n, err := s.DeleteExpiredSessions(ctx, now)
	if err != nil || n != 1 {
		t.Fatalf("DeleteExpiredSessions = %d, %v", n, err)
	}
}

func TestMessagesAndFiles(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	u, _ := s.CreateUser(ctx, "carol")
	r, _ := s.CreateRoom(ctx, "dev", u.ID)

	for _, txt := range []string{"one", "two", "three"} {
		if _, err := s.CreateMessage(ctx, NewMessage{RoomID: r.ID, AuthorID: u.ID, Text: txt}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // distinct created_at
	}
	f, err := s.CreateFile(ctx, File{RoomID: r.ID, UploaderID: u.ID, Name: "a.txt", Size: 3, MIMEType: "text/plain", SHA256: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.CreateMessage(ctx, NewMessage{RoomID: r.ID, AuthorID: u.ID, FileID: f.ID})
	if err != nil {
		t.Fatal(err)
	}
	if m.File == nil || m.File.Name != "a.txt" || m.Author.Nickname != "carol" {
		t.Fatalf("hydrated message wrong: %+v", m)
	}

	all, err := s.ListMessages(ctx, r.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 || all[0].Text != "one" || all[3].File == nil {
		t.Fatalf("ListMessages order/content wrong: %+v", all)
	}

	page, err := s.ListMessages(ctx, r.ID, all[2].CreatedAt, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].Text != "two" {
		t.Fatalf("paged ListMessages = %+v", page)
	}

	got, err := s.GetFile(ctx, f.ID)
	if err != nil || got.SHA256 != "abc" {
		t.Fatalf("GetFile = %+v, %v", got, err)
	}
}

func TestDeleteRoom(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	u, _ := s.CreateUser(ctx, "dave")
	gone, _ := s.CreateRoom(ctx, "gone", u.ID)
	kept, _ := s.CreateRoom(ctx, "kept", u.ID)

	var goneFile File
	for i, r := range []Room{gone, gone, kept} {
		sha := []string{"aa", "aa", "bb"}[i]
		f, err := s.CreateFile(ctx, File{RoomID: r.ID, UploaderID: u.ID, Name: "f", Size: 1, MIMEType: "text/plain", SHA256: sha})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateMessage(ctx, NewMessage{RoomID: r.ID, AuthorID: u.ID, FileID: f.ID}); err != nil {
			t.Fatal(err)
		}
		if r.ID == gone.ID {
			goneFile = f
		}
	}

	shas, err := s.DeleteRoom(ctx, gone.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(shas) != 1 || shas[0] != "aa" {
		t.Fatalf("DeleteRoom shas = %v, want [aa]", shas)
	}
	if _, err := s.GetRoom(ctx, gone.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRoom after delete: %v", err)
	}
	if _, err := s.GetFile(ctx, goneFile.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetFile after delete: %v", err)
	}
	if msgs, err := s.ListMessages(ctx, gone.ID, 0, 50); err != nil || len(msgs) != 0 {
		t.Fatalf("messages after delete = %v, %v", msgs, err)
	}
	rooms, err := s.ListRooms(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rooms {
		if r.ID == gone.ID {
			t.Fatal("deleted room still listed")
		}
	}
	if msgs, _ := s.ListMessages(ctx, kept.ID, 0, 50); len(msgs) != 1 {
		t.Fatalf("other room lost messages: %v", msgs)
	}
	for sha, want := range map[string]bool{"aa": false, "bb": true} {
		if got, err := s.BlobInUse(ctx, sha); err != nil || got != want {
			t.Errorf("BlobInUse(%s) = %v, %v; want %v", sha, got, err, want)
		}
	}

	// Writes that checked the room before it was deleted.
	if _, err := s.CreateMessage(ctx, NewMessage{RoomID: gone.ID, AuthorID: u.ID, Text: "late"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("CreateMessage in deleted room: %v", err)
	}
	if _, err := s.CreateFile(ctx, File{RoomID: gone.ID, UploaderID: u.ID, Name: "f", SHA256: "cc"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("CreateFile in deleted room: %v", err)
	}
	if _, err := s.DeleteRoom(ctx, gone.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeleteRoom: %v", err)
	}
	// The name is free again.
	if _, err := s.CreateRoom(ctx, "GONE", u.ID); err != nil {
		t.Errorf("recreate deleted room name: %v", err)
	}
}
