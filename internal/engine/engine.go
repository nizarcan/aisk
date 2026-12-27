// Package engine runs the keepalive policy for accounts: probe the usage
// window, ping only once it has lapsed (or was never anchored), confirm the
// new window really started, and sleep to the next boundary.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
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
	// recentUsage is the oldest reading that may stand in for a rate-limited
	// check. It must not exceed any provider's Params.Slack: an older projection
	// would look like a running window.
	recentUsage = 5 * time.Minute
)

// Options configure an Engine.
type Options struct {
	// MaxPingsPerWindow caps unconfirmed pings per window length.
	MaxPingsPerWindow int
	// Now is the clock (tests inject a fake one).
	Now func() time.Time
	// Provider resolves provider IDs (defaults to provider.Get).
	Provider func(id string) (provider.Provider, error)
	Logger   *slog.Logger
	// OnUpdate is called after an account snapshot changes (exporters).
	OnUpdate func()
	// OnForget is called after an account snapshot is removed (e.g. to evict
	// live-read caches).
	OnForget func(id string)
	// PostPingDelay spaces the re-reads of the usage endpoint after a ping,
	// which can take a moment to show the new window (default 3s).
	PostPingDelay time.Duration
	// MaxJitter adds up to [0, MaxJitter) to scheduled window-boundary sleeps
	// so aligned accounts do not stampede providers simultaneously.
	MaxJitter time.Duration
	// ActiveHours restricts when keepalive pings may fire (overridden per
	// account by Account.ActiveHours).
	ActiveHours window.ActiveHours
	// RescanInterval controls how often Run rescans the account registry
	// (default 1m).
	RescanInterval time.Duration
	// PollSlice controls how often an idle worker checks for out-of-band
	// state/pause changes (default 30s).
	PollSlice time.Duration
}

// Stats holds per-account monotonic counters and recent durations accumulated
// over the lifetime of this Engine process (for Prometheus metrics).
type Stats struct {
	ProbesOK           uint64
	ProbesError        uint64
	ProbesTokenExpired uint64
	RefreshesOK        uint64
	RefreshesError     uint64
	PingsOK            uint64
	PingsError         uint64
	PingCostUSDTotal   float64
	LastProbeDuration  time.Duration
	LastPingDuration   time.Duration
}

// Snapshot is the latest known state of one account, for exporters.
type Snapshot struct {
	Account *account.Account
	Model   string
	State   state.State
	Paused  bool
	// Login is the login lifetime (nil when it cannot be read).
	Login *provider.LoginInfo
	// LoginErr explains why Login is nil ("" when readable).
	LoginErr string
	// MaxPings and WindowLength carry the budget parameters for this account.
	MaxPings     int
	WindowLength time.Duration
	// Stats holds process-lifetime counters and recent durations.
	Stats Stats
	// Usage is the newest full usage report, from the engine's own checks
	// or from live reads (ObserveUsage); nil before the first one.
	Usage   *window.Usage
	UsageAt time.Time
	// Started is when the daemon began supervising the account.
	Started time.Time
	// BusySince is set while a check/ping cycle is running.
	BusySince time.Time
}

// StepResult is the outcome of one Step cycle.
type StepResult struct {
	Wait    time.Duration
	State   *state.State
	Pinged  bool
	PingErr error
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
	stats     map[string]Stats
	started   map[string]time.Time
	busy      map[string]time.Time
	scan      ScanStatus
	heartbeat time.Time
	scanCh    chan struct{}
	wakeCh    chan string
}

