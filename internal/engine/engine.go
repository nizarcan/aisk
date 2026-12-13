// Package engine runs the keepalive policy for accounts: probe the usage
// window, ping only once it has lapsed (or was never anchored), confirm the
// new window really started, and sleep to the next boundary.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/state"
	"github.com/nizarcan/aisk/internal/window"
)

const (
	minSleep      = 5 * time.Second
	maxSleep      = 6 * time.Hour
	pausedRetry   = 15 * time.Minute
	budgetRetry   = 30 * time.Minute
	noWindowRetry = 5 * time.Minute
	// postPingProbes is how often the usage endpoint is read after a ping
	// before concluding that no window started.
	postPingProbes = 4
)

// Options configure an Engine.
type Options struct {
	// MaxPingsPerWindow caps unconfirmed pings per window length.
	MaxPingsPerWindow int
	// Now is the clock (tests inject a fake one).
	Now    func() time.Time
	Logger *slog.Logger
	// OnUpdate is called after an account snapshot changes (exporters).
	OnUpdate func()
	// PostPingDelay spaces the re-reads of the usage endpoint after a ping,
	// which can take a moment to show the new window (default 3s).
	PostPingDelay time.Duration
}

// Snapshot is the latest known state of one account, for exporters.
type Snapshot struct {
	Account *account.Account
	Model   string
	State   state.State
	Paused  bool
	// Login is the login lifetime (nil when it cannot be read).
	Login *provider.LoginInfo
	// Usage is the newest full usage report, from the engine's own checks
	// or from live reads (ObserveUsage); nil before the first one.
	Usage   *window.Usage
	UsageAt time.Time
	// Started is when the daemon began supervising the account.
	Started time.Time
	// BusySince is set while a check/ping cycle is running.
	BusySince time.Time
}

// ScanStatus is the health of the account-registry rescans.
type ScanStatus struct {
	LastOK time.Time
	// Error is the last scan's error ("" when it worked), failing since
	// ErrorSince.
	Error      string
	ErrorSince time.Time
}

// Engine applies the policy and keeps snapshots for exporters.
type Engine struct {
	opts      Options
	mu        sync.Mutex
	snaps     map[string]Snapshot
	started   map[string]time.Time
	busy      map[string]time.Time
	scan      ScanStatus
	heartbeat time.Time
}

// New builds an engine with defaults filled in.
func New(opts Options) *Engine {
	if opts.MaxPingsPerWindow <= 0 {
		opts.MaxPingsPerWindow = 3
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.PostPingDelay <= 0 {
		opts.PostPingDelay = 3 * time.Second
	}
	return &Engine{opts: opts, snaps: map[string]Snapshot{}, started: map[string]time.Time{}, busy: map[string]time.Time{}}
}

func (e *Engine) now() time.Time { return e.opts.Now() }

// Beat records daemon liveness.
func (e *Engine) Beat() {
	e.mu.Lock()
	e.heartbeat = e.now()
	e.mu.Unlock()
}

// Snapshots returns the current account snapshots and the last heartbeat.
func (e *Engine) Snapshots() ([]Snapshot, time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Snapshot, 0, len(e.snaps))
	for id, s := range e.snaps {
		s.Started, s.BusySince = e.started[id], e.busy[id]
		out = append(out, s)
	}
	return out, e.heartbeat
}

// Snapshot returns one account's snapshot.
func (e *Engine) Snapshot(id string) (Snapshot, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.snaps[id]
	s.Started, s.BusySince = e.started[id], e.busy[id]
	return s, ok
}

// Scan returns the account-registry scan health.
func (e *Engine) Scan() ScanStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.scan
}

func (e *Engine) scanned(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	if err == nil {
		e.scan = ScanStatus{LastOK: now}
		return
	}
	if e.scan.Error == "" {
		e.scan.ErrorSince = now
	}
	e.scan.Error = err.Error()
}

// Record stores a snapshot (also used to seed state before the first step).
func (e *Engine) Record(a *account.Account, p provider.Provider, st *state.State) {
	login, _ := p.LoginInfo(a)
	e.mu.Lock()
	s := Snapshot{Account: a, Model: provider.Model(p, a), State: *st, Paused: state.Paused(a), Login: login,
		Usage: st.Usage, UsageAt: st.UsageAt}
	// A live read newer than the engine's own check wins.
	if old, ok := e.snaps[a.ID()]; ok && old.UsageAt.After(s.UsageAt) {
		s.Usage, s.UsageAt = old.Usage, old.UsageAt
	}
	e.snaps[a.ID()] = s
	e.mu.Unlock()
	if e.opts.OnUpdate != nil {
		e.opts.OnUpdate()
	}
}

