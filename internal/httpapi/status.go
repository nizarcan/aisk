package httpapi

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/nizarcan/aisk/internal/engine"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/state"
	"github.com/nizarcan/aisk/internal/window"
)

// healthLevel orders severity from best to worst.
type healthLevel int

const (
	levelOK healthLevel = iota
	levelDegraded
	levelFailing
)

const (
	healthOK       = "ok"
	healthDegraded = "degraded" // needs attention; a restart would not help
	healthFailing  = "failing"  // the daemon is not doing its job
)

func (h healthLevel) String() string {
	switch h {
	case levelDegraded:
		return healthDegraded
	case levelFailing:
		return healthFailing
	default:
		return healthOK
	}
}

func worse(a, b healthLevel) healthLevel {
	if b > a {
		return b
	}
	return a
}

const (
	// overdueAfter: a worker that has not started its due check this long
	// after NextCheck is stalled.
	overdueAfter = 2 * time.Minute
	// stuckAfter: no check/ping cycle takes this long (ping fallthrough is
	// at most three 3-minute CLI runs plus the usage reads).
	stuckAfter = 20 * time.Minute
	// heartbeatStale: the supervisor loop beats every minute.
	heartbeatStale = 5 * time.Minute
)

type problem struct {
	Level  string `json:"level"`
	Detail string `json:"detail"`
}

// accountHealth judges one account. Only a stalled worker is failing; probe,
// ping, budget and login problems are degraded, since restarting the daemon
// cannot fix them.
func accountHealth(s engine.Snapshot, now time.Time) (healthLevel, []problem) {
	level := levelOK
	var out []problem
	add := func(l healthLevel, format string, a ...any) {
		level = worse(level, l)
		out = append(out, problem{Level: l.String(), Detail: fmt.Sprintf(format, a...)})
	}
	st := s.State
	switch {
	case !s.BusySince.IsZero():
		if d := now.Sub(s.BusySince); d > stuckAfter {
			add(levelFailing, "check/ping cycle running for %s", d.Round(time.Second))
		}
	case !s.Started.IsZero() && now.Sub(s.Started) > overdueAfter &&
		!st.NextCheck.IsZero() && now.Sub(st.NextCheck) > overdueAfter:
		add(levelFailing, "check overdue since %s", st.NextCheck.UTC().Format(time.RFC3339))
	}
	if s.Paused {
		return level, out
	}
	if st.ProbeKnown && !st.ProbeOK {
		add(levelDegraded, "usage check failing (%d failures): %s", st.ProbeFailures, st.ProbeError)
	}
	if st.PingKnown && !st.PingOK {
		add(levelDegraded, "last ping failed (%d failures): %s", st.PingFailures, st.PingDetail)
	}
	if st.BudgetExhausted(now, s.MaxPings, s.WindowLength) {
		add(levelDegraded, "ping budget exhausted")
	}
	switch {
	case s.Login == nil:
		if s.LoginErr != "" {
			add(levelDegraded, "login unreadable: %s", s.LoginErr)
		} else {
			add(levelDegraded, "login unreadable")
		}
	case !s.Login.LoginExpiresAt.IsZero() && s.Login.LoginExpiresAt.Sub(now) < provider.LoginWarnBefore:
		add(levelDegraded, "login expires %s; log in again", s.Login.LoginExpiresAt.UTC().Format(time.RFC3339))
	}
	return level, out
}

type healthDoc struct {
	Status    string               `json:"status"`
	Version   string               `json:"version"`
	StartedAt time.Time            `json:"started_at"`
	Heartbeat time.Time            `json:"heartbeat,omitzero"`
	Problems  []problem            `json:"problems"`
	Accounts  map[string]accHealth `json:"accounts"`
}

type accHealth struct {
	Status   string    `json:"status"`
	Problems []problem `json:"problems,omitempty"`
}

