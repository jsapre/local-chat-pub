package files

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tnchi.com/local-chat/internal/auth"
	"tnchi.com/local-chat/internal/chat"
	"tnchi.com/local-chat/internal/store"
)

func TestSanitizeName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"report.pdf", "report.pdf"},
		{"../../etc/passwd", "passwd"},
		{`C:\Users\x\evil.exe`, "evil.exe"},
		{"..", "file"},
		{".hidden", "hidden"},
		{"a\x00b\nc.txt", "abc.txt"},
		{`quo"te.txt`, "quote.txt"},
		{"", "file"},
		{"日本語.txt", "日本語.txt"},
		{strings.Repeat("é", 200), strings.Repeat("é", 127)}, // 2 bytes each, ≤255
	}
	for _, tt := range tests {
		if got := SanitizeName(tt.in); got != tt.want {
			t.Errorf("SanitizeName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

type env struct {
	mux    *http.ServeMux
	cookie *http.Cookie
	roomID string
	dir    string
	hub    *chat.Hub
}

func setup(t *testing.T, maxBytes int64) env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	a := auth.New("1", "", st)
	_, cookie, err := a.Join(ctx, "1", "u", "ip")
	if err != nil {
		t.Fatal(err)
	}
	rooms, _ := st.ListRooms(ctx)
	hub := chat.NewHub(8)
	dir := t.TempDir()
	h, err := New(st, hub, dir, maxBytes, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux, a.Middleware)
	return env{mux: mux, cookie: cookie, roomID: rooms[0].ID, dir: dir, hub: hub}
}

func multipartBody(t *testing.T, filename string, content []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	fw.Write(content)
	mw.Close()
	return &buf, mw.FormDataContentType()
}

func (e env) do(req *http.Request, withCookie bool) *httptest.ResponseRecorder {
	if withCookie {
		req.AddCookie(e.cookie)
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec
}

func TestUploadDownloadRoundTrip(t *testing.T) {
	e := setup(t, 1<<20)
	sub := e.hub.Subscribe(e.roomID, store.User{ID: "watcher"})
	<-sub.C // presence

	body, ctype := multipartBody(t, "../notes.txt", []byte("hello world"))
	req := httptest.NewRequest("POST", "/files/upload/"+e.roomID, body)
	req.Header.Set("Content-Type", ctype)

	if rec := e.do(req.Clone(context.Background()), false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated upload: %d", rec.Code)
	}
	rec := e.do(req, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload status %d: %s", rec.Code, rec.Body)
	}

	ev := <-sub.C
	if ev.Message == nil || ev.Message.File == nil || ev.Message.File.Name != "notes.txt" {
		t.Fatalf("published event wrong: %+v", ev)
	}
	f := ev.Message.File

	blob := filepath.Join(e.dir, f.SHA256)
	if fi, err := os.Stat(blob); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("blob stat: %v %v", fi, err)
	}

	rec = e.do(httptest.NewRequest("GET", "/files/"+f.ID, nil), true)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello world" {
		t.Fatalf("download: %d %q", rec.Code, rec.Body)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing nosniff")
	}
	if rec := e.do(httptest.NewRequest("GET", "/files/nope", nil), true); rec.Code != http.StatusNotFound {
		t.Errorf("missing file: %d", rec.Code)
	}
}

func TestUploadTooLarge(t *testing.T) {
	e := setup(t, 10)
	body, ctype := multipartBody(t, "big.bin", bytes.Repeat([]byte("x"), 11))
	req := httptest.NewRequest("POST", "/files/upload/"+e.roomID, body)
	req.Header.Set("Content-Type", ctype)
	if rec := e.do(req, true); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	entries, _ := os.ReadDir(e.dir)
	if len(entries) != 0 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestUploadUnknownRoom(t *testing.T) {
	e := setup(t, 1<<20)
	body, ctype := multipartBody(t, "a.txt", []byte("a"))
	req := httptest.NewRequest("POST", "/files/upload/nope", body)
	req.Header.Set("Content-Type", ctype)
	if rec := e.do(req, true); rec.Code != http.StatusNotFound {
		t.Fatalf("status %d", rec.Code)
	}
}
