// Package auth implements PIN-based joining and cookie sessions.
//
// A client proves it knows the server PIN once (AuthService.Join) and gets a
// random session token in an HttpOnly cookie. Only the SHA-256 of the token
// is stored. Never log the PIN or tokens.
//
// Brute-force resistance comes from entropy plus per-client rate limits:
//   - Generated PINs are 12 random digits (~40 bits). At the per-client limit
//     (burst 5, then 1 per 12s, see Limiter), even an attacker holding
//     thousands of addresses needs years for a meaningful success chance.
//   - Operator-chosen PINs may be weaker. For those only, the first time
//     FailureBudget wrong PINs arrive within FailureWindow, the PIN is
//     replaced once with a generated one (RotateOnceUnderAttack). Generated
//     PINs are never rotated: rotation adds no protection to a random PIN and
//     would let anyone on the LAN keep newcomers from joining.
//
// A second, admin PIN signs in as an admin user, who can sign other users out
// and disable or re-enable them. Nicknames are persistent identities: joining
// with an existing nickname signs in as that user, and is refused if an admin
// disabled them. Admin nicknames only work with the admin PIN and regular
// nicknames only with the join PIN, so the join PIN can never reach an admin
// account. The admin PIN is never rotated; operator-chosen admin PINs must be
// at least RecommendedPINLength characters (enforced in main).
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"tnchi.com/local-chat/gen/tnchi/chat/v1/chatv1connect"
	"tnchi.com/local-chat/internal/clientip"
	"tnchi.com/local-chat/internal/ids"
	"tnchi.com/local-chat/internal/store"
)

const (
	// CookieName is the session cookie's name.
	CookieName = "tnchi_session"
	// SessionTTL is how long a session lasts.
	SessionTTL = 30 * 24 * time.Hour
	// MinPINLength is the shortest PIN the operator may set with -pin
	// (after NormalizePIN).
	MinPINLength = 6
	// RecommendedPINLength: shorter operator PINs get a startup warning.
	RecommendedPINLength = 10
	// DefaultPINDigits is the length of generated PINs.
	DefaultPINDigits = 12
	// FailureBudget wrong PINs (from all clients) within FailureWindow trigger
	// the one-time rotation of an operator-chosen PIN.
	FailureBudget = 30
	FailureWindow = 10 * time.Minute
)

var (
	ErrBadPIN          = errors.New("incorrect PIN")
	ErrDisabled        = errors.New("this user has been disabled by an admin")
	ErrNicknameTaken   = errors.New("that nickname can't be used with this PIN, pick another")
	ErrRateLimited     = errors.New("too many attempts, try again later")
	ErrUnauthenticated = errors.New("not joined")
)

// Auth checks the PIN and resolves sessions.
type Auth struct {
	store   *store.Store
	limiter *Limiter
	now     func() time.Time

	mu            sync.Mutex
	pin           []byte
	adminPIN      []byte // empty: no admin sign-in
	failures      int
	windowStart   time.Time
	failureBudget int
	failureWindow time.Duration
	onRotate      func(newPIN string) // non-nil while the one-time rotation is armed
}

// New returns an Auth for the given join PIN and admin PIN (both normalized
// with NormalizePIN). An empty adminPIN disables admin sign-in.
func New(pin, adminPIN string, st *store.Store) *Auth {
	return &Auth{
		pin:           []byte(NormalizePIN(pin)),
		adminPIN:      []byte(NormalizePIN(adminPIN)),
		store:         st,
		limiter:       NewLimiter(5, 12*time.Second), // burst 5, then 1 attempt / 12s per client
		now:           time.Now,
		failureBudget: FailureBudget,
		failureWindow: FailureWindow,
	}
}