func (s *Server) daemonHealth(hb time.Time, now time.Time) (healthLevel, []problem) {
	level := levelOK
	problems := []problem{}
	add := func(l healthLevel, d string) {
		level = worse(level, l)
		problems = append(problems, problem{Level: l.String(), Detail: d})
	}
	if !hb.IsZero() && now.Sub(hb) > heartbeatStale {
		add(levelFailing, "supervisor heartbeat is "+now.Sub(hb).Round(time.Second).String()+" old")
	}
	if sc := s.opts.Engine.Scan(); sc.Error != "" {
		add(levelFailing, "account scan failing since "+sc.ErrorSince.UTC().Format(time.RFC3339)+": "+sc.Error)
	}
	return level, problems
}

func (s *Server) health() healthDoc {
	now := s.opts.Now()
	snaps, hb := s.opts.Engine.Snapshots()
	overall, problems := s.daemonHealth(hb, now)
	accounts := make(map[string]accHealth, len(snaps))
	for _, sn := range snaps {
		l, ps := accountHealth(sn, now)
		accounts[sn.Account.ID()] = accHealth{Status: l.String(), Problems: ps}
		overall = worse(overall, l)
	}
	return healthDoc{
		Status:    overall.String(),
		Version:   s.opts.Version,
		StartedAt: s.started,
		Heartbeat: hb,
		Problems:  problems,
		Accounts:  accounts,
	}
}

// healthz: 503 when failing; degraded is 200 unless ?strict=1.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	doc := s.health()
	code := http.StatusOK
	strict := r.URL.Query().Get("strict")
	if doc.Status == healthFailing || (doc.Status == healthDegraded && strict != "" && strict != "0" && strict != "false") {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, doc)
}

type windowJSON struct {
	Name        string    `json:"name"`
	Session     bool      `json:"session,omitempty"`
	UsedPercent *float64  `json:"used_percent"`
	ResetsAt    time.Time `json:"resets_at,omitzero"`
	Limited     bool      `json:"limited"`
}

func windowsJSON(u *window.Usage) []windowJSON {
	if u == nil {
		return nil
	}
	out := make([]windowJSON, 0, 1+len(u.Others))
	isSession := true
	for w := range u.All() {
		j := windowJSON{Name: w.Name, Session: isSession, ResetsAt: w.ResetsAt, Limited: w.Limited}
		if w.HasUsed {
			v := w.UsedPercent
			j.UsedPercent = &v
		}
		out = append(out, j)
		isSession = false
	}
	return out
}

type usageJSON struct {
	CheckedAt time.Time    `json:"checked_at"`
	Windows   []windowJSON `json:"windows"`
}

type accountStatus struct {
	ID       string    `json:"id"`
	Provider string    `json:"provider"`
	Name     string    `json:"name"`
	Model    string    `json:"model"`
	Adopted  bool      `json:"adopted"`
	Paused   bool      `json:"paused"`
	State    string    `json:"state"`
	Busy     bool      `json:"busy"`
	Health   string    `json:"health"`
	Problems []problem `json:"problems,omitempty"`

	Window struct {
		ResetsAt    time.Time `json:"resets_at,omitzero"`
		UsedPercent *float64  `json:"used_percent"`
		Confirmed   bool      `json:"confirmed"`
		ConfirmAt   time.Time `json:"confirm_check_at,omitzero"`
	} `json:"window"`
	NextCheck time.Time `json:"next_check,omitzero"`
	NextPing  time.Time `json:"next_ping,omitzero"`

	Probe struct {
		// OK is null until the first usage check.
		OK           *bool     `json:"ok"`
		Error        string    `json:"error,omitempty"`
		Failures     int       `json:"failures"`
		LastOK       time.Time `json:"last_ok,omitzero"`
		TokenExpired bool      `json:"token_expired,omitempty"`
	} `json:"probe"`
	LastPing *pingJSON `json:"last_ping"`
	Budget   struct {
		Pings     int       `json:"pings"`
		Exhausted bool      `json:"exhausted"`
		Since     time.Time `json:"since,omitzero"`
	} `json:"budget"`
	Login *loginJSON `json:"login"`
	Usage *usageJSON `json:"usage"`
}

type pingJSON struct {
	At       time.Time `json:"at"`
	OK       bool      `json:"ok"`
	Detail   string    `json:"detail,omitempty"`
	CostUSD  *float64  `json:"cost_usd,omitempty"`
	LastOK   time.Time `json:"last_ok,omitzero"`
	Failures int       `json:"failures"`
}

