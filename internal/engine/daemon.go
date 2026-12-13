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
// registry is rescanned periodically and whenever TriggerScan/TriggerAccount
// is signaled, so `aisk login`, `aisk remove`, `aisk pause`, etc. take effect
// immediately without a restart.
func (e *Engine) Run(ctx context.Context) error {
	log := e.opts.Logger
	type worker struct {
		cancel context.CancelFunc
		done   chan struct{}
		wake   chan struct{}
	}
	workers := map[string]*worker{}
	var stopMu sync.Mutex
	stopping := map[string]*worker{}
	var wg sync.WaitGroup

	scan := func() {
		accts, loadErrs, err := account.ListPartial()
		if err != nil {
			e.scanned(err)
			log.Error("account scan failed", "err", err)
			return
		}
		if len(loadErrs) > 0 {
			errs := make([]error, len(loadErrs))
			for i, le := range loadErrs {
				log.Error("corrupt account skipped", "dir", le.Dir, "err", le.Err)
				errs[i] = le
			}
			e.scanned(errors.Join(errs...))
		} else {
			e.scanned(nil)
		}

		seen := map[string]bool{}
		for _, a := range accts {
			id := a.ID()
			seen[id] = true
			if _, ok := workers[id]; ok {
				continue
			}
			stopMu.Lock()
			_, isStopping := stopping[id]
			stopMu.Unlock()
			if isStopping {
				// Previous worker for this ID is still draining; start on next scan.
				continue
			}
			p, err := e.opts.Provider(a.Provider)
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
			w := &worker{cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1)}
			workers[id] = w
			log.Info("account started", "account", id, "model", provider.Model(p, a), "adopted", a.Adopted)
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer close(w.done)
				e.loop(wctx, a, p, w.wake)
			}()
		}
		for id, w := range workers {
			if !seen[id] {
				log.Info("account removed", "account", id)
				w.cancel()
				delete(workers, id)
				stopMu.Lock()
				stopping[id] = w
				stopMu.Unlock()
				wg.Add(1)
				go func(id string, w *worker) {
					defer wg.Done()
					<-w.done
					e.Forget(id)
					stopMu.Lock()
					if stopping[id] == w {
						delete(stopping, id)
					}
					stopMu.Unlock()
					// Re-scan in case an account with the same ID was re-added
					// while this worker was draining.
					e.TriggerScan()
				}(id, w)
			}
		}
	}

	e.Beat()
	scan()
	tick := time.NewTicker(e.opts.RescanInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			for _, w := range workers {
				w.cancel()
			}
			wg.Wait()
			return nil
		case <-tick.C:
			e.Beat()
			scan()
		case <-e.scanCh:
			scan()
		case id := <-e.wakeCh:
			if w, ok := workers[id]; ok {
				select {
				case w.wake <- struct{}{}:
				default:
				}
			}
		}
	}
}

// loop runs Step for one account, sleeping until the next check while watching
// both instant wakeup signals and periodic state/pause file checks.
func (e *Engine) loop(ctx context.Context, a *account.Account, p provider.Provider, wake <-chan struct{}) {
	log := e.opts.Logger.With("account", a.ID())
	timer := time.NewTimer(0)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	for {
		res, err := e.Step(ctx, a, p, false)
		if ctx.Err() != nil {
			return
		}
		d := time.Minute
		switch {
		case errors.Is(err, account.ErrNotFound):
			log.Debug("account unregistered; waiting for the rescan to stop it")
		case err != nil:
			log.Error("cycle failed", "err", err)
		default:
			d = res.Wait
			log.Info("next check", "in", d.Round(time.Second).String(), "at", e.now().Add(d).UTC().Format(time.RFC3339), "state", Describe(res.State))
		}
		paused := state.Paused(a)
		mtime := state.ModTime(a)
		deadline := e.now().Add(d)
		for {
			left := deadline.Sub(e.now())
			if left <= 0 {
				break
			}
			slice := min(left, e.opts.PollSlice)
			timer.Reset(slice)
			select {
			case <-ctx.Done():
				return
			case <-wake:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				log.Info("woken by control signal; re-checking")
				goto nextStep
			case <-timer.C:
			}
			if state.Paused(a) != paused || !state.ModTime(a).Equal(mtime) {
				log.Info("state changed outside the daemon; re-checking")
				break
			}
		}
	nextStep:
	}
}

// DaemonLock prevents two daemons for the same state directory.
func DaemonLock(stateDir string) (*state.Lock, error) {
	return state.LockFile(filepath.Join(stateDir, "daemon.lock"), false)
}