// RotateOnceUnderAttack arms a single rotation of an operator-chosen PIN:
// the first time FailureBudget wrong PINs arrive within FailureWindow, the PIN
// is replaced with a generated one and fn receives it. Call it only for
// operator-chosen PINs. fn runs with the auth lock held (rotation happens at
// most once) and must show the PIN to the operator only (stdout), never log it.
func (a *Auth) RotateOnceUnderAttack(fn func(newPIN string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onRotate = fn
}

// NormalizePIN strips the separators people type or that FormatPIN adds
// (spaces and dashes), so "1234-5678 9012" matches "123456789012".
func NormalizePIN(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '-':
			return -1
		}
		return r
	}, s)
}

// FormatPIN groups a PIN in fours for display: "1234-5678-9012". PINs whose
// length isn't a multiple of 4 (operator-chosen) are shown unchanged.
func FormatPIN(s string) string {
	if len(s)%4 != 0 {
		return s
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// RandomPIN returns a uniformly random PIN of n decimal digits.
func RandomPIN(n int) string {
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
	v, _ := rand.Int(rand.Reader, limit) // crypto/rand does not fail on supported platforms
	s := v.String()
	return strings.Repeat("0", n-len(s)) + s
}

// Join validates the PIN (rate-limited per client), finds or creates the
// user with that nickname, checks that they may sign in, creates a session,
// and returns the user and a cookie to set. remoteAddr is the peer address
// ("host:port" or "host").
func (a *Auth) Join(ctx context.Context, pin, nickname, remoteAddr string) (store.User, *http.Cookie, error) {
	if !a.limiter.Allow(clientip.Parse(remoteAddr), a.now()) {
		return store.User{}, nil, ErrRateLimited
	}
	ok, admin := a.checkPIN(pin)
	if !ok {
		return store.User{}, nil, ErrBadPIN
	}
	// Only a caller holding a valid PIN learns whether a nickname is
	// disabled or reserved.
	u, err := a.store.UserForJoin(ctx, nickname, admin)
	if err != nil {
		return store.User{}, nil, err
	}
	if u.IsAdmin != admin {
		return store.User{}, nil, ErrNicknameTaken
	}
	if u.Disabled {
		return store.User{}, nil, ErrDisabled
	}
	token := ids.Token()
	expires := a.now().Add(SessionTTL)
	// CreateSession re-checks disabled in SQL, so a disable that lands
	// after UserForJoin can't leave a session behind for a later re-enable.
	if err := a.store.CreateSession(ctx, hashToken(token), u.ID, expires); errors.Is(err, store.ErrUserDisabled) {
		return store.User{}, nil, ErrDisabled
	} else if err != nil {
		return store.User{}, nil, err
	}
	return u, &http.Cookie{
		Name:     CookieName,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(SessionTTL / time.Second),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	}, nil
}

// checkPIN compares against both PINs in constant time and reports whether
// pin matched, and whether it was the admin PIN. While the one-time rotation
// is armed, failures are charged to the global budget.
func (a *Auth) checkPIN(pin string) (ok, admin bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := []byte(NormalizePIN(pin))
	isUser := subtle.ConstantTimeCompare(p, a.pin) == 1
	isAdmin := len(a.adminPIN) > 0 && subtle.ConstantTimeCompare(p, a.adminPIN) == 1
	if isUser {
		return true, false // main refuses equal PINs; the regular role wins regardless
	}
	if isAdmin {
		return true, true
	}
	if a.onRotate == nil {
		return false, false
	}
	now := a.now()
	if now.Sub(a.windowStart) >= a.failureWindow {
		a.windowStart, a.failures = now, 0
	}
	a.failures++
	if a.failures >= a.failureBudget {
		newPIN := RandomPIN(DefaultPINDigits)
		a.pin = []byte(newPIN)
		hook := a.onRotate
		a.onRotate = nil // disarm: generated PINs are never rotated
		hook(newPIN)     // under the lock, so no stale PIN can be printed last
	}
	return false, false
}

// Logout deletes the session named in a raw Cookie header value, if any, and
// returns a cookie that clears it in the browser. Other sessions of the same
// user (other devices) are unaffected.
func (a *Auth) Logout(ctx context.Context, header string) (*http.Cookie, error) {
	cookies, _ := http.ParseCookie(header) // nothing to delete if malformed
	for _, c := range cookies {
		if c.Name == CookieName && c.Value != "" {
			if err := a.store.DeleteSession(ctx, hashToken(c.Value)); err != nil {
				return nil, err
			}
		}
	}
	return &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1, // "Max-Age=0": delete now
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	}, nil
}

// UserFromCookieHeader resolves the session in a raw Cookie header value.
func (a *Auth) UserFromCookieHeader(ctx context.Context, header string) (store.User, error) {
	u, _, err := a.sessionFromCookieHeader(ctx, header)
	return u, err
}

// sessionFromCookieHeader also returns the session's token hash.
func (a *Auth) sessionFromCookieHeader(ctx context.Context, header string) (store.User, string, error) {
	cookies, err := http.ParseCookie(header)
	if err != nil {
		return store.User{}, "", ErrUnauthenticated
	}
	for _, c := range cookies {
		if c.Name != CookieName || c.Value == "" {
			continue
		}
		h := hashToken(c.Value)
		u, err := a.store.UserBySession(ctx, h, a.now())
		if errors.Is(err, store.ErrNotFound) {
			return store.User{}, "", ErrUnauthenticated
		}
		if err != nil {
			return store.User{}, "", err
		}
		return u, h, nil
	}
	return store.User{}, "", ErrUnauthenticated
}

// Middleware requires a valid session for plain net/http handlers (e.g. /files).
func (a *Auth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, err := a.UserFromCookieHeader(r.Context(), r.Header.Get("Cookie"))
		if errors.Is(err, ErrUnauthenticated) {
			http.Error(w, "not joined", http.StatusUnauthorized)
			return
		}
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), u)))
	})
}

