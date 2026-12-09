// Command tnchi-chat runs a self-contained LAN chat server over HTTPS.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"tnchi.com/local-chat/internal/auth"
	"tnchi.com/local-chat/internal/chat"
	"tnchi.com/local-chat/internal/files"
	"tnchi.com/local-chat/internal/rpc"
	"tnchi.com/local-chat/internal/server"
	"tnchi.com/local-chat/internal/store"
	"tnchi.com/local-chat/internal/tlscert"
	"tnchi.com/local-chat/web"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// Connection caps. Browsers use at most ~6 HTTP/1.1 connections per origin,
// or one HTTP/2 connection. At a cap, the oldest idle connection in that scope
// is evicted first (see server.LimitedListener).
var connLimits = server.ConnLimits{
	PerClient: 16,   // per IPv4 address / IPv6 address
	PerGroup:  256,  // per IPv6 /64 (typically the whole LAN)
	Total:     4096, // Go raises the open-file soft limit to the hard limit at startup
}

type config struct {
	addr         string
	dataDir      string
	pin          string
	adminPIN     string
	maxUploadMB  int64
	httpRedirect string
	verbose      bool
}

func main() {
	var cfg config
	var showVersion bool
	flag.StringVar(&cfg.addr, "addr", ":8443", "HTTPS listen address")
	flag.StringVar(&cfg.dataDir, "data-dir", "./tnchi-data", "directory for the database, uploads and TLS keys")
	flag.StringVar(&cfg.pin, "pin", "", "join PIN (random 12 digits if empty; spaces and dashes are ignored)")
	flag.StringVar(&cfg.adminPIN, "admin-pin", "", fmt.Sprintf("admin PIN, for signing users out and disabling them (random %d digits if empty; at least %d characters)", auth.DefaultPINDigits, auth.RecommendedPINLength))
	flag.Int64Var(&cfg.maxUploadMB, "max-upload", 100, "max upload size in MB")
	flag.StringVar(&cfg.httpRedirect, "http-redirect", "", "optional plain-HTTP address (e.g. :8080) that serves /ca.crt and redirects to HTTPS")
	flag.BoolVar(&cfg.verbose, "v", false, "debug logging (logs every request)")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Println("tnchi-chat", version)
		return
	}

	log := newLogger(cfg.verbose)
	if err := run(cfg, log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(cfg config, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.maxUploadMB < 1 {
		return errors.New("-max-upload must be at least 1")
	}
	_, port, err := net.SplitHostPort(cfg.addr)
	if err != nil {
		return fmt.Errorf("invalid -addr %q: %w", cfg.addr, err)
	}
	if err := os.MkdirAll(cfg.dataDir, 0o700); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	operatorPIN := cfg.pin != ""
	if operatorPIN {
		cfg.pin = auth.NormalizePIN(cfg.pin)
		if len(cfg.pin) < auth.MinPINLength {
			return fmt.Errorf("-pin must be at least %d characters (spaces and dashes don't count)", auth.MinPINLength)
		}
	} else {
		cfg.pin = auth.RandomPIN(auth.DefaultPINDigits)
	}
	// The admin PIN is never rotated, so an operator-chosen one must be long.
	if cfg.adminPIN != "" {
		cfg.adminPIN = auth.NormalizePIN(cfg.adminPIN)
		if len(cfg.adminPIN) < auth.RecommendedPINLength {
			return fmt.Errorf("-admin-pin must be at least %d characters (spaces and dashes don't count)", auth.RecommendedPINLength)
		}
		if cfg.adminPIN == cfg.pin {
			return errors.New("-admin-pin must differ from -pin")
		}
	} else {
		for cfg.adminPIN == "" || cfg.adminPIN == cfg.pin {
			cfg.adminPIN = auth.RandomPIN(auth.DefaultPINDigits)
		}
	}

	ips, dns := tlscert.DefaultSANs()
	certs, err := tlscert.Ensure(filepath.Join(cfg.dataDir, "tls"), ips, dns, time.Now())
	if err != nil {
		return fmt.Errorf("tls: %w", err)
	}

	st, err := store.Open(ctx, cfg.dataDir)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer st.Close()

	hub := chat.NewHub(64)
	authn := auth.New(cfg.pin, cfg.adminPIN, st)
	if operatorPIN {
		// Only a PIN the operator chose can be weak; generated PINs never rotate.
		authn.RotateOnceUnderAttack(func(newPIN string) {
			// The PIN goes to the operator's console only, never to the logger.
			fmt.Printf("\n  !! %d wrong PINs within %s: your -pin was replaced with a generated one.\n  New join PIN: %s\n  (Already-joined devices stay signed in. This happens at most once.)\n\n",
				auth.FailureBudget, auth.FailureWindow, auth.FormatPIN(newPIN))
			log.Warn("operator PIN replaced after repeated failures; new PIN printed to console")
		})
	}
	fh, err := files.New(st, hub, filepath.Join(cfg.dataDir, "files"), cfg.maxUploadMB<<20, log)
	if err != nil {
		return err
	}
	svc := rpc.New(st, hub, authn, fh, log)

	handler := server.Handler(server.Routes{
		Register: []func(*http.ServeMux){
			svc.Register,
			func(m *http.ServeMux) { fh.Register(m, authn.Middleware) },
		},
		CAPEM: certs.CAPEM,
		UI:    web.Dist(),
	}, log)

	srv := server.New(cfg.addr, handler, certs.TLSConfig(), log)
	srv.RegisterOnShutdown(hub.Close) // end Subscribe streams so Shutdown can finish

	var redirect *http.Server
	if cfg.httpRedirect != "" {
		redirect = server.RedirectServer(cfg.httpRedirect, port, certs.CAPEM, log)
	}

	go cleanupSessions(ctx, st, log)

	rawLn, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	ln := server.LimitListener(rawLn, connLimits)
	srv.ConnState = ln.ConnState // lets the listener evict idle connections at a cap
	var redirectLn *server.LimitedListener
	if redirect != nil {
		rawRedirect, err := net.Listen("tcp", cfg.httpRedirect)
		if err != nil {
			ln.Close()
			return fmt.Errorf("listen %s: %w", cfg.httpRedirect, err)
		}
		redirectLn = server.LimitListener(rawRedirect, connLimits)
		redirect.ConnState = redirectLn.ConnState
	}

	errc := make(chan error, 2)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	if redirect != nil {
		go func() { errc <- redirect.Serve(redirectLn) }()
	}

	printBanner(certs, cfg)
	if operatorPIN && len(cfg.pin) < auth.RecommendedPINLength {
		fmt.Printf("  Warning: a PIN under %d characters can be guessed by a determined device on\n  the LAN. Omit -pin to use a generated %d-digit PIN.\n\n",
			auth.RecommendedPINLength, auth.DefaultPINDigits)
		log.Warn("operator PIN is shorter than recommended", "recommended_min", auth.RecommendedPINLength)
	}
	log.Info("server started", "addr", cfg.addr, "version", version)

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("listen: %w", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return server.Shutdown(shutdownCtx, srv, redirect)
}

// printBanner writes the join details to stdout for the operator. This is the
// one place the PINs are shown; they never go through the logger.
func printBanner(certs *tlscert.Bundle, cfg config) {
	host, port, _ := net.SplitHostPort(cfg.addr)
	fmt.Println()
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		fmt.Println("  tnchi-chat", version, "is running. Open on any device on this network:")
		for _, ip := range tlscert.LANIPs(certs.IPs) {
			fmt.Printf("    https://%s\n", net.JoinHostPort(ip.String(), port))
		}
		fmt.Printf("    https://%s\n", net.JoinHostPort("localhost", port))
	} else {
		fmt.Println("  tnchi-chat", version, "is running (bound to one address only):")
		fmt.Printf("    https://%s\n", net.JoinHostPort(host, port))
	}
	fmt.Println()
	fmt.Println("  Join PIN:      ", auth.FormatPIN(cfg.pin))
	fmt.Println("  Admin PIN:     ", auth.FormatPIN(cfg.adminPIN), "(keep this to yourself)")
	fmt.Println("  CA fingerprint:", certs.CAFingerprint)
	fmt.Println("  Trust the CA by downloading /ca.crt on each device (see CLAUDE.md).")
	if cfg.httpRedirect != "" {
		fmt.Printf("  Plain HTTP on %s serves /ca.crt and redirects to HTTPS.\n", cfg.httpRedirect)
	}
	fmt.Println()
}

func cleanupSessions(ctx context.Context, st *store.Store, log *slog.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if n, err := st.DeleteExpiredSessions(ctx, now); err != nil {
				log.Warn("session cleanup failed", "err", err)
			} else if n > 0 {
				log.Info("expired sessions removed", "count", n)
			}
		}
	}
}

func newLogger(verbose bool) *slog.Logger {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	if verbose {
		opts.Level = slog.LevelDebug
	}
	if fi, err := os.Stderr.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}
