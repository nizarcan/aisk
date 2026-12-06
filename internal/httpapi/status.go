package httpapi

import (
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/nizarcan/aisk/internal/engine"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/window"
)

// Health levels, worst last.
const (
	healthOK       = "ok"
	healthDegraded = "degraded" // needs attention; a restart would not help
	healthFailing  = "failing"  // the daemon is not doing its job
)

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

func worse(a, b string) string {
	rank := map[string]int{healthOK: 0, healthDegraded: 1, healthFailing: 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

type problem struct {
	Level  string `json:"level"`
	Detail string `json:"detail"`
}

// accountHealth judges one account. Only a stalled worker is failing; probe,
// ping, budget and login problems are degraded, since restarting the daemon
// cannot fix them.
func accountHealth(s engine.Snapshot, now time.Time) (string, []problem) {
	level, out := healthOK, []problem{}
	add := func(l, format string, a ...any) {
		level = worse(level, l)
		out = append(out, problem{Level: l, Detail: fmt.Sprintf(format, a...)})
	}
	st := s.State
	switch {
	case !s.BusySince.IsZero():
		if d := now.Sub(s.BusySince); d > stuckAfter {
			add(healthFailing, "check/ping cycle running for %s", d.Round(time.Second))
		}
	case !s.Started.IsZero() && now.Sub(s.Started) > overdueAfter &&
		!st.NextCheck.IsZero() && now.Sub(st.NextCheck) > overdueAfter:
		add(healthFailing, "check overdue since %s", st.NextCheck.UTC().Format(time.RFC3339))
	}
	if s.Paused {
		return level, out
	}
	if st.ProbeKnown && !st.ProbeOK {
		add(healthDegraded, "usage check failing (%d failures): %s", st.ProbeFailures, st.ProbeError)
	}
	if st.PingKnown && !st.PingOK {
		add(healthDegraded, "last ping failed (%d failures): %s", st.PingFailures, st.PingDetail)
	}
	if st.Reason == "ping budget exhausted" {
		add(healthDegraded, "ping budget exhausted")
	}
	switch {
	case s.Login == nil:
		add(healthDegraded, "login unreadable")
	case !s.Login.LoginExpiresAt.IsZero() && s.Login.LoginExpiresAt.Sub(now) < provider.LoginWarnBefore:
		add(healthDegraded, "login expires %s; log in again", s.Login.LoginExpiresAt.UTC().Format(time.RFC3339))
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

func (s *Server) health() healthDoc {
	now := s.opts.Now()
	snaps, hb := s.opts.Engine.Snapshots()
	doc := healthDoc{Status: healthOK, Version: s.opts.Version, StartedAt: s.started, Heartbeat: hb,
		Problems: []problem{}, Accounts: map[string]accHealth{}}
	add := func(l, d string) {
		doc.Status = worse(doc.Status, l)
		doc.Problems = append(doc.Problems, problem{Level: l, Detail: d})
	}
	if !hb.IsZero() && now.Sub(hb) > heartbeatStale {
		add(healthFailing, "supervisor heartbeat is "+now.Sub(hb).Round(time.Second).String()+" old")
	}
	if sc := s.opts.Engine.Scan(); sc.Error != "" {
		add(healthFailing, "account scan failing since "+sc.ErrorSince.UTC().Format(time.RFC3339)+": "+sc.Error)
	}
	for _, sn := range snaps {
		l, ps := accountHealth(sn, now)
		doc.Accounts[sn.Account.ID()] = accHealth{Status: l, Problems: ps}
		doc.Status = worse(doc.Status, l)
	}
	return doc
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
	out := []windowJSON{}
	for i, w := range append([]window.Window{u.Session}, u.Others...) {
		j := windowJSON{Name: w.Name, Session: i == 0, ResetsAt: w.ResetsAt, Limited: w.Limited}
		if w.HasUsed {
			v := w.UsedPercent
			j.UsedPercent = &v
		}
		out = append(out, j)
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

func toStatus(sn engine.Snapshot, now time.Time) accountStatus {
	a, st := sn.Account, sn.State
	out := accountStatus{ID: a.ID(), Provider: a.Provider, Name: a.Name, Model: sn.Model, Adopted: a.Adopted,
		Paused: sn.Paused, State: st.Reason, Busy: !sn.BusySince.IsZero()}
	if sn.Paused {
		out.State = "paused"
	}
	out.Health, out.Problems = accountHealth(sn, now)
	out.Window.ResetsAt, out.Window.UsedPercent, out.Window.Confirmed = st.WindowResetsAt, st.WindowUsedPercent, st.WindowConfirmed
	if st.Pending != nil {
		out.Window.ConfirmAt = st.Pending.CheckAt
	}
	out.NextCheck = st.NextCheck
	if st.ProbeKnown {
		ok := st.ProbeOK
		out.Probe.OK = &ok
	}
	out.Probe.Error, out.Probe.Failures, out.Probe.LastOK, out.Probe.TokenExpired = st.ProbeError, st.ProbeFailures, st.LastProbeOK, st.AuthNeedRefresh
	if st.PingKnown {
		out.LastPing = &pingJSON{At: st.LastPing, OK: st.PingOK, Detail: st.PingDetail, CostUSD: st.PingCostUSD,
			LastOK: st.LastPingOK, Failures: st.PingFailures}
	}
	out.Budget.Pings, out.Budget.Exhausted, out.Budget.Since = st.PingsInBudget, st.Reason == "ping budget exhausted", st.BudgetStart
	if l := sn.Login; l != nil {
		out.Login = &loginJSON{Plan: l.Plan, ExpiresAt: l.LoginExpiresAt, TokenExpiresAt: l.TokenExpiresAt,
			SubscriptionUntil: l.SubscriptionUntil, Note: l.Note}
	}
	if sn.Usage != nil {
		out.Usage = &usageJSON{CheckedAt: sn.UsageAt, Windows: windowsJSON(sn.Usage)}
	}
	return out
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
	snaps, hb := s.opts.Engine.Snapshots()
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Account.ID() < snaps[j].Account.ID() })
	now := s.opts.Now()
	doc := statusDoc{Version: s.opts.Version, StartedAt: s.started, Heartbeat: hb, Health: s.health().Status,
		LiveUsage: s.opts.LiveUsage, Accounts: []accountStatus{}}
	for _, sn := range snaps {
		doc.Accounts = append(doc.Accounts, toStatus(sn, now))
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) statusOne(w http.ResponseWriter, r *http.Request) {
	sn, ok := s.opts.Engine.Snapshot(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "unknown account "+r.PathValue("id"))
		return
	}
	writeJSON(w, http.StatusOK, toStatus(sn, s.opts.Now()))
}
