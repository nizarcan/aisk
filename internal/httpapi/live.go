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
)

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
	res, cached, err := s.opts.Live.Read(ctx, a, p, s.opts.MinInterval)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Cached, out.FetchedAt, out.TookMS = cached, res.At, res.Took.Milliseconds()
	if res.Err == nil {
		out.OK, out.Windows = true, windowsJSON(res.Usage)
		return out
	}
	out.Error = res.Err.Error()
	if errors.Is(res.Err, provider.ErrAuthExpired) {
		out.TokenExpired = true
		out.Error = provider.ExpiredDetail(res.Err)
	}
	if s.opts.Engine != nil {
		if sn, ok := s.opts.Engine.Snapshot(a.ID()); ok && sn.Usage != nil {
			out.LastKnown = &usageJSON{CheckedAt: sn.UsageAt, Windows: windowsJSON(sn.Usage)}
		}
	}
	return out
}

func (s *Server) liveEnabled(w http.ResponseWriter) bool {
	if s.opts.Live == nil {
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
