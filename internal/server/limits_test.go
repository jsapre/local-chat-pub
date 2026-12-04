package server

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	testRead  = 200 * time.Millisecond
	testWrite = 200 * time.Millisecond
)

// deadlineServer runs mux behind Deadlines on a real HTTP/1.1 listener.
func deadlineServer(t *testing.T, mux *http.ServeMux) string {
	t.Helper()
	srv := httptest.NewServer(Deadlines(testRead, testWrite, mux))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// rawRequest sends a raw HTTP/1.1 request and returns the response status line
// (or "" if the server closed without responding) and how long it took.
func rawRequest(t *testing.T, addr, req string) (string, time.Duration) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, _ := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(line), time.Since(start)
}

func TestDeadlinesCutOffStalledBody(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, "slow", http.StatusRequestTimeout)
			return
		}
		io.WriteString(w, "ok")
	})
	addr := deadlineServer(t, mux)

	// Promise 100 bytes, send 2, then stall.
	status, took := rawRequest(t, addr, "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nab")
	if took > 2*time.Second {
		t.Fatalf("stalled body held the connection for %v", took)
	}
	if status != "" && !strings.Contains(status, "408") {
		t.Fatalf("unexpected status %q", status)
	}
}

// A handler that rejects without reading the body (as Connect does for an
// unauthenticated stream) makes net/http drain the declared body. Without a
// read deadline that drain blocks forever.
func TestDeadlinesBoundBodyDrainAfterEarlyReject(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/tnchi.chat.v1.ChatService/Subscribe", func(w http.ResponseWriter, r *http.Request) {
		r.Body.Close()
		http.Error(w, "unauthenticated", http.StatusUnauthorized)
	})
	addr := deadlineServer(t, mux)
	_, took := rawRequest(t, addr,
		"POST /tnchi.chat.v1.ChatService/Subscribe HTTP/1.1\r\nHost: x\r\nContent-Type: application/connect+proto\r\nContent-Length: 10\r\n\r\n")
	if took > 2*time.Second {
		t.Fatalf("connection held %v by a declared-but-unsent body", took)
	}
}

// Once the body has been received, an expired read deadline must not disturb
// a slow or long-lived handler (net/http clears it at body EOF).
func TestDeadlinesDoNotDisturbHandlerAfterBodyRead(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		time.Sleep(3 * testRead)
		if r.Context().Err() != nil {
			http.Error(w, "context canceled", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok")
	})
	addr := deadlineServer(t, mux)
	if status, _ := rawRequest(t, addr, "POST /slow HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\nab"); !strings.Contains(status, "200") {
		t.Fatalf("handler disturbed after body was read: %q", status)
	}
}

func TestDeadlinesCutOffStalledReader(t *testing.T) {
	writeErr := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/big", bigHandler(writeErr))
	addr := deadlineServer(t, mux)

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n") // ...and never read

	select {
	case err := <-writeErr:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("want deadline error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler still blocked writing to a client that stopped reading")
	}
}

// bigHandler writes 128 MB (far beyond socket buffers and flow-control
// windows) and reports the first write error, or nil if all of it was sent.
func bigHandler(writeErr chan<- error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 64<<10)
		for range 2048 {
			if _, err := w.Write(chunk); err != nil {
				writeErr <- err
				return
			}
		}
		writeErr <- nil
	}
}

// Idle gaps longer than the write deadline must not kill a stream. On HTTP/2
// a write deadline is a timer that resets the stream when it fires, even with
// no write pending, so Deadlines must only arm it during a Write/Flush.
func TestIdleStreamSurvivesDeadlines(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		name := map[bool]string{false: "http1", true: "http2"}[h2]
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
				for _, s := range []string{"a", "b", "c"} {
					io.WriteString(w, s)
					w.(http.Flusher).Flush()
					time.Sleep(3 * testWrite) // idle well past both deadlines
				}
			})
			srv := httptest.NewUnstartedServer(Deadlines(testRead, testWrite, mux))
			srv.EnableHTTP2 = h2
			srv.Config.HTTP2 = HTTP2Config(testWrite)
			srv.StartTLS()
			defer srv.Close()

			res, err := srv.Client().Post(srv.URL+"/stream", "text/plain", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if got := res.ProtoMajor; got != map[bool]int{false: 1, true: 2}[h2] {
				t.Fatalf("negotiated HTTP/%d", got)
			}
			body, err := io.ReadAll(res.Body)
			if err != nil || string(body) != "abc" {
				t.Fatalf("stream body %q, err %v", body, err)
			}
		})
	}
}

