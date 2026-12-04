package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func testHandler(ui fstest.MapFS) http.Handler {
	return Handler(Routes{
		CAPEM: []byte("-----BEGIN CERTIFICATE-----\n"),
		UI:    ui,
		Register: []func(*http.ServeMux){func(m *http.ServeMux) {
			m.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "pong") })
			m.HandleFunc("GET /api/panic", func(w http.ResponseWriter, r *http.Request) { panic("boom") })
			// Connect registers method-less prefixes like this; it must not conflict with the SPA.
			m.HandleFunc("/pkg.v1.Service/", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "rpc") })
		}},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

func TestRouting(t *testing.T) {
	h := testHandler(fstest.MapFS{
		"index.html":      {Data: []byte("<html>app</html>")},
		"assets/app-1.js": {Data: []byte("js")},
	})
	tests := []struct {
		path, wantBody string
		wantStatus     int
	}{
		{"/", "<html>app</html>", 200},
		{"/rooms/abc", "<html>app</html>", 200}, // SPA fallback
		{"/assets/app-1.js", "js", 200},
		{"/api/ping", "pong", 200},
		{"/ca.crt", "-----BEGIN CERTIFICATE-----\n", 200},
		{"/api/panic", "internal error\n", 500},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			rec := get(h, tt.path)
			if rec.Code != tt.wantStatus || rec.Body.String() != tt.wantBody {
				t.Fatalf("got %d %q", rec.Code, rec.Body)
			}
			if rec.Header().Get("Content-Security-Policy") == "" {
				t.Error("missing CSP")
			}
		})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/pkg.v1.Service/Method", nil))
	if rec.Body.String() != "rpc" {
		t.Errorf("RPC prefix route: %d %q", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/some/page", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST to SPA: %d", rec.Code)
	}
	if cc := get(h, "/assets/app-1.js").Header().Get("Cache-Control"); cc == "" {
		t.Error("assets should be cacheable")
	}
	if cc := get(h, "/").Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("index Cache-Control = %q", cc)
	}
}

func TestUINotBuilt(t *testing.T) {
	if rec := get(testHandler(fstest.MapFS{}), "/"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestRedirectServer(t *testing.T) {
	s := RedirectServer(":8080", "8443", []byte("CA"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := httptest.NewRequest("GET", "http://192.168.1.5:8080/rooms?x=1", nil)
	rec := httptest.NewRecorder()
	s.Handler.ServeHTTP(rec, req)
	if loc := rec.Header().Get("Location"); loc != "https://192.168.1.5:8443/rooms?x=1" {
		t.Fatalf("Location = %q", loc)
	}
	rec = httptest.NewRecorder()
	s.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://h:8080/ca.crt", nil))
	if rec.Body.String() != "CA" {
		t.Fatalf("ca over http: %q", rec.Body)
	}
}