// New builds an engine with defaults filled in.
func New(opts Options) *Engine {
	if opts.MaxPingsPerWindow <= 0 {
		opts.MaxPingsPerWindow = 3
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Provider == nil {
		opts.Provider = provider.Get
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.PostPingDelay <= 0 {
		opts.PostPingDelay = 3 * time.Second
	}
	if opts.RescanInterval <= 0 {
		opts.RescanInterval = rescanInterval
	}
	if opts.PollSlice <= 0 {
		opts.PollSlice = pollSlice
	}
	return &Engine{
		opts:    opts,
		snaps:   map[string]Snapshot{},
		stats:   map[string]Stats{},
		started: map[string]time.Time{},
		busy:    map[string]time.Time{},
		scanCh:  make(chan struct{}, 1),
		wakeCh:  make(chan string, 64),
	}
}

// TriggerScan requests an immediate account registry rescan in Run.
func (e *Engine) TriggerScan() {
	select {
	case e.scanCh <- struct{}{}:
	default:
	}
}

// TriggerAccount wakes one account's worker loop immediately (and also triggers
// a rescan in case the account was just added or removed).
func (e *Engine) TriggerAccount(id string) {
	select {
	case e.wakeCh <- id:
	default:
	}
	e.TriggerScan()
}

func (e *Engine) now() time.Time { return e.opts.Now() }

// Now returns the engine's current clock reading.
func (e *Engine) Now() time.Time { return e.opts.Now() }

func (e *Engine) addStats(id string, fn func(*Stats)) {
	e.mu.Lock()
	st := e.stats[id]
	fn(&st)
	e.stats[id] = st
	e.mu.Unlock()
}

func cloneSnapshot(s Snapshot) Snapshot {
	s.State = s.State.Clone()
	s.Usage = s.Usage.Clone()
	if s.Login != nil {
		l := *s.Login
		s.Login = &l
	}
	return s
}

// Beat records daemon liveness.
func (e *Engine) Beat() {
	e.mu.Lock()
	e.heartbeat = e.now()
	e.mu.Unlock()
}

// Snapshots returns deep-copied account snapshots and the last heartbeat.
func (e *Engine) Snapshots() ([]Snapshot, time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Snapshot, 0, len(e.snaps))
	for id, s := range e.snaps {
		s = cloneSnapshot(s)
		s.Stats = e.stats[id]
		s.Started, s.BusySince = e.started[id], e.busy[id]
		out = append(out, s)
	}
	return out, e.heartbeat
}

// Snapshot returns a deep copy of one account's snapshot.
func (e *Engine) Snapshot(id string) (Snapshot, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.snaps[id]
	if !ok {
		return Snapshot{}, false
	}
	s = cloneSnapshot(s)
	s.Stats = e.stats[id]
	s.Started, s.BusySince = e.started[id], e.busy[id]
	return s, true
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
	login, lerr := p.LoginInfo(a)
	loginErr := ""
	if lerr != nil {
		login = nil
		loginErr = lerr.Error()
	}
	paused := state.Paused(a)
	cloned := st.Clone()
	e.mu.Lock()
	s := Snapshot{
		Account:      a,
		Model:        provider.Model(p, a),
		State:        cloned,
		Paused:       paused,
		Login:        login,
		LoginErr:     loginErr,
		MaxPings:     e.opts.MaxPingsPerWindow,
		WindowLength: p.Params().Length,
		Usage:        cloned.Usage,
		UsageAt:      cloned.UsageAt,
	}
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

// ObserveUsage records a usage report read outside the engine (live HTTP reads
// and alerts). It updates what is displayed; the keepalive only falls back on it
// when its own check is rate-limited.
func (e *Engine) ObserveUsage(id string, u *window.Usage, at time.Time) {
	cloned := u.Clone()
	e.mu.Lock()
	s, ok := e.snaps[id]
	if !ok || !at.After(s.UsageAt) {
		e.mu.Unlock()
		return
	}
	s.Usage, s.UsageAt = cloned, at
	e.snaps[id] = s
	e.mu.Unlock()
	if e.opts.OnUpdate != nil {
		e.opts.OnUpdate()
	}
}

// recent returns the newest usage report when it can stand in for a check now:
// at most recentUsage old, read after the last ping, and once a pending ping is
// due for confirmation, read after that time too.
func (e *Engine) recent(id string, st *state.State, now time.Time) (*window.Usage, time.Time, bool) {
	e.mu.Lock()
	s := e.snaps[id]
	e.mu.Unlock()
	if s.Usage == nil || now.Sub(s.UsageAt) > recentUsage || !s.UsageAt.After(st.LastPing) {
		return nil, time.Time{}, false
	}
	if p := st.Pending; p != nil && !now.Before(p.CheckAt) && s.UsageAt.Before(p.CheckAt) {
		return nil, time.Time{}, false
	}
	return s.Usage.Clone(), s.UsageAt, true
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
// (the CLIs rewrite their credentials when they renew tokens). Blocking I/O
// (including macOS Keychain subprocesses) runs outside e.mu so HTTP endpoints
// and workers are never stalled.
func (e *Engine) RefreshLogins() {
	type target struct {
		id   string
		acct *account.Account
	}
	e.mu.Lock()
	targets := make([]target, 0, len(e.snaps))
	for id, s := range e.snaps {
		targets = append(targets, target{id: id, acct: s.Account})
	}
	e.mu.Unlock()

	type update struct {
		id       string
		login    *provider.LoginInfo
		loginErr string
		paused   bool
	}
	updates := make([]update, 0, len(targets))
	for _, t := range targets {
		p, err := e.opts.Provider(t.acct.Provider)
		if err != nil {
			continue
		}
		login, lerr := p.LoginInfo(t.acct)
		loginErr := ""
		if lerr != nil {
			login = nil
			loginErr = lerr.Error()
		}
		updates = append(updates, update{
			id:       t.id,
			login:    login,
			loginErr: loginErr,
			paused:   state.Paused(t.acct),
		})
	}

	e.mu.Lock()
	for _, u := range updates {
		s, ok := e.snaps[u.id]
		if !ok {
			continue
		}
		s.Login, s.LoginErr, s.Paused = u.login, u.loginErr, u.paused
		e.snaps[u.id] = s
	}
	e.mu.Unlock()
}

// Forget drops a removed account's snapshot.
func (e *Engine) Forget(id string) {
	e.mu.Lock()
	delete(e.snaps, id)
	delete(e.stats, id)
	delete(e.started, id)
	delete(e.busy, id)
	e.mu.Unlock()
	if e.opts.OnForget != nil {
		e.opts.OnForget(id)
	}
}

func backoff(base, limit time.Duration, failures int) time.Duration {
	d := base
	for i := 1; i < failures && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

func clamp(d time.Duration) time.Duration { return min(max(d, minSleep), maxSleep) }

func (e *Engine) addJitter(d time.Duration) time.Duration {
	if e.opts.MaxJitter <= 0 || d <= minSleep {
		return d
	}
	return d + time.Duration(rand.Int64N(int64(e.opts.MaxJitter)))
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// Step runs one probe/act cycle under the account lock and returns how long
// to wait before the next one. force pings regardless of the window (manual
// `aisk ping --force`).
func (e *Engine) Step(ctx context.Context, a *account.Account, p provider.Provider, force bool) (*StepResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A renamed or removed account is left alone (and its old state
	// directory is not recreated) until the daemon's rescan drops it. The
	// check repeats under the lock, which a rename holds while it moves.
	gone := fmt.Errorf("%w: %s was renamed or removed", account.ErrNotFound, a.ID())
	if !a.Registered() {
		return nil, gone
	}
	e.setBusy(a.ID(), true)
	defer e.setBusy(a.ID(), false)
	lock, err := state.LockAccount(a)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !a.Registered() {
		return nil, gone
	}
	st, err := state.Load(a)
	if errors.Is(err, state.ErrCorrupt) {
		e.opts.Logger.Warn("corrupt state file backed up; starting fresh", "account", a.ID(), "err", err)
	} else if err != nil {
		return nil, err
	}
	outcome := e.step(ctx, a, p, st, force)
	if outcome.canceled {
		// Context was canceled before any durable action completed: do not
		// corrupt persisted state or record a ghost snapshot.
		return nil, ctx.Err()
	}
	if !a.Registered() {
		return nil, gone
	}
	d := clamp(outcome.wait)
	if outcome.jitter {
		d = clamp(e.addJitter(d))
	}
	st.NextCheck = e.now().Add(d)
	if err := state.Save(a, st); err != nil {
		e.opts.Logger.Error("state write failed", "account", a.ID(), "err", err)
	}
	if ctx.Err() == nil && a.Registered() {
		e.Record(a, p, st)
	}
	return &StepResult{Wait: d, State: st, Pinged: outcome.pinged, PingErr: outcome.pingErr}, nil
}

// keepUsage stores a successful usage report in the state.
func keepUsage(st *state.State, u *window.Usage, at time.Time) {
	if u.Session.HasUsed {
		st.WindowUsedPercent = new(u.Session.UsedPercent)
	}
	st.Usage, st.UsageAt = u, at
}

type stepOutcome struct {
	wait     time.Duration
	jitter   bool
	pinged   bool
	pingErr  error
	canceled bool
}

func (e *Engine) policyFor(a *account.Account) window.ActiveHours {
	if a.ActiveHours != nil {
		return *a.ActiveHours
	}
	return e.opts.ActiveHours
}

func (e *Engine) nextPingAt(a *account.Account, target time.Time, log *slog.Logger) time.Time {
	if target.IsZero() {
		return time.Time{}
	}
	pol := e.policyFor(a)
	if !pol.Enabled() {
		return target
	}
	allowed, next, err := pol.NextAllowed(target)
	if err != nil {
		log.Warn("invalid active_hours policy; ignoring", "err", err)
		return target
	}
	if !allowed {
		return next
	}
	return target
}

func (e *Engine) step(ctx context.Context, a *account.Account, p provider.Provider, st *state.State, force bool) stepOutcome {
	log := e.opts.Logger.With("account", a.ID())
	params := p.Params()
	now := e.now()
	prevReason := st.Reason
	st.LastCheck = now

	if state.Paused(a) && !force {
		st.Reason = state.ReasonPaused
		st.NextPing = time.Time{}
		return stepOutcome{wait: pausedRetry}
	}

	probeStart := time.Now()
	u, refreshed, perr := provider.ProbeFresh(ctx, p, a)
	probeDur := time.Since(probeStart)
	if perr != nil && ctx.Err() != nil {
		return stepOutcome{canceled: true}
	}
	now = e.now()
	readAt := now
	if provider.RateLimited(perr) {
		if recent, at, ok := e.recent(a.ID(), st, now); ok {
			log.Info("usage check rate-limited; using a recent reading", "read_at", at)
			e.addStats(a.ID(), func(s *Stats) { s.ProbesError++ })
			u, readAt, perr = recent, at, nil
		}
	}
	var dec window.Decision
	if refreshed {
		log.Info("access token was expired; renewed it")
	}

	switch {
	case perr == nil:
		e.addStats(a.ID(), func(s *Stats) {
			if readAt.Equal(now) {
				s.ProbesOK++
			}
			s.LastProbeDuration = probeDur
			if refreshed {
				s.RefreshesOK++
			}
		})
		if st.ProbeKnown && !st.ProbeOK {
			log.Info("usage check recovered")
		}
		st.ProbeKnown, st.ProbeOK, st.ProbeError = true, true, ""
		st.LastProbeOK, st.ProbeFailures, st.AuthNeedRefresh = readAt, 0, false
		keepUsage(st, u, readAt)
		dec = e.judge(st, u.Session, now, params, log)

	case errors.Is(perr, provider.ErrAuthExpired):
		// Routine: the CLI could not renew the token without a ping (or the
		// provider has no way to). Trust the last known window until its
		// end, then ping (which renews the token).
		msg := provider.ExpiredDetail(perr)
		var re *provider.RefreshError
		refreshFailed := errors.As(perr, &re)
		e.addStats(a.ID(), func(s *Stats) {
			s.ProbesTokenExpired++
			s.LastProbeDuration = probeDur
			if refreshFailed {
				s.RefreshesError++
			}
		})
		if refreshFailed && st.ProbeError != msg {
			log.Warn("could not renew the expired access token; waiting for the next ping", "err", re.Err)
		}
		st.ProbeKnown, st.ProbeOK, st.AuthNeedRefresh = true, true, true
		st.ProbeError = msg
		if !st.WindowResetsAt.IsZero() && now.Before(st.WindowResetsAt.Add(params.Grace)) {
			dec = window.Decision{Reason: window.ReasonActive, ResetsAt: st.WindowResetsAt, NextAt: st.WindowResetsAt.Add(params.Grace)}
		} else {
			dec = window.Decision{Due: true, Reason: state.ReasonTokenExpired, NextAt: now}
		}

	default:
		e.addStats(a.ID(), func(s *Stats) {
			s.ProbesError++
			s.LastProbeDuration = probeDur
		})
		msg := perr.Error()
		if !st.ProbeKnown || st.ProbeOK || st.ProbeError != msg {
			log.Warn("usage check failed", "err", msg)
		}
		st.ProbeKnown, st.ProbeOK, st.ProbeError = true, false, msg
		st.ProbeFailures++
		if !force {
			st.Reason = state.ReasonProbeFailing
			return stepOutcome{wait: backoff(2*time.Minute, 30*time.Minute, st.ProbeFailures)}
		}
		dec = window.Decision{Due: true, Reason: state.ReasonForced, NextAt: now}
	}

	if !dec.Due && !force {
		st.Reason = string(dec.Reason)
		st.NextPing = e.nextPingAt(a, dec.NextAt, log)
		wait := dec.NextAt
		if st.Pending != nil {
			wait = earliest(wait, st.Pending.CheckAt)
		}
		return stepOutcome{wait: wait.Sub(now), jitter: st.Pending == nil}
	}
	if force && !dec.Due {
		log.Info("manual ping while a window is running", "resets_at", dec.ResetsAt)
	}

	// Active-hours scheduling policy: skip pinging outside allowed hours
	// (manual --force still pings immediately).
	if !force {
		pol := e.policyFor(a)
		if pol.Enabled() {
			allowed, nextAt, perr := pol.NextAllowed(now)
			if perr != nil {
				log.Warn("invalid active_hours policy; ignoring", "err", perr)
			} else if !allowed {
				if prevReason != state.ReasonOutsideActiveHours {
					log.Info("skipping ping outside active hours", "next_ping", nextAt.UTC().Format(time.RFC3339))
				}
				st.Reason = state.ReasonOutsideActiveHours
				st.NextPing = nextAt
				return stepOutcome{wait: nextAt.Sub(now)}
			}
		}
	}

	// Ping budget: never more than MaxPingsPerWindow unconfirmed pings per
	// window length, whatever the provider reports.
	if st.BudgetStart.IsZero() || now.Sub(st.BudgetStart) >= params.Length {
		st.BudgetStart, st.PingsInBudget = now, 0
	}
	if st.PingsInBudget >= e.opts.MaxPingsPerWindow && !force {
		budgetReset := st.BudgetStart.Add(params.Length)
		if prevReason != state.ReasonBudgetExhausted {
			log.Error("ping budget exhausted; not pinging until it resets", "pings", st.PingsInBudget, "resets_at", budgetReset)
		}
		st.Reason = state.ReasonBudgetExhausted
		st.NextPing = e.nextPingAt(a, budgetReset, log)
		return stepOutcome{wait: min(budgetRetry, budgetReset.Sub(now))}
	}

	st.Reason = string(dec.Reason)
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
			active.Reason = state.ReasonConfirming
			return active
		case !now.Before(p.CheckAt) && window.SameEnd(p.ResetsAt, w.ResetsAt):
			e.confirm(st, w.ResetsAt, now, "window end unchanged", log)
			return active
		default:
			log.Warn("ping did not anchor a window; the reported end moved",
				"pinged_resets_at", p.ResetsAt, "now_resets_at", w.ResetsAt)
			st.Pending, st.WindowConfirmed = nil, false
			return window.Decision{Due: true, Reason: state.ReasonUnconfirmed, NextAt: now, ResetsAt: w.ResetsAt}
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

func (e *Engine) ping(ctx context.Context, a *account.Account, p provider.Provider, st *state.State, dec window.Decision, log *slog.Logger) stepOutcome {
	params := p.Params()
	pingAt := e.now()
	pingStart := time.Now()
	log.Info("pinging", "reason", dec.Reason, "model", provider.Model(p, a))
	res, err := p.Ping(ctx, a)
	pingDur := time.Since(pingStart)
	if err != nil && ctx.Err() != nil {
		return stepOutcome{canceled: true}
	}
	st.LastPing, st.PingKnown = pingAt, true
	st.PingsInBudget++
	if err != nil {
		e.addStats(a.ID(), func(s *Stats) {
			s.PingsError++
			s.LastPingDuration = pingDur
		})
		st.PingOK, st.PingDetail, st.PingCostUSD = false, err.Error(), nil
		st.PingFailures++
		st.Reason = state.ReasonPingFailing
		log.Error("ping failed", "err", err, "failures", st.PingFailures)
		return stepOutcome{wait: backoff(5*time.Minute, time.Hour, st.PingFailures), pinged: true, pingErr: err}
	}
	if res.Duration > 0 {
		pingDur = res.Duration
	}
	e.addStats(a.ID(), func(s *Stats) {
		s.PingsOK++
		s.LastPingDuration = pingDur
		if res.CostUSD != nil && *res.CostUSD > 0 {
			s.PingCostUSDTotal += *res.CostUSD
		}
	})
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
	timer := time.NewTimer(0)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for attempt := 1; ; attempt++ {
		u, perr = p.Probe(ctx, a)
		if ctx.Err() != nil {
			// The ping already ran; keep it pending so the next startup confirms
			// it instead of recording a bogus probe failure.
			st.Pending = &state.Pending{PingAt: pingAt, CheckAt: p.ConfirmAt(pingAt)}
			st.Reason = state.ReasonConfirming
			return stepOutcome{wait: minSleep, pinged: true}
		}
		if perr != nil || attempt >= postPingProbes || u.Session.ResetsAt.After(pingAt) {
			break
		}
		timer.Reset(e.opts.PostPingDelay)
		select {
		case <-ctx.Done():
			st.Pending = &state.Pending{PingAt: pingAt, CheckAt: p.ConfirmAt(pingAt)}
			st.Reason = state.ReasonConfirming
			return stepOutcome{wait: minSleep, pinged: true}
		case <-timer.C:
		}
	}
	now := e.now()
	if perr != nil {
		st.ProbeKnown, st.ProbeOK, st.ProbeError = true, false, "after ping: "+perr.Error()
		st.ProbeFailures++
		// Remember the ping, so the next reading confirms its window instead of
		// taking it for a projection and pinging again.
		st.Pending = &state.Pending{PingAt: pingAt, CheckAt: p.ConfirmAt(pingAt)}
		log.Warn("usage check after ping failed", "err", perr)
		return stepOutcome{wait: backoff(2*time.Minute, 30*time.Minute, st.ProbeFailures), pinged: true}
	}
	st.ProbeKnown, st.ProbeOK, st.ProbeError = true, true, ""
	st.LastProbeOK, st.ProbeFailures, st.AuthNeedRefresh = now, 0, false
	keepUsage(st, u, now)
	resets := u.Session.ResetsAt
	if resets.IsZero() || !resets.After(pingAt) {
		// Remember the ping: a window that shows up later is this ping's
		// window to confirm, not a projection to ping into again.
		st.Pending = &state.Pending{PingAt: pingAt, CheckAt: p.ConfirmAt(pingAt)}
		st.Reason = state.ReasonNoWindowAfterPing
		log.Warn("ping ok but the usage endpoint reports no running window yet")
		return stepOutcome{wait: noWindowRetry, pinged: true}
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
		nextBoundary := resets.Add(params.Grace)
		st.NextPing = e.nextPingAt(a, nextBoundary, log)
		return stepOutcome{wait: nextBoundary.Sub(now), jitter: true, pinged: true}
	}
	st.Pending = &state.Pending{PingAt: pingAt, ResetsAt: resets, CheckAt: p.ConfirmAt(pingAt)}
	st.Reason = state.ReasonConfirming
	st.NextPing = e.nextPingAt(a, resets.Add(params.Grace), log)
	log.Info("waiting to confirm the new window", "resets_at", resets, "check_at", st.Pending.CheckAt)
	return stepOutcome{wait: earliest(resets.Add(params.Grace), st.Pending.CheckAt).Sub(now), pinged: true}
}

// Describe is a one-line summary of the state for logs and status.
func Describe(st *state.State) string {
	if st.WindowResetsAt.IsZero() {
		return st.Reason
	}
	return fmt.Sprintf("%s, window ends %s", st.Reason, st.WindowResetsAt.UTC().Format(time.RFC3339))
}
