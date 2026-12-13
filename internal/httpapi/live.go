package httpapi

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/window"
)

type liveResult struct {
	usage *window.Usage
	err   error
	at    time.Time // when the read finished
	took  time.Duration
	// refreshed: the read renewed an expired access token first.
	refreshed bool
}

// flight is one read of one account; concurrent requests share it.
type flight struct {
	done chan struct{}
	res  liveResult
}

// liveReader reads usage endpoints on demand. Requests for an account whose
// read is in flight wait for that read instead of starting another, and a
// successful finished read younger than minInterval is reused.
type liveReader struct {
	base        context.Context
	now         func() time.Time
	minInterval time.Duration
	timeout     time.Duration
	observe     func(id string, r liveResult)

	mu      sync.Mutex
	flights map[string]*flight
}

func (l *liveReader) evict(id string) {
	l.mu.Lock()
	delete(l.flights, id)
	l.mu.Unlock()
}

// pruneLocked removes expired finished flights so removed/renamed accounts do
// not accumulate in memory.
func (l *liveReader) pruneLocked(now time.Time) {
	for id, f := range l.flights {
		select {
		case <-f.done:
			if l.minInterval <= 0 || f.res.err != nil || now.Sub(f.res.at) >= l.minInterval {
				delete(l.flights, id)
			}
		default:
		}
	}
}

// read returns a live result for a; cached is true when a finished read was
// reused. The read itself is bounded by the server's context and the probe
// timeout, not by ctx, so a client that disconnects does not cancel it for
// the requests sharing it.
func (l *liveReader) read(ctx context.Context, a *account.Account, p provider.Provider) (res liveResult, cached bool, err error) {
	id := a.ID()
	l.mu.Lock()
	now := l.now()
	f := l.flights[id]
	if f != nil {
		select {
		case <-f.done:
			// Only reuse successful reads within minInterval; transient errors
			// are not negative-cached.
			if l.minInterval > 0 && f.res.err == nil && now.Sub(f.res.at) < l.minInterval {
				l.mu.Unlock()
				return f.res, true, nil
			}
			f = nil
		default: // in flight: join it
		}
	}
	if f == nil {
		l.pruneLocked(now)
		f = &flight{done: make(chan struct{})}
		l.flights[id] = f
		go func(f *flight) {
			start := l.now()
			pctx, cancel := context.WithTimeout(l.base, l.timeout)
			u, refreshed, perr := provider.ProbeFresh(pctx, p, a)
			cancel()
			end := l.now()
			f.res = liveResult{usage: u, err: perr, at: end, took: end.Sub(start), refreshed: refreshed}
			// Observe before releasing the waiters, so what a read did
			// (logs, /status) is in place when its response is sent.
			if l.observe != nil {
				l.observe(id, f.res)
			}
			close(f.done)
			if l.minInterval <= 0 || perr != nil {
				l.mu.Lock()
				if l.flights[id] == f {
					delete(l.flights, id)
				}
				l.mu.Unlock()
			}
		}(f)
	}
	l.mu.Unlock()
	select {
	case <-f.done:
		return f.res, false, nil
	case <-ctx.Done():
		return liveResult{}, false, ctx.Err()
	}
}

type liveAccount struct {
	ID           string       `json:"id"`
	Provider     string       `json:"provider"`
	Name         string       `json:"name"`
	OK           bool         `json:"ok"`
	Cached       bool         `json:"cached"`
	FetchedAt    time.Time    `json:"fetched_at,omitzero"`
	TookMS       int64        `json:"took_ms"`
	Error        string       `json:"error,omitempty"`
	TokenExpired bool         `json:"token_expired,omitempty"`
	Windows      []windowJSON `json:"windows,omitempty"`
	// LastKnown is the daemon's newest report, when the live read failed.
	LastKnown *usageJSON `json:"last_known,omitempty"`
}

type liveDoc struct {
	FetchedAt time.Time     `json:"fetched_at"`
	Accounts  []liveAccount `json:"accounts"`
}

func (s *Server) liveOne(ctx context.Context, a *account.Account) liveAccount {
	out := liveAccount{ID: a.ID(), Provider: a.Provider, Name: a.Name}
	p, err := s.opts.Provider(a.Provider)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	res, cached, err := s.live.read(ctx, a, p)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Cached, out.FetchedAt, out.TookMS = cached, res.at, res.took.Milliseconds()
	if res.err == nil {
		out.OK, out.Windows = true, windowsJSON(res.usage)
		return out
	}
	out.Error = res.err.Error()
	if errors.Is(res.err, provider.ErrAuthExpired) {
		out.TokenExpired = true
		out.Error = provider.ExpiredDetail(res.err)
	}
	if s.opts.Engine != nil {
		if sn, ok := s.opts.Engine.Snapshot(a.ID()); ok && sn.Usage != nil {
			out.LastKnown = &usageJSON{CheckedAt: sn.UsageAt, Windows: windowsJSON(sn.Usage)}
		}
	}
	return out
}

func (s *Server) liveEnabled(w http.ResponseWriter) bool {
	if !s.opts.LiveUsage {
		writeError(w, http.StatusNotFound, "live usage is disabled; start the daemon with `aisk run --http --live-usage`")
		return false
	}
	return true
}

// usageAll reads every account concurrently (bounded by MaxConcurrency); 502
// only when all reads failed.
func (s *Server) usageAll(w http.ResponseWriter, r *http.Request) {
	if !s.liveEnabled(w) {
		return
	}
	accts, err := s.opts.Accounts()
	if err != nil && len(accts) == 0 {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slices.SortFunc(accts, func(a, b *account.Account) int { return cmp.Compare(a.ID(), b.ID()) })
	doc := liveDoc{Accounts: make([]liveAccount, len(accts))}
	sem := make(chan struct{}, s.opts.MaxConcurrency)
	var wg sync.WaitGroup
	for i, a := range accts {
		wg.Add(1)
		go func(i int, a *account.Account) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-r.Context().Done():
				doc.Accounts[i] = liveAccount{ID: a.ID(), Provider: a.Provider, Name: a.Name, Error: r.Context().Err().Error()}
				return
			}
			doc.Accounts[i] = s.liveOne(r.Context(), a)
		}(i, a)
	}
	wg.Wait()
	doc.FetchedAt = s.opts.Now()
	code := http.StatusOK
	if len(accts) > 0 {
		code = http.StatusBadGateway
		for _, a := range doc.Accounts {
			if a.OK {
				code = http.StatusOK
				break
			}
		}
	}
	writeJSON(w, code, doc)
}

func (s *Server) usageOne(w http.ResponseWriter, r *http.Request) {
	if !s.liveEnabled(w) {
		return
	}
	id := r.PathValue("id")
	var acct *account.Account
	if s.opts.Account != nil {
		a, err := s.opts.Account(id)
		if errors.Is(err, account.ErrNotFound) {
			writeError(w, http.StatusNotFound, "unknown account "+id)
			return
		}
		if err != nil {
			// Invalid ID format (e.g. missing ':') is also 404 for this route.
			if _, _, perr := account.ParseID(id); perr != nil {
				writeError(w, http.StatusNotFound, "unknown account "+id)
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		acct = a
	} else {
		accts, err := s.opts.Accounts()
		if err != nil && len(accts) == 0 {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, a := range accts {
			if a.ID() == id {
				acct = a
				break
			}
		}
		if acct == nil {
			writeError(w, http.StatusNotFound, "unknown account "+id)
			return
		}
	}
	out := s.liveOne(r.Context(), acct)
	code := http.StatusOK
	if !out.OK {
		code = http.StatusBadGateway
	}
	writeJSON(w, code, out)
}
