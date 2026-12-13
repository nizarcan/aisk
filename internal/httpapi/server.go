// Package httpapi is the optional HTTP server of `aisk run --http`: health,
// the daemon's status, Prometheus metrics and, with --live-usage, usage read
// live from the providers on each request.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/engine"
	"github.com/nizarcan/aisk/internal/metrics"
	"github.com/nizarcan/aisk/internal/provider"
)

// Options configure a Server.
type Options struct {
	Engine  *engine.Engine
	Version string
	Logger  *slog.Logger
	// LiveUsage enables /usage and /usage/{id}.
	LiveUsage bool
	// MinInterval: a successful live read younger than this is reused (0 = never).
	MinInterval time.Duration
	// ProbeTimeout bounds one live read of one account.
	ProbeTimeout time.Duration
	// MaxConcurrency bounds concurrent live reads in /usage (default 8).
	MaxConcurrency int
	// AuthToken, when non-empty, requires `Authorization: Bearer <token>` on
	// every endpoint except /livez.
	AuthToken string
	// LoopbackOnly, when true, rejects non-loopback Host headers to defend
	// against DNS rebinding when bound to a loopback address.
	LoopbackOnly bool
	// Now, Accounts, Account and Provider default to the real clock,
	// account.List, account.Get and provider.Get (tests inject fakes).
	Now      func() time.Time
	Accounts func() ([]*account.Account, error)
	Account  func(id string) (*account.Account, error)
	Provider func(id string) (provider.Provider, error)
}

// Server serves the endpoints.
type Server struct {
	opts    Options
	started time.Time
	live    *liveReader
	mux     *http.ServeMux
	handler http.Handler
}

// New builds a server. ctx bounds live reads that outlive their request.
func New(ctx context.Context, opts Options) *Server {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Accounts == nil {
		opts.Accounts = account.List
		if opts.Account == nil {
			opts.Account = account.Get
		}
	}
	if opts.Provider == nil {
		opts.Provider = provider.Get
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = 10 * time.Second
	}
	if opts.MaxConcurrency <= 0 {
		opts.MaxConcurrency = 8
	}
	s := &Server{opts: opts, started: opts.Now(), mux: http.NewServeMux()}
	s.live = &liveReader{
		base: ctx, now: opts.Now, minInterval: opts.MinInterval, timeout: opts.ProbeTimeout,
		flights: map[string]*flight{},
		observe: func(id string, r liveResult) {
			if r.refreshed {
				opts.Logger.Info("access token was expired; renewed it", "account", id, "via", "live read")
			}
			if r.err == nil && opts.Engine != nil {
				opts.Engine.ObserveUsage(id, r.usage, r.at)
			}
		},
	}

	s.mux.HandleFunc("GET /{$}", s.index)
	s.mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	s.mux.HandleFunc("GET /healthz", s.healthz)
	s.mux.HandleFunc("GET /status", s.statusAll)
	s.mux.HandleFunc("GET /status/{id}", s.statusOne)
	s.mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(metrics.Render(opts.Engine, opts.Version)))
	})
	s.mux.HandleFunc("GET /usage", s.usageAll)
	s.mux.HandleFunc("GET /usage/{id}", s.usageOne)
	s.handler = s.wrap(s.mux)
	return s
}

func (s *Server) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.opts.LoopbackOnly && !isLoopbackHostHeader(r.Host) {
			writeError(w, http.StatusForbidden, "forbidden Host header")
			return
		}
		if s.opts.AuthToken != "" && r.URL.Path != "/livez" {
			got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.opts.AuthToken)) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="aisk"`)
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHostHeader(hostport string) bool {
	if hostport == "" {
		return true
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return IsLoopback(host)
}

// Handler is the router with security middleware applied.
func (s *Server) Handler() http.Handler { return s.handler }

// Evict removes cached live-usage state for a deleted or renamed account.
func (s *Server) Evict(id string) { s.live.evict(id) }

// Serve serves on ln until ctx ends.
func Serve(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// IsLoopback reports whether host only accepts local connections.
func IsLoopback(host string) bool {
	h := strings.TrimSuffix(strings.TrimSpace(host), ".")
	h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	eps := []string{"/livez", "/healthz", "/status", "/status/{provider:name}", "/metrics"}
	if s.opts.LiveUsage {
		eps = append(eps, "/usage", "/usage/{provider:name}")
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": "aisk", "version": s.opts.Version, "endpoints": eps})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		http.Error(w, "internal encoding error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(append(raw, '\n'))
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