// Interceptor requires a valid session for every RPC except AuthService.Join.
func (a *Auth) Interceptor() connect.Interceptor { return &interceptor{a: a} }

type interceptor struct{ a *Auth }

// adminPrefix is the path prefix of every AdminService procedure.
const adminPrefix = "/" + chatv1connect.AdminServiceName + "/"

func (i *interceptor) authenticate(ctx context.Context, procedure string, h http.Header) (context.Context, error) {
	if procedure == chatv1connect.AuthServiceJoinProcedure {
		return ctx, nil
	}
	u, session, err := i.a.sessionFromCookieHeader(ctx, h.Get("Cookie"))
	if errors.Is(err, ErrUnauthenticated) {
		return ctx, connect.NewError(connect.CodeUnauthenticated, err)
	}
	if err != nil {
		return ctx, connect.NewError(connect.CodeInternal, errors.New("session lookup failed"))
	}
	if strings.HasPrefix(procedure, adminPrefix) && !u.IsAdmin {
		return ctx, connect.NewError(connect.CodePermissionDenied, errors.New("admins only"))
	}
	return context.WithValue(WithUser(ctx, u), sessionKey{}, session), nil
}

func (i *interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Spec().IsClient {
			return next(ctx, req)
		}
		ctx, err := i.authenticate(ctx, req.Spec().Procedure, req.Header())
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (i *interceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i *interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ctx, err := i.authenticate(ctx, conn.Spec().Procedure, conn.RequestHeader())
		if err != nil {
			return err
		}
		return next(ctx, conn)
	}
}

type userKey struct{}

type sessionKey struct{}

// SessionFrom returns the token hash of the session that authenticated an
// RPC (set by the interceptor), for closing that session's live streams.
func SessionFrom(ctx context.Context) (string, bool) {
	s, ok := ctx.Value(sessionKey{}).(string)
	return s, ok && s != ""
}

// WithUser returns ctx carrying u.
func WithUser(ctx context.Context, u store.User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}

// UserFrom returns the authenticated user in ctx, if any.
func UserFrom(ctx context.Context) (store.User, bool) {
	u, ok := ctx.Value(userKey{}).(store.User)
	return u, ok
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