// A Go HTTP/2 client that never reads the body: the server blocks on
// flow control and the per-write deadline resets the stream.
func TestStalledReaderCutOffHTTP2FlowControl(t *testing.T) {
	writeErr := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/big", bigHandler(writeErr))
	srv := httptest.NewUnstartedServer(Deadlines(testRead, testWrite, mux))
	srv.EnableHTTP2 = true
	srv.Config.HTTP2 = HTTP2Config(testWrite)
	srv.StartTLS()
	defer srv.Close()

	res, err := srv.Client().Get(srv.URL + "/big") // headers arrive; body is never read
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	select {
	case err := <-writeErr:
		if err == nil {
			t.Fatal("handler wrote 128 MB to a client that never read")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler still blocked on flow control")
	}
}

// A raw HTTP/2 client that opens huge flow-control windows and then stops
// reading TCP entirely. The per-stream write deadline only queues an
// RST_STREAM that can never be written, so the handler stays blocked unless
// the connection-level WriteByteTimeout closes the connection.
func TestStalledTCPReaderHTTP2(t *testing.T) {
	tests := []struct {
		name         string
		writeByte    time.Duration
		wantReleased bool
	}{
		{"without WriteByteTimeout the handler is pinned", 0, false},
		{"with WriteByteTimeout the handler is released", testWrite, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeErr := make(chan error, 1)
			mux := http.NewServeMux()
			mux.HandleFunc("/big", bigHandler(writeErr))
			srv := httptest.NewUnstartedServer(Deadlines(testRead, testWrite, mux))
			srv.EnableHTTP2 = true
			cfg := HTTP2Config(testWrite)
			cfg.WriteByteTimeout = tt.writeByte
			srv.Config.HTTP2 = cfg
			srv.StartTLS()
			defer srv.Close()

			conn := stalledH2Client(t, srv.Listener.Addr().String(), "/big")
			defer conn.Close()

			select {
			case err := <-writeErr:
				if !tt.wantReleased {
					t.Fatalf("expected handler to stay pinned, got %v", err)
				}
				if err == nil {
					t.Fatal("handler wrote 128 MB to a client that never read")
				}
			case <-time.After(3 * time.Second):
				if tt.wantReleased {
					t.Fatal("handler still pinned by a client that stopped reading TCP")
				}
			}
		})
	}
}

