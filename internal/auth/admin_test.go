package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestJoinRolesAndDisabledUsers(t *testing.T) {
	a := newTestAuth(t) // join PIN 123456, admin PIN 9876543210
	ctx := context.Background()

	bob, _, err := a.Join(ctx, "123456", "bob", "10.0.0.1")
	if err != nil || bob.IsAdmin {
		t.Fatalf("bob = %+v, %v", bob, err)
	}
	root, cookie, err := a.Join(ctx, "9876-5432-10", "root", "10.0.0.2")
	if err != nil || !root.IsAdmin {
		t.Fatalf("admin = %+v, %v", root, err)
	}
	if u, err := a.UserFromCookieHeader(ctx, CookieName+"="+cookie.Value); err != nil || !u.IsAdmin {
		t.Fatalf("admin session = %+v, %v", u, err)
	}

	tests := []struct {
		name, pin, nick string
		want            error
	}{
		{"same nickname is the same user", "123456", "BOB", nil},
		{"join PIN can't reach an admin", "123456", "root", ErrNicknameTaken},
		{"admin PIN can't take a regular user", "9876543210", "bob", ErrNicknameTaken},
		{"admin PIN again", "9876543210", "Root", nil},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, _, err := a.Join(ctx, tt.pin, tt.nick, fmt.Sprintf("10.1.0.%d", i))
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if err == nil && u.ID != bob.ID && u.ID != root.ID {
				t.Fatalf("created a new user %+v instead of reusing", u)
			}
		})
	}

	if err := a.store.SetUserDisabled(ctx, bob.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Join(ctx, "123456", "bob", "10.2.0.1"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled join: %v", err)
	}
	if _, _, err := a.Join(ctx, "000000", "bob", "10.2.0.2"); !errors.Is(err, ErrBadPIN) {
		t.Fatalf("wrong PIN must not reveal the disabled state: %v", err)
	}
	if err := a.store.SetUserDisabled(ctx, bob.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Join(ctx, "123456", "bob", "10.2.0.3"); err != nil {
		t.Fatalf("re-enabled join: %v", err)
	}
}

func TestLogoutEndsOnlyThatSession(t *testing.T) {
	a := newTestAuth(t)
	ctx := context.Background()
	_, c1, _ := a.Join(ctx, "123456", "bob", "10.0.0.1")
	_, c2, _ := a.Join(ctx, "123456", "bob", "10.0.0.2")

	clear, err := a.Logout(ctx, CookieName+"="+c1.Value)
	if err != nil {
		t.Fatal(err)
	}
	if clear.Name != CookieName || clear.Value != "" || clear.MaxAge >= 0 || !clear.HttpOnly || !clear.Secure {
		t.Fatalf("clearing cookie = %+v", clear)
	}
	if _, err := a.UserFromCookieHeader(ctx, CookieName+"="+c1.Value); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("logged-out session still valid: %v", err)
	}
	if _, err := a.UserFromCookieHeader(ctx, CookieName+"="+c2.Value); err != nil {
		t.Fatalf("other session affected: %v", err)
	}
	for _, h := range []string{"", "junk", CookieName + "=unknown"} {
		if _, err := a.Logout(ctx, h); err != nil {
			t.Errorf("Logout(%q): %v", h, err)
		}
	}
}

func TestNoAdminPIN(t *testing.T) {
	a := newTestAuth(t)
	a.adminPIN = nil
	if _, _, err := a.Join(context.Background(), "", "x", "10.0.0.1"); !errors.Is(err, ErrBadPIN) {
		t.Fatalf("empty PIN with admin sign-in off: %v", err)
	}
}
