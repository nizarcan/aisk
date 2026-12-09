// Package httpapi is the optional HTTP server of `aisk run --http`: health,
// the daemon's status, Prometheus metrics and, with --live-usage, usage read
// live from the providers on each request.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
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
	// MinInterval: a live read younger than this is reused (0 = never).
	MinInterval time.Duration
	// ProbeTimeout bounds one live read of one account.
	ProbeTimeout time.Duration
	// Now, Accounts and Provider default to the real clock, account.List
	// and provider.Get (tests inject fakes).
	Now      func() time.Time
	Accounts func() ([]*account.Account, error)
	Provider func(id string) (provider.Provider, error)
}

// Server serves the endpoints.
type Server struct {
	opts    Options
	started time.Time
	live    *liveReader
	mux     *http.ServeMux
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
	}
	if opts.Provider == nil {
		opts.Provider = provider.Get
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = 10 * time.Second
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
		w.Write([]byte("ok\n"))
	})
	s.mux.HandleFunc("GET /healthz", s.healthz)
	s.mux.HandleFunc("GET /status", s.statusAll)
	s.mux.HandleFunc("GET /status/{id}", s.statusOne)
	s.mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Write([]byte(metrics.Render(opts.Engine, opts.Version)))
	})
	s.mux.HandleFunc("GET /usage", s.usageAll)
	s.mux.HandleFunc("GET /usage/{id}", s.usageOne)
	return s
}

// Handler is the router.
func (s *Server) Handler() http.Handler { return s.mux }

// Serve serves on ln until ctx ends.
func Serve(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// IsLoopback reports whether host only accepts local connections.
func IsLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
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
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
