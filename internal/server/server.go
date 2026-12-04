// Package server assembles the HTTP handler tree and the TLS http.Server.
package server

import (
	"context"
	"crypto/tls"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path"
	"strings"
	"time"
)

// Routes is everything the top-level mux serves.
type Routes struct {
	// Register mounts API routes (Connect services, /files) on the mux.
	Register []func(*http.ServeMux)
	// CAPEM is served at /ca.crt so devices can install and trust the CA.
	CAPEM []byte
	// UI is the built SPA (web/dist).
	UI fs.FS
}

const (
	// RequestReadTimeout bounds how long a client may take to send a request
	// body (uploads extend it as data arrives).
	RequestReadTimeout = 15 * time.Second
	// WriteStallTimeout bounds how long any single response write may block.
	WriteStallTimeout = 30 * time.Second
)

// Handler builds the full handler: API routes, /ca.crt, SPA, wrapped in
// recovery, logging and security headers.
func Handler(rt Routes, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	for _, reg := range rt.Register {
		reg(mux)
	}
	mux.Handle("GET /ca.crt", CAHandler(rt.CAPEM))
	// Method-less on purpose: "GET /" would conflict with Connect's method-less
	// "/pkg.Service/" prefixes under ServeMux precedence rules. SPA checks the method.
	mux.Handle("/", SPA(rt.UI))
	return Recover(log, Logging(log, SecurityHeaders(
		Deadlines(RequestReadTimeout, WriteStallTimeout, mux))))
}

// New returns an http.Server for addr. There is deliberately no ReadTimeout or
// WriteTimeout: Subscribe streams are long-lived and uploads may be large.
// Headers (and the TLS handshake) are bounded by ReadHeaderTimeout, idle
// keep-alives by IdleTimeout, request bodies / response writes per request by
// Deadlines, and stalled HTTP/2 connections by HTTP2Config. Serve it on a
// LimitedListener and set ConnState to the listener's ConnState.
func New(addr string, h http.Handler, tlsCfg *tls.Config, log *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		HTTP2:             HTTP2Config(WriteStallTimeout),
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}

// RedirectServer serves plain HTTP on addr: /ca.crt (so a device can fetch
// the CA before trusting it) and a redirect to HTTPS on httpsPort for all else.
func RedirectServer(addr, httpsPort string, caPEM []byte, log *slog.Logger) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /ca.crt", CAHandler(caPEM))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
		target := "https://" + net.JoinHostPort(host, httpsPort) + r.URL.RequestURI()
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}

// CAHandler serves the CA certificate in a form iOS/Android/desktop recognise.
func CAHandler(caPEM []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="tnchi-chat-ca.crt"`)
		_, _ = w.Write(caPEM)
	})
}

// SPA serves static files from ui and falls back to index.html for client-side
// routes. Hashed assets under /assets/ are cached forever; index.html never.
func SPA(ui fs.FS) http.Handler {
	files := http.FileServerFS(ui)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p != "" && p != "index.html" {
			if fi, err := fs.Stat(ui, p); err == nil && !fi.IsDir() {
				if strings.HasPrefix(p, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				files.ServeHTTP(w, r)
				return
			}
		}
		index, err := fs.ReadFile(ui, "index.html")
		if err != nil {
			http.Error(w, "UI not built: run `make web` and rebuild", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	})
}

const csp = "default-src 'self'; " +
	"img-src 'self' blob: data:; " +
	"style-src 'self' 'unsafe-inline'; " + // React style={} attributes
	"connect-src 'self'; " +
	"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

// SecurityHeaders sets CSP, HSTS and related headers on every response.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

// Logging logs one line per request (after it completes, so streams log at end).
func Logging(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		log.LogAttrs(r.Context(), slog.LevelDebug, "http",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", sw.status),
			slog.Duration("dur", time.Since(start)),
			slog.String("remote", r.RemoteAddr),
		)
	})
}

// Recover turns handler panics into 500s instead of killing the connection silently.
func Recover(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				log.ErrorContext(r.Context(), "panic in handler", "panic", v, "path", r.URL.Path)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// statusWriter records the status code. It implements Flush and Unwrap so
// Connect server-streaming keeps working through the middleware.
type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status, w.wroteHeader = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Shutdown gracefully stops servers, giving in-flight requests until ctx ends.
func Shutdown(ctx context.Context, servers ...*http.Server) error {
	var firstErr error
	for _, s := range servers {
		if s == nil {
			continue
		}
		if err := s.Shutdown(ctx); err != nil {
			_ = s.Close()
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}