type loginJSON struct {
	Plan              string    `json:"plan,omitempty"`
	ExpiresAt         time.Time `json:"expires_at,omitzero"`
	TokenExpiresAt    time.Time `json:"token_expires_at,omitzero"`
	SubscriptionUntil time.Time `json:"subscription_until,omitzero"`
	Note              string    `json:"note,omitempty"`
}

func toStatus(sn engine.Snapshot, now time.Time) (accountStatus, healthLevel) {
	a, st := sn.Account, sn.State
	out := accountStatus{ID: a.ID(), Provider: a.Provider, Name: a.Name, Model: sn.Model, Adopted: a.Adopted,
		Paused: sn.Paused, State: st.Reason, Busy: !sn.BusySince.IsZero()}
	if sn.Paused {
		out.State = state.ReasonPaused
	}
	lvl, probs := accountHealth(sn, now)
	out.Health, out.Problems = lvl.String(), probs
	out.Window.ResetsAt, out.Window.UsedPercent, out.Window.Confirmed = st.WindowResetsAt, st.WindowUsedPercent, st.WindowConfirmed
	if st.Pending != nil {
		out.Window.ConfirmAt = st.Pending.CheckAt
	}
	out.NextCheck = st.NextCheck
	out.NextPing = st.NextPing
	if st.ProbeKnown {
		ok := st.ProbeOK
		out.Probe.OK = &ok
	}
	out.Probe.Error, out.Probe.Failures, out.Probe.LastOK, out.Probe.TokenExpired = st.ProbeError, st.ProbeFailures, st.LastProbeOK, st.AuthNeedRefresh
	if st.PingKnown {
		out.LastPing = &pingJSON{At: st.LastPing, OK: st.PingOK, Detail: st.PingDetail, CostUSD: st.PingCostUSD,
			LastOK: st.LastPingOK, Failures: st.PingFailures}
	}
	out.Budget.Pings = st.PingsInBudget
	out.Budget.Exhausted = st.BudgetExhausted(now, sn.MaxPings, sn.WindowLength)
	out.Budget.Since = st.BudgetStart
	if l := sn.Login; l != nil {
		out.Login = &loginJSON{Plan: l.Plan, ExpiresAt: l.LoginExpiresAt, TokenExpiresAt: l.TokenExpiresAt,
			SubscriptionUntil: l.SubscriptionUntil, Note: l.Note}
	}
	if sn.Usage != nil {
		out.Usage = &usageJSON{CheckedAt: sn.UsageAt, Windows: windowsJSON(sn.Usage)}
	}
	return out, lvl
}

type statusDoc struct {
	Version   string          `json:"version"`
	StartedAt time.Time       `json:"started_at"`
	Heartbeat time.Time       `json:"heartbeat,omitzero"`
	Health    string          `json:"health"`
	LiveUsage bool            `json:"live_usage"`
	Accounts  []accountStatus `json:"accounts"`
}

func (s *Server) statusAll(w http.ResponseWriter, _ *http.Request) {
	now := s.opts.Now()
	snaps, hb := s.opts.Engine.Snapshots()
	slices.SortFunc(snaps, func(a, b engine.Snapshot) int { return cmp.Compare(a.Account.ID(), b.Account.ID()) })
	overall, _ := s.daemonHealth(hb, now)
	accounts := make([]accountStatus, 0, len(snaps))
	for _, sn := range snaps {
		as, lvl := toStatus(sn, now)
		overall = worse(overall, lvl)
		accounts = append(accounts, as)
	}
	doc := statusDoc{
		Version:   s.opts.Version,
		StartedAt: s.started,
		Heartbeat: hb,
		Health:    overall.String(),
		LiveUsage: s.opts.Live != nil,
		Accounts:  accounts,
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) statusOne(w http.ResponseWriter, r *http.Request) {
	sn, ok := s.opts.Engine.Snapshot(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "unknown account "+r.PathValue("id"))
		return
	}
	as, _ := toStatus(sn, s.opts.Now())
	writeJSON(w, http.StatusOK, as)
}
