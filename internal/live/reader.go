// Package live reads usage from the providers on demand, outside the engine's
// own schedule. The HTTP server and the alerts share one Reader, so they never
// query the same account twice at once.
package live

import (
	"context"
	"sync"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/window"
)

// Result is one finished read.
type Result struct {
	Usage *window.Usage
	Err   error
	At    time.Time // when the read finished
	Took  time.Duration
	// Refreshed: the read renewed an expired access token first.
	Refreshed bool
}

// Options configure a Reader.
type Options struct {
	// Timeout bounds one read of one account (default 10s).
	Timeout time.Duration
	// Observe is called with every finished read, before it is returned.
	Observe func(id string, r Result)
	// Now is the clock (tests inject a fake one).
	Now func() time.Time
}

// flight is one read of one account; concurrent callers share it.
type flight struct {
	done chan struct{}
	res  Result
}

// Reader reads usage endpoints. Callers asking for an account whose read is in
// flight wait for that read instead of starting another.
type Reader struct {
	base context.Context
	opts Options

	mu sync.Mutex
	// flights holds the running or last successful read of each account.
	flights map[string]*flight
}

// NewReader builds a reader. ctx bounds reads that outlive their caller.
func NewReader(ctx context.Context, opts Options) *Reader {
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Reader{base: ctx, opts: opts, flights: map[string]*flight{}}
}

// Evict drops the kept read of a removed or renamed account.
func (r *Reader) Evict(id string) {
	r.mu.Lock()
	delete(r.flights, id)
	r.mu.Unlock()
}

// Read returns a's usage. A successful read younger than maxAge is reused, and
// cached reports that. err is only set when ctx ends first; a failed read is in
// Result.Err. The read itself is bounded by the reader's context and timeout,
// not by ctx, so a caller that leaves does not cancel it for the others.
func (r *Reader) Read(ctx context.Context, a *account.Account, p provider.Provider, maxAge time.Duration) (res Result, cached bool, err error) {
	id := a.ID()
	r.mu.Lock()
	f := r.flights[id]
	if f != nil {
		select {
		case <-f.done:
			if r.opts.Now().Sub(f.res.At) < maxAge {
				r.mu.Unlock()
				return f.res, true, nil
			}
			f = nil
		default: // in flight: join it
		}
	}
	if f == nil {
		f = &flight{done: make(chan struct{})}
		r.flights[id] = f
		go r.run(f, a, p)
	}
	r.mu.Unlock()
	select {
	case <-f.done:
		return f.res, false, nil
	case <-ctx.Done():
		return Result{}, false, ctx.Err()
	}
}

func (r *Reader) run(f *flight, a *account.Account, p provider.Provider) {
	id := a.ID()
	start := r.opts.Now()
	ctx, cancel := context.WithTimeout(r.base, r.opts.Timeout)
	u, refreshed, err := provider.ProbeFresh(ctx, p, a)
	cancel()
	end := r.opts.Now()
	f.res = Result{Usage: u, Err: err, At: end, Took: end.Sub(start), Refreshed: refreshed}
	if err != nil {
		// Failures are not kept: the next caller reads again.
		r.mu.Lock()
		if r.flights[id] == f {
			delete(r.flights, id)
		}
		r.mu.Unlock()
	}
	// Observe before releasing the callers, so what a read did (logs, /status)
	// is in place when they continue.
	if r.opts.Observe != nil {
		r.opts.Observe(id, f.res)
	}
	close(f.done)
}
