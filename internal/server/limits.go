package server

import (
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"time"

	"tnchi.com/local-chat/internal/clientip"
)

// Deadlines stops slow clients from pinning goroutines and file descriptors.
// The main server has no global ReadTimeout/WriteTimeout (Subscribe streams
// are long-lived, uploads can be large), so deadlines are set per request:
//
//   - Read: the request body must be fully received within read. Uploads
//     extend this as data arrives (see files). Once a body reaches EOF,
//     net/http clears the read deadline itself (HTTP/1.1 background read) or
//     ignores it (HTTP/2), so long-lived streams are unaffected. Every
//     request gets the deadline: a stream that declares a body and never
//     sends it would otherwise hold its connection forever when net/http
//     drains the body.
//   - Write: each Write/Flush may block at most write, so a client that stops
//     reading a stream or download is cut off instead of blocking forever.
//     Idle time between writes is not limited. HTTP/2 connections that stop
//     reading entirely are handled by HTTP2Config.WriteByteTimeout.
func Deadlines(read, write time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		// Clear any deadline left on a reused HTTP/1.1 connection by the
		// previous request, so server-internal writes (e.g. "100 Continue") work.
		_ = rc.SetWriteDeadline(time.Time{})
		_ = rc.SetReadDeadline(time.Now().Add(read)) // ErrNotSupported in tests is fine
		// Deferred so it also covers the error response Recover writes after a panic,
		// and the server's own final flush after the handler.
		defer func() { _ = rc.SetWriteDeadline(time.Now().Add(write)) }()
		next.ServeHTTP(&deadlineWriter{ResponseWriter: w, rc: rc, d: write}, r)
	})
}

type deadlineWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
	d  time.Duration
}

// The write deadline is armed only for the duration of each Write/Flush and
// cleared afterwards. On HTTP/2 the deadline is a timer that resets the
// stream when it fires even if nothing is being written, so leaving it armed
// would kill idle Subscribe streams.
func (w *deadlineWriter) Write(p []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(time.Now().Add(w.d))
	defer w.rc.SetWriteDeadline(time.Time{})
	return w.ResponseWriter.Write(p)
}

func (w *deadlineWriter) Flush() {
	_ = w.rc.SetWriteDeadline(time.Now().Add(w.d))
	defer w.rc.SetWriteDeadline(time.Time{})
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *deadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// HTTP2Config bounds HTTP/2 connections. A per-stream write deadline cannot
// release a handler whose connection has stopped reading (the RST_STREAM it
// queues is never written), so WriteByteTimeout closes the whole connection
// when no bytes can be written for writeStall, releasing every handler on it.
func HTTP2Config(writeStall time.Duration) *http.HTTP2Config {
	return &http.HTTP2Config{
		MaxConcurrentStreams: 32,
		WriteByteTimeout:     writeStall,
		SendPingTimeout:      60 * time.Second,
		PingTimeout:          15 * time.Second,
	}
}

// ConnLimits caps concurrent connections.
type ConnLimits struct {
	PerClient int // per IPv4 address / IPv6 /128
	PerGroup  int // per IPv6 /64 (unused for IPv4, where group == client)
	Total     int
}

// LimitedListener enforces ConnLimits on accept. When a limit is reached it
// closes the oldest *idle* connection in the full scope to make room
// (idle = keep-alive with no request in flight, reported via ConnState); if
// none is idle, the new connection is closed immediately, before any TLS work.
// Busy attacker connections are bounded by Deadlines, so they cannot stay
// non-idle without sending real traffic.
//
// The owning http.Server must set ConnState: l.ConnState.
type LimitedListener struct {
	net.Listener
	limits ConnLimits
	now    func() time.Time

	mu      sync.Mutex
	conns   map[*limitedConn]struct{}
	byKey   map[string]int
	byGroup map[string]int
}

// LimitListener wraps l with the given limits.
func LimitListener(l net.Listener, limits ConnLimits) *LimitedListener {
	return &LimitedListener{
		Listener: l,
		limits:   limits,
		now:      time.Now,
		conns:    make(map[*limitedConn]struct{}),
		byKey:    make(map[string]int),
		byGroup:  make(map[string]int),
	}
}

type limitedConn struct {
	net.Conn
	l         *LimitedListener
	client    clientip.Client
	idleSince time.Time // zero unless idle; guarded by l.mu
	once      sync.Once
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.l.release(c) })
	return err
}

// Accept returns the next connection that fits within the limits.
func (l *LimitedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		lc := &limitedConn{Conn: c, l: l, client: clientip.Parse(c.RemoteAddr().String())}
		victims, ok := l.admit(lc)
		for _, v := range victims {
			v.Conn.Close() // already released in admit; the server sees a read error and cleans up
		}
		if !ok {
			c.Close()
			continue
		}
		return lc, nil
	}
}

// ConnState tracks which connections are idle. Install it as http.Server.ConnState.
func (l *LimitedListener) ConnState(c net.Conn, state http.ConnState) {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	lc, ok := c.(*limitedConn)
	if !ok {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, tracked := l.conns[lc]; !tracked {
		return
	}
	if state == http.StateIdle {
		lc.idleSince = l.now()
	} else {
		lc.idleSince = time.Time{}
	}
}

func (l *LimitedListener) admit(lc *limitedConn) (victims []*limitedConn, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key, group := lc.client.Key, lc.client.Group

	makeRoom := func(full func() bool, inScope func(*limitedConn) bool) bool {
		for full() {
			v := l.oldestIdleLocked(inScope)
			if v == nil {
				return false
			}
			l.removeLocked(v)
			victims = append(victims, v)
		}
		return true
	}
	if !makeRoom(func() bool { return l.byKey[key] >= l.limits.PerClient },
		func(c *limitedConn) bool { return c.client.Key == key }) {
		return victims, false
	}
	if group != key && !makeRoom(func() bool { return l.byGroup[group] >= l.limits.PerGroup },
		func(c *limitedConn) bool { return c.client.Group == group }) {
		return victims, false
	}
	if !makeRoom(func() bool { return len(l.conns) >= l.limits.Total },
		func(*limitedConn) bool { return true }) {
		return victims, false
	}

	l.conns[lc] = struct{}{}
	l.byKey[key]++
	l.byGroup[group]++
	return victims, true
}

func (l *LimitedListener) oldestIdleLocked(inScope func(*limitedConn) bool) *limitedConn {
	var oldest *limitedConn
	for c := range l.conns {
		if c.idleSince.IsZero() || !inScope(c) {
			continue
		}
		if oldest == nil || c.idleSince.Before(oldest.idleSince) {
			oldest = c
		}
	}
	return oldest
}

func (l *LimitedListener) release(c *limitedConn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.removeLocked(c)
}

func (l *LimitedListener) removeLocked(c *limitedConn) {
	if _, ok := l.conns[c]; !ok {
		return // already evicted
	}
	delete(l.conns, c)
	dec := func(m map[string]int, k string) {
		if m[k]--; m[k] <= 0 {
			delete(m, k)
		}
	}
	dec(l.byKey, c.client.Key)
	dec(l.byGroup, c.client.Group)
}
