package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tnchi.com/local-chat/internal/clientip"
	"tnchi.com/local-chat/internal/store"
)

func newTestAuth(t *testing.T) *Auth {
	t.Helper()
	st, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New("123456", "9876543210", st)
}

func TestJoinAndResolveSession(t *testing.T) {
	a := newTestAuth(t)
	ctx := context.Background()

	if _, _, err := a.Join(ctx, "000000", "eve", "10.0.0.9"); !errors.Is(err, ErrBadPIN) {
		t.Fatalf("wrong PIN: %v", err)
	}
	u, cookie, err := a.Join(ctx, "123456", "alice", "10.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie flags wrong: %+v", cookie)
	}
	if len(cookie.Value) != 64 {
		t.Fatalf("token length %d", len(cookie.Value))
	}

	got, err := a.UserFromCookieHeader(ctx, "other=1; "+CookieName+"="+cookie.Value)
	if err != nil || got != u {
		t.Fatalf("resolve = %+v, %v", got, err)
	}
	for _, h := range []string{"", CookieName + "=bogus", "junk"} {
		if _, err := a.UserFromCookieHeader(ctx, h); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("header %q: %v", h, err)
		}
	}
}

func TestJoinRateLimitedPerIP(t *testing.T) {
	a := newTestAuth(t)
	ctx := context.Background()
	for range 5 {
		if _, _, err := a.Join(ctx, "bad", "x", "10.0.0.2"); !errors.Is(err, ErrBadPIN) {
			t.Fatalf("expected ErrBadPIN, got %v", err)
		}
	}
	if _, _, err := a.Join(ctx, "123456", "x", "10.0.0.2"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected rate limit, got %v", err)
	}
	if _, _, err := a.Join(ctx, "123456", "y", "10.0.0.3"); err != nil {
		t.Fatalf("other IP should be allowed: %v", err)
	}
}

// Each IPv6 address gets its own bucket, so one device in a shared /64 cannot
// rate-limit its neighbours. Minting addresses buys at most maxKeysPerGroup
// buckets; further addresses in that /64 share one overflow bucket.
func TestIPv6PerAddressWithGroupCap(t *testing.T) {
	a := newTestAuth(t)
	a.limiter.maxKeysPerGroup = 3
	ctx := context.Background()
	exhaust := func(addr string) {
		for range 5 {
			a.Join(ctx, "bad", "x", addr)
		}
	}

	// Neighbour joins first and keeps its own bucket.
	neighbour := "[2001:db8::aaaa]:1"
	exhaust("[2001:db8::1]:1")
	if _, _, err := a.Join(ctx, "123456", "n", neighbour); err != nil {
		t.Fatalf("neighbour in same /64 limited by another device: %v", err)
	}

	// Attacker fills the group's per-address buckets, then overflows.
	exhaust("[2001:db8::2]:1")
	for i := range 5 { // overflow bucket: burst 5 shared by all further addresses
		a.Join(ctx, "bad", "x", fmt.Sprintf("[2001:db8::f%x]:1", i))
	}
	if _, _, err := a.Join(ctx, "bad", "x", "[2001:db8::ffff]:1"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("minted address beyond group cap should share the exhausted overflow bucket, got %v", err)
	}

	// The neighbour's own bucket and other networks are unaffected.
	if _, _, err := a.Join(ctx, "123456", "n", neighbour); err != nil {
		t.Fatalf("existing neighbour bucket affected: %v", err)
	}
	if _, _, err := a.Join(ctx, "123456", "v4", "10.9.9.9:1"); err != nil {
		t.Fatalf("IPv4 client affected: %v", err)
	}
	if _, _, err := a.Join(ctx, "123456", "o", "[2001:db8:1::1]:1"); err != nil {
		t.Fatalf("other /64 affected: %v", err)
	}
}

func TestOperatorPINRotatesOnceUnderAttack(t *testing.T) {
	a := newTestAuth(t)
	a.failureBudget = 10
	ctx := context.Background()
	var rotated []string
	a.RotateOnceUnderAttack(func(p string) { rotated = append(rotated, p) })

	guess := func(prefix string) {
		for i := range 10 { // distinct clients, so per-client limits never trip
			if _, _, err := a.Join(ctx, "999999", "x", fmt.Sprintf("%s.%d:1", prefix, i)); !errors.Is(err, ErrBadPIN) {
				t.Fatalf("guess %d: %v", i, err)
			}
		}
	}
	guess("10.1.0")
	if len(rotated) != 1 {
		t.Fatalf("want 1 rotation, got %d", len(rotated))
	}
	newPIN := rotated[0]
	if len(newPIN) != DefaultPINDigits {
		t.Fatalf("rotated PIN %q", newPIN)
	}
	if _, _, err := a.Join(ctx, "123456", "x", "10.2.0.1:1"); !errors.Is(err, ErrBadPIN) {
		t.Fatalf("old PIN must stop working: %v", err)
	}
	if _, _, err := a.Join(ctx, FormatPIN(newPIN), "x", "10.2.0.2:1"); err != nil {
		t.Fatalf("new PIN (formatted with dashes) must work: %v", err)
	}

	guess("10.3.0") // a second wave must not rotate the generated PIN
	if len(rotated) != 1 {
		t.Fatalf("generated PIN was rotated again: %d rotations", len(rotated))
	}
}

