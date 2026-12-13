package engine

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/state"
)

const (
	rescanInterval = time.Minute
	pollSlice      = 30 * time.Second
)

// Run supervises one goroutine per registered account until ctx ends. The
// registry is rescanned every minute, so `aisk login` / `aisk remove` take
// effect without a restart.
func (e *Engine) Run(ctx context.Context) error {
	log := e.opts.Logger
	type worker struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	workers := map[string]*worker{}
	var wg sync.WaitGroup

	scan := func() {
		accts, err := account.List()
		e.scanned(err)
		if err != nil {
			log.Error("account scan failed", "err", err)
			return
		}
		seen := map[string]bool{}
		for _, a := range accts {
			id := a.ID()
			seen[id] = true
			if _, ok := workers[id]; ok {
				continue
			}
			p, err := provider.Get(a.Provider)
			if err != nil {
				log.Error("skipping account", "account", id, "err", err)
				continue
			}
			if st, err := state.Load(a); err == nil || errors.Is(err, state.ErrCorrupt) {
				if err != nil {
					log.Warn("corrupt state file backed up; starting fresh", "account", id, "err", err)
				}
				e.Record(a, p, st)
			}
			e.setStarted(id)
			wctx, cancel := context.WithCancel(ctx)
			w := &worker{cancel: cancel, done: make(chan struct{})}
			workers[id] = w
			log.Info("account started", "account", id, "model", provider.Model(p, a), "adopted", a.Adopted)
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer close(w.done)
				e.loop(wctx, a, p)
			}()
		}
		for id, w := range workers {
			if !seen[id] {
				log.Info("account removed", "account", id)
				w.cancel()
				delete(workers, id)
				e.Forget(id)
			}
		}
	}

	e.Beat()
	scan()
	tick := time.NewTicker(rescanInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return nil
		case <-tick.C:
			e.Beat()
			scan()
		}
	}
}

// loop runs Step for one account, sleeping in slices so pause/resume and
// manual pings (which change the state file) are noticed promptly.
func (e *Engine) loop(ctx context.Context, a *account.Account, p provider.Provider) {
	log := e.opts.Logger.With("account", a.ID())
	for {
		d, st, err := e.Step(ctx, a, p, false)
		if ctx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, account.ErrNotFound):
			log.Debug("account unregistered; waiting for the rescan to stop it")
		case err != nil:
			log.Error("cycle failed", "err", err)
		default:
			log.Info("next check", "in", d.Round(time.Second).String(), "at", time.Now().Add(d).UTC().Format(time.RFC3339), "state", Describe(st))
		}
		paused := state.Paused(a)
		mtime := state.ModTime(a)
		deadline := time.Now().Add(d)
		for {
			left := time.Until(deadline)
			if left <= 0 {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(min(left, pollSlice)):
			}
			if state.Paused(a) != paused || !state.ModTime(a).Equal(mtime) {
				log.Info("state changed outside the daemon; re-checking")
				break
			}
		}
	}
}

// DaemonLock prevents two daemons for the same state directory.
func DaemonLock(stateDir string) (*state.Lock, error) {
	return state.LockFile(filepath.Join(stateDir, "daemon.lock"), false)
}