// ObserveUsage records a usage report read outside the engine (live HTTP
// reads). It only updates what is displayed, never the keepalive decisions.
func (e *Engine) ObserveUsage(id string, u *window.Usage, at time.Time) {
	e.mu.Lock()
	s, ok := e.snaps[id]
	if !ok || !at.After(s.UsageAt) {
		e.mu.Unlock()
		return
	}
	s.Usage, s.UsageAt = u, at
	e.snaps[id] = s
	e.mu.Unlock()
	if e.opts.OnUpdate != nil {
		e.opts.OnUpdate()
	}
}

func (e *Engine) setBusy(id string, on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if on {
		e.busy[id] = e.now()
	} else {
		delete(e.busy, id)
	}
}

func (e *Engine) setStarted(id string) {
	e.mu.Lock()
	e.started[id] = e.now()
	e.mu.Unlock()
}

// RefreshLogins re-reads every account's login lifetime and paused flag
// (the CLIs rewrite their credentials when they renew tokens).
func (e *Engine) RefreshLogins() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, s := range e.snaps {
		p, err := provider.Get(s.Account.Provider)
		if err != nil {
			continue
		}
		s.Login, _ = p.LoginInfo(s.Account)
		s.Paused = state.Paused(s.Account)
		e.snaps[id] = s
	}
}

// Forget drops a removed account's snapshot.
func (e *Engine) Forget(id string) {
	e.mu.Lock()
	delete(e.snaps, id)
	delete(e.started, id)
	delete(e.busy, id)
	e.mu.Unlock()
}