// stalledH2Client speaks just enough HTTP/2 to request path with maximal
// flow-control windows, then never reads from the socket.
func stalledH2Client(t *testing.T, addr, path string) net.Conn {
	t.Helper()
	raw, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	raw.(*net.TCPConn).SetReadBuffer(4096)
	c := tls.Client(raw, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
	if err := c.Handshake(); err != nil {
		t.Fatal(err)
	}
	if p := c.ConnectionState().NegotiatedProtocol; p != "h2" {
		t.Fatalf("negotiated %q", p)
	}

	frame := func(typ, flags byte, stream uint32, payload []byte) []byte {
		f := make([]byte, 9, 9+len(payload))
		n := len(payload)
		f[0], f[1], f[2] = byte(n>>16), byte(n>>8), byte(n)
		f[3], f[4] = typ, flags
		binary.BigEndian.PutUint32(f[5:], stream)
		return append(f, payload...)
	}
	const maxWindow = 1<<31 - 1
	settings := binary.BigEndian.AppendUint16(nil, 0x4) // SETTINGS_INITIAL_WINDOW_SIZE
	settings = binary.BigEndian.AppendUint32(settings, maxWindow)
	windowUpdate := binary.BigEndian.AppendUint32(nil, maxWindow-65535)

	// HPACK: :method GET (static 2), :scheme https (static 7),
	// :path literal (name index 4), :authority literal (name index 1).
	hdr := []byte{0x82, 0x87, 0x04, byte(len(path))}
	hdr = append(hdr, path...)
	hdr = append(hdr, 0x01, 1, 'x')

	var out []byte
	out = append(out, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"...)
	out = append(out, frame(0x4, 0, 0, settings)...)     // SETTINGS
	out = append(out, frame(0x8, 0, 0, windowUpdate)...) // WINDOW_UPDATE (connection)
	out = append(out, frame(0x1, 0x5, 1, hdr)...)        // HEADERS, END_STREAM|END_HEADERS
	if _, err := c.Write(out); err != nil {
		t.Fatal(err)
	}
	return c // caller never reads
}

// ---------- LimitedListener ----------

type acceptor struct {
	ln       *LimitedListener
	accepted chan net.Conn
}

func newAcceptor(t *testing.T, limits ConnLimits) *acceptor {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := &acceptor{ln: LimitListener(raw, limits), accepted: make(chan net.Conn, 16)}
	t.Cleanup(func() { a.ln.Close() })
	go func() {
		for {
			c, err := a.ln.Accept()
			if err != nil {
				return
			}
			a.accepted <- c
		}
	}()
	return a
}

func (a *acceptor) dial(t *testing.T) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", a.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// serverSide waits for the server side of the next accepted connection.
func (a *acceptor) serverSide(t *testing.T) net.Conn {
	t.Helper()
	select {
	case c := <-a.accepted:
		return c
	case <-time.After(2 * time.Second):
		t.Fatal("connection not accepted")
		return nil
	}
}

// closedByServer reports whether the server closed c (EOF) rather than holding it open.
func closedByServer(c net.Conn) bool {
	c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	_, err := c.Read(make([]byte, 1))
	return errors.Is(err, io.EOF)
}

func TestLimitListenerRejectsWhenNoneIdle(t *testing.T) {
	a := newAcceptor(t, ConnLimits{PerClient: 2, PerGroup: 100, Total: 100})
	c1, _ := a.dial(t), a.dial(t)
	a.serverSide(t)
	a.serverSide(t)

	if c3 := a.dial(t); !closedByServer(c3) {
		t.Fatal("third connection from the same client should be rejected")
	}
	if closedByServer(c1) {
		t.Fatal("first connection should stay open")
	}
}

func TestLimitListenerEvictsOldestIdle(t *testing.T) {
	a := newAcceptor(t, ConnLimits{PerClient: 100, PerGroup: 100, Total: 2})
	c1, c2 := a.dial(t), a.dial(t)
	s1, s2 := a.serverSide(t), a.serverSide(t)

	// s1 went idle first, then s2; both idle.
	a.ln.ConnState(s1, http.StateIdle)
	time.Sleep(5 * time.Millisecond)
	a.ln.ConnState(s2, http.StateIdle)

	c3 := a.dial(t)
	a.serverSide(t)
	if !closedByServer(c1) {
		t.Fatal("oldest idle connection should have been evicted")
	}
	if closedByServer(c2) {
		t.Fatal("newer idle connection should survive")
	}
	if closedByServer(c3) {
		t.Fatal("new connection should be admitted")
	}

	// An active connection is never evicted.
	a.ln.ConnState(s2, http.StateActive)
	if c4 := a.dial(t); !closedByServer(c4) {
		t.Fatal("no idle connection to evict: new connection should be rejected")
	}
}

func TestLimitListenerReleasesSlotsOnClose(t *testing.T) {
	a := newAcceptor(t, ConnLimits{PerClient: 1, PerGroup: 100, Total: 100})
	for range 5 { // would leak and lock out after the first round if Close didn't release
		c := a.dial(t)
		s := a.serverSide(t)
		s.Close()
		c.Close()
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLimitListenerGroupCap(t *testing.T) {
	l := LimitListener(nil, ConnLimits{PerClient: 2, PerGroup: 3, Total: 100})
	mk := func(addr string) *limitedConn {
		c := &limitedConn{l: l}
		c.client.Key, c.client.Group = addr, "2001:db8::/64"
		return c
	}
	for i, addr := range []string{"2001:db8::1", "2001:db8::2", "2001:db8::3"} {
		if _, ok := l.admit(mk(addr)); !ok {
			t.Fatalf("conn %d within group cap rejected", i)
		}
	}
	if _, ok := l.admit(mk("2001:db8::4")); ok {
		t.Fatal("fourth address in the same /64 should hit the group cap")
	}
	other := &limitedConn{l: l}
	other.client.Key, other.client.Group = "2001:db8:1::1", "2001:db8:1::/64"
	if _, ok := l.admit(other); !ok {
		t.Fatal("a different /64 must not be affected")
	}
}
