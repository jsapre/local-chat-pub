package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestUserForJoin(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	bob, err := s.UserForJoin(ctx, "Bob", false)
	if err != nil || bob.IsAdmin || bob.Disabled {
		t.Fatalf("create = %+v, %v", bob, err)
	}
	again, err := s.UserForJoin(ctx, "bob", false) // case-insensitive
	if err != nil || again != bob {
		t.Fatalf("rejoin = %+v, %v; want %+v", again, err, bob)
	}
	// The admin flag only applies on creation; the caller checks the role.
	asAdmin, err := s.UserForJoin(ctx, "BOB", true)
	if err != nil || asAdmin != bob {
		t.Fatalf("existing user via admin = %+v, %v", asAdmin, err)
	}
	root, err := s.UserForJoin(ctx, "root", true)
	if err != nil || !root.IsAdmin {
		t.Fatalf("admin create = %+v, %v", root, err)
	}
	if _, err := s.CreateUser(ctx, "ROOT"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate nickname: %v", err)
	}
	got, err := s.GetUser(ctx, root.ID)
	if err != nil || got != root {
		t.Fatalf("GetUser = %+v, %v", got, err)
	}
	if _, err := s.GetUser(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetUser(missing): %v", err)
	}
}

func TestSetUserDisabled(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	now := time.Now()
	bob, _ := s.CreateUser(ctx, "bob")
	admin, _ := s.UserForJoin(ctx, "admin", true)
	for _, h := range []string{"b1", "b2"} {
		if err := s.CreateSession(ctx, h, bob.ID, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.SetUserDisabled(ctx, bob.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UserBySession(ctx, "b1", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session of disabled user: %v", err)
	}
	if n, _ := s.DeleteUserSessions(ctx, bob.ID); n != 0 {
		t.Fatalf("disabling must delete sessions, %d left", n)
	}
	u, _ := s.UserForJoin(ctx, "bob", false)
	if !u.Disabled {
		t.Fatalf("join lookup must report disabled: %+v", u)
	}
	list, err := s.ListDisabledUsers(ctx)
	if err != nil || len(list) != 1 || list[0].ID != bob.ID {
		t.Fatalf("ListDisabledUsers = %+v, %v", list, err)
	}

	if err := s.SetUserDisabled(ctx, bob.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession(ctx, "b3", bob.ID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, err := s.UserBySession(ctx, "b3", now); err != nil || got.ID != bob.ID || got.Disabled {
		t.Fatalf("re-enabled user = %+v, %v", got, err)
	}

	for name, id := range map[string]string{"admin": admin.ID, "missing": "nope"} {
		if err := s.SetUserDisabled(ctx, id, true); !errors.Is(err, ErrNotFound) {
			t.Errorf("disable %s: %v", name, err)
		}
	}
}

// Writes check disabled in SQL, so requests authenticated just before a
// disable (a racing join, a long upload) can't land afterwards.
func TestDisabledUserWritesRefused(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	bob, _ := s.CreateUser(ctx, "bob")
	rooms, _ := s.ListRooms(ctx)
	if err := s.SetUserDisabled(ctx, bob.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession(ctx, "h", bob.ID, time.Now().Add(time.Hour)); !errors.Is(err, ErrUserDisabled) {
		t.Errorf("CreateSession: %v", err)
	}
	if _, err := s.CreateMessage(ctx, NewMessage{RoomID: rooms[0].ID, AuthorID: bob.ID, Text: "x"}); !errors.Is(err, ErrUserDisabled) {
		t.Errorf("CreateMessage: %v", err)
	}
	if _, err := s.CreateFile(ctx, File{RoomID: rooms[0].ID, UploaderID: bob.ID, Name: "f", SHA256: "00"}); !errors.Is(err, ErrUserDisabled) {
		t.Errorf("CreateFile: %v", err)
	}
	// Re-enabled: no session survived the disable, and writes work again.
	if err := s.SetUserDisabled(ctx, bob.ID, false); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.DeleteUserSessions(ctx, bob.ID); n != 0 {
		t.Errorf("%d sessions came back after re-enable", n)
	}
	if _, err := s.CreateMessage(ctx, NewMessage{RoomID: rooms[0].ID, AuthorID: bob.ID, Text: "x"}); err != nil {
		t.Errorf("CreateMessage after re-enable: %v", err)
	}
}

func TestDeleteUserSessions(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	now := time.Now()
	a, _ := s.CreateUser(ctx, "a")
	b, _ := s.CreateUser(ctx, "b")
	s.CreateSession(ctx, "a1", a.ID, now.Add(time.Hour))
	s.CreateSession(ctx, "a2", a.ID, now.Add(time.Hour))
	s.CreateSession(ctx, "b1", b.ID, now.Add(time.Hour))
	if n, err := s.DeleteUserSessions(ctx, a.ID); err != nil || n != 2 {
		t.Fatalf("DeleteUserSessions = %d, %v", n, err)
	}
	if _, err := s.UserBySession(ctx, "b1", now); err != nil {
		t.Fatalf("other user's session affected: %v", err)
	}
}

// Before 0002 every join created a user, so nicknames repeat. The migration
// must keep history and make nicknames unique.
func TestMigration0002RenamesDuplicateNicknames(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "chat.db"))
	if err != nil {
		t.Fatal(err)
	}
	init, err := migrationsFS.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at INTEGER NOT NULL DEFAULT 0) STRICT`,
		string(init),
		`INSERT INTO schema_migrations (version) VALUES ('0001_init')`,
		`INSERT INTO users (id, nickname, created_at) VALUES
			('aaaaaaaa1111', 'Bob', 1), ('bbbbbbbb2222', 'bob', 2), ('cccccccc3333', 'carol', 3)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	db.Close()

	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer s.Close()
	for id, want := range map[string]string{
		"aaaaaaaa1111": "Bob",
		"bbbbbbbb2222": "bob (bbbbbbbb)",
		"cccccccc3333": "carol",
	} {
		u, err := s.GetUser(ctx, id)
		if err != nil || u.Nickname != want || u.IsAdmin || u.Disabled {
			t.Errorf("user %s = %+v, %v; want nickname %q", id, u, err, want)
		}
	}
}