func backoff(base, limit time.Duration, failures int) time.Duration {
	d := base
	for i := 1; i < failures && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

func clamp(d time.Duration) time.Duration { return min(max(d, minSleep), maxSleep) }

func ptr(f float64) *float64 { return &f }

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// Step runs one probe/act cycle under the account lock and returns how long
// to wait before the next one. force pings regardless of the window (manual
// `aisk ping --force`).
func (e *Engine) Step(ctx context.Context, a *account.Account, p provider.Provider, force bool) (time.Duration, *state.State, error) {
	// A renamed or removed account is left alone (and its old state
	// directory is not recreated) until the daemon's rescan drops it. The
	// check repeats under the lock, which a rename holds while it moves.
	gone := fmt.Errorf("%w: %s was renamed or removed", account.ErrNotFound, a.ID())
	if !a.Registered() {
		return time.Minute, nil, gone
	}
	e.setBusy(a.ID(), true)
	defer e.setBusy(a.ID(), false)
	lock, err := state.LockAccount(a)
	if err != nil {
		return time.Minute, nil, err
	}
	defer lock.Unlock()
	if !a.Registered() {
		return time.Minute, nil, gone
	}
	st, err := state.Load(a)
	if errors.Is(err, state.ErrCorrupt) {
		e.opts.Logger.Warn("corrupt state file backed up; starting fresh", "account", a.ID(), "err", err)
	} else if err != nil {
		return time.Minute, nil, err
	}
	d := e.step(ctx, a, p, st, force)
	d = clamp(d)
	st.NextCheck = e.now().Add(d)
	if err := state.Save(a, st); err != nil {
		e.opts.Logger.Error("state write failed", "account", a.ID(), "err", err)
	}
	e.Record(a, p, st)
	return d, st, nil
}

// keepUsage stores a successful usage report in the state.
func keepUsage(st *state.State, u *window.Usage, at time.Time) {
	if u.Session.HasUsed {
		st.WindowUsedPercent = ptr(u.Session.UsedPercent)
	}
	st.Usage, st.UsageAt = u, at
}

func (e *Engine) step(ctx context.Context, a *account.Account, p provider.Provider, st *state.State, force bool) time.Duration {
	log := e.opts.Logger.With("account", a.ID())
	params := p.Params()
	now := e.now()
	st.LastCheck = now

	if state.Paused(a) && !force {
		st.Reason = "paused"
		return pausedRetry
	}

	u, refreshed, perr := provider.ProbeFresh(ctx, p, a)
	now = e.now()
	var dec window.Decision
	if refreshed {
		log.Info("access token was expired; renewed it")
	}

	switch {
	case perr == nil:
		if st.ProbeKnown && !st.ProbeOK {
			log.Info("usage check recovered")
		}
		st.ProbeKnown, st.ProbeOK, st.ProbeError = true, true, ""
		st.LastProbeOK, st.ProbeFailures, st.AuthNeedRefresh = now, 0, false
		keepUsage(st, u, now)
		dec = e.judge(st, u.Session, now, params, log)

	case errors.Is(perr, provider.ErrAuthExpired):
		// Routine: the CLI could not renew the token without a ping (or the
		// provider has no way to). Trust the last known window until its
		// end, then ping (which renews the token).
		msg := provider.ExpiredDetail(perr)
		var re *provider.RefreshError
		if errors.As(perr, &re) && st.ProbeError != msg {
			log.Warn("could not renew the expired access token; waiting for the next ping", "err", re.Err)
		}
		st.ProbeKnown, st.ProbeOK, st.AuthNeedRefresh = true, true, true
		st.ProbeError = msg
		if !st.WindowResetsAt.IsZero() && now.Before(st.WindowResetsAt.Add(params.Grace)) {
			dec = window.Decision{Reason: window.ReasonActive, ResetsAt: st.WindowResetsAt, NextAt: st.WindowResetsAt.Add(params.Grace)}
		} else {
			dec = window.Decision{Due: true, Reason: "token-expired", NextAt: now}
		}

	default:
		msg := perr.Error()
		if !st.ProbeKnown || st.ProbeOK || st.ProbeError != msg {
			log.Warn("usage check failed", "err", msg)
		}
		st.ProbeKnown, st.ProbeOK, st.ProbeError = true, false, msg
		st.ProbeFailures++
		if !force {
			st.Reason = "usage check failing"
			return backoff(2*time.Minute, 30*time.Minute, st.ProbeFailures)
		}
		dec = window.Decision{Due: true, Reason: "forced", NextAt: now}
	}

	st.Reason = string(dec.Reason)
	if !dec.Due && !force {
		wait := dec.NextAt
		if st.Pending != nil {
			wait = earliest(wait, st.Pending.CheckAt)
		}
		return wait.Sub(now)
	}
	if force && !dec.Due {
		log.Info("manual ping while a window is running", "resets_at", dec.ResetsAt)
	}

	// Ping budget: never more than MaxPingsPerWindow unconfirmed pings per
	// window length, whatever the provider reports.
	if st.BudgetStart.IsZero() || now.Sub(st.BudgetStart) >= params.Length {
		st.BudgetStart, st.PingsInBudget = now, 0
	}
	if st.PingsInBudget >= e.opts.MaxPingsPerWindow && !force {
		if st.Reason != "ping budget exhausted" {
			log.Error("ping budget exhausted; not pinging until it resets", "pings", st.PingsInBudget, "resets_at", st.BudgetStart.Add(params.Length))
		}
		st.Reason = "ping budget exhausted"
		return min(budgetRetry, st.BudgetStart.Add(params.Length).Sub(now))
	}

	return e.ping(ctx, a, p, st, dec, log)
}

// judge decides on a probed session window, folding in what the state
// already knows: a window we confirmed is trusted even while it still looks
// unused, and a pending ping is given time to be confirmed.
func (e *Engine) judge(st *state.State, w window.Window, now time.Time, params window.Params, log *slog.Logger) window.Decision {
	dec := window.Decide(w, now, params)
	if dec.Due && dec.Reason != window.ReasonProjected {
		return dec // none or lapsed: nothing to trust
	}
	known := !st.WindowResetsAt.IsZero() && window.SameEnd(st.WindowResetsAt, w.ResetsAt)
	active := window.Decision{Reason: window.ReasonActive, ResetsAt: w.ResetsAt, NextAt: w.ResetsAt.Add(params.Grace)}
	if w.Limited {
		active.Reason = window.ReasonLimited
	}

	if p := st.Pending; p != nil {
		if p.ResetsAt.IsZero() && w.ResetsAt.After(p.PingAt) {
			// The window of a ping the endpoint had not shown yet.
			p.ResetsAt = w.ResetsAt
			st.WindowResetsAt = w.ResetsAt
		}
		switch {
		case !w.Unused() && w.ResetsAt.After(p.PingAt):
			e.confirm(st, w.ResetsAt, now, "usage recorded", log)
			return active
		case now.Before(p.CheckAt) && window.SameEnd(p.ResetsAt, w.ResetsAt):
			active.Reason = "confirming"
			return active
		case !now.Before(p.CheckAt) && window.SameEnd(p.ResetsAt, w.ResetsAt):
			e.confirm(st, w.ResetsAt, now, "window end unchanged", log)
			return active
		default:
			log.Warn("ping did not anchor a window; the reported end moved",
				"pinged_resets_at", p.ResetsAt, "now_resets_at", w.ResetsAt)
			st.Pending, st.WindowConfirmed = nil, false
			return window.Decision{Due: true, Reason: "unconfirmed", NextAt: now, ResetsAt: w.ResetsAt}
		}
	}

	if dec.Reason == window.ReasonProjected {
		if st.WindowConfirmed && known {
			return active
		}
		return dec
	}
	// A running window we have not seen before (started by real use, or the
	// first check after start-up) is trusted as anchored.
	if !known {
		st.WindowResetsAt = w.ResetsAt
		st.WindowConfirmed, st.LastConfirmed = true, now
	}
	return dec
}

func (e *Engine) confirm(st *state.State, resets, now time.Time, why string, log *slog.Logger) {
	log.Info("window confirmed", "resets_at", resets, "why", why)
	st.WindowResetsAt = resets
	st.WindowConfirmed, st.LastConfirmed = true, now
	st.Pending = nil
	st.PingsInBudget, st.BudgetStart = 0, time.Time{}
}

func (e *Engine) ping(ctx context.Context, a *account.Account, p provider.Provider, st *state.State, dec window.Decision, log *slog.Logger) time.Duration {
	params := p.Params()
	pingAt := e.now()
	log.Info("pinging", "reason", dec.Reason, "model", provider.Model(p, a))
	res, err := p.Ping(ctx, a)
	st.LastPing, st.PingKnown = pingAt, true
	st.PingsInBudget++
	if err != nil {
		st.PingOK, st.PingDetail, st.PingCostUSD = false, err.Error(), nil
		st.PingFailures++
		st.Reason = "ping failing"
		log.Error("ping failed", "err", err, "failures", st.PingFailures)
		return backoff(5*time.Minute, time.Hour, st.PingFailures)
	}
	st.PingOK, st.PingDetail, st.PingCostUSD = true, res.Reply, res.CostUSD
	st.LastPingOK, st.PingFailures = pingAt, 0
	attrs := []any{"reply", res.Reply, "took", res.Duration.Round(time.Millisecond).String()}
	if res.Model != "" && res.Model != provider.Model(p, a) {
		attrs = append(attrs, "resolved_model", res.Model)
	}
	if res.CostUSD != nil {
		attrs = append(attrs, "cost_usd", *res.CostUSD)
	}
	log.Info("ping ok", attrs...)

	// Read the new window back; the endpoint can lag the ping slightly.
	var u *window.Usage
	var perr error
	for attempt := 1; ; attempt++ {
		u, perr = p.Probe(ctx, a)
		if perr != nil || attempt >= postPingProbes || u.Session.ResetsAt.After(pingAt) {
			break
		}
		select {
		case <-ctx.Done():
			return minSleep
		case <-time.After(e.opts.PostPingDelay):
		}
	}
	now := e.now()
	if perr != nil {
		st.ProbeKnown, st.ProbeOK, st.ProbeError = true, false, "after ping: "+perr.Error()
		st.ProbeFailures++
		log.Warn("usage check after ping failed", "err", perr)
		return backoff(2*time.Minute, 30*time.Minute, st.ProbeFailures)
	}
	st.ProbeKnown, st.ProbeOK, st.ProbeError = true, true, ""
	st.LastProbeOK, st.ProbeFailures, st.AuthNeedRefresh = now, 0, false
	keepUsage(st, u, now)
	resets := u.Session.ResetsAt
	if resets.IsZero() || !resets.After(pingAt) {
		// Remember the ping: a window that shows up later is this ping's
		// window to confirm, not a projection to ping into again.
		st.Pending = &state.Pending{PingAt: pingAt, CheckAt: p.ConfirmAt(pingAt)}
		st.Reason = "no window after ping"
		log.Warn("ping ok but the usage endpoint reports no running window yet")
		return noWindowRetry
	}
	st.WindowResetsAt, st.WindowConfirmed = resets, false
	alreadyRunning := !dec.Due && window.SameEnd(dec.ResetsAt, resets)
	if !u.Session.Unused() || alreadyRunning {
		// Recorded usage, or a forced ping into a window that was already
		// running, means the window is anchored, not projected.
		why := "usage recorded"
		if alreadyRunning {
			why = "window was already running"
		}
		e.confirm(st, resets, now, why, log)
		st.Reason = string(window.ReasonActive)
		return resets.Add(params.Grace).Sub(now)
	}
	st.Pending = &state.Pending{PingAt: pingAt, ResetsAt: resets, CheckAt: p.ConfirmAt(pingAt)}
	st.Reason = "confirming"
	log.Info("waiting to confirm the new window", "resets_at", resets, "check_at", st.Pending.CheckAt)
	return earliest(resets.Add(params.Grace), st.Pending.CheckAt).Sub(now)
}

// Describe is a one-line summary of the state for logs and status.
func Describe(st *state.State) string {
	if st.WindowResetsAt.IsZero() {
		return st.Reason
	}
	return fmt.Sprintf("%s, window ends %s", st.Reason, st.WindowResetsAt.UTC().Format(time.RFC3339))
}