func TestGeneratedPINNeverRotates(t *testing.T) {
	a := newTestAuth(t) // RotateOnceUnderAttack not armed
	a.failureBudget = 3
	ctx := context.Background()
	for i := range 10 {
		a.Join(ctx, "bad", "x", fmt.Sprintf("10.4.0.%d:1", i))
	}
	if _, _, err := a.Join(ctx, "123456", "x", "10.5.0.1:1"); err != nil {
		t.Fatalf("PIN changed without rotation armed: %v", err)
	}
}

func TestFailureWindowResets(t *testing.T) {
	a := newTestAuth(t)
	a.failureBudget = 3
	now := time.Unix(1_000_000, 0)
	a.now = func() time.Time { return now }
	rotations := 0
	a.RotateOnceUnderAttack(func(string) { rotations++ })

	ctx := context.Background()
	a.Join(ctx, "bad", "x", "10.0.0.1")
	a.Join(ctx, "bad", "x", "10.0.0.2")
	now = now.Add(FailureWindow) // window expires before the third failure
	a.Join(ctx, "bad", "x", "10.0.0.3")
	if rotations != 0 {
		t.Fatalf("failures across windows must not accumulate, rotations=%d", rotations)
	}
}

func TestPINFormatting(t *testing.T) {
	for in, want := range map[string]string{
		"123456789012": "1234-5678-9012",
		"314159":       "314159", // operator PIN: not grouped
		"hunter2xyz":   "hunter2xyz",
	} {
		if got := FormatPIN(in); got != want {
			t.Errorf("FormatPIN(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"1234-5678-9012", "1234 5678 9012", " 123456789012 "} {
		if got := NormalizePIN(in); got != "123456789012" {
			t.Errorf("NormalizePIN(%q) = %q", in, got)
		}
	}
	for range 200 {
		p := RandomPIN(DefaultPINDigits)
		if len(p) != 12 || strings.Trim(p, "0123456789") != "" {
			t.Fatalf("RandomPIN(12) = %q", p)
		}
	}
}

func client(key string) clientip.Client { return clientip.Client{Key: key, Group: key} }

func TestLimiterOverflowWhenFull(t *testing.T) {
	l := NewLimiter(1, time.Second)
	l.maxKeys = 3
	t0 := time.Unix(1000, 0)
	for _, k := range []string{"a", "b", "c"} {
		l.Allow(client(k), t0)
	}
	// Table full: new clients share an overflow bucket instead of being refused.
	if !l.Allow(client("d"), t0) {
		t.Fatal("first new client should get the overflow bucket's token")
	}
	if l.Allow(client("e"), t0) {
		t.Fatal("overflow bucket should be shared and now empty")
	}
	// After a refill interval, sweeping frees the fully refilled buckets.
	if !l.Allow(client("f"), t0.Add(2*time.Second)) {
		t.Fatal("new client refused after sweep")
	}
}

func TestLimiterRefills(t *testing.T) {
	l := NewLimiter(2, time.Second)
	t0 := time.Unix(1000, 0)
	k := client("k")
	if !l.Allow(k, t0) || !l.Allow(k, t0) || l.Allow(k, t0) {
		t.Fatal("burst of 2 not enforced")
	}
	if !l.Allow(k, t0.Add(time.Second)) {
		t.Fatal("token should refill after 1s")
	}
}

func TestMiddleware(t *testing.T) {
	a := newTestAuth(t)
	_, cookie, err := a.Join(context.Background(), "123456", "bob", "10.0.0.4")
	if err != nil {
		t.Fatal(err)
	}
	h := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := UserFrom(r.Context())
		if !ok || u.Nickname != "bob" {
			t.Errorf("user not in context: %+v", u)
		}
	}))

	req := httptest.NewRequest("GET", "/files/x", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no cookie: status %d", rec.Code)
	}

	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("with cookie: status %d", rec.Code)
	}
}
