// Package metrics renders engine snapshots in the Prometheus text format and
// writes them to a node_exporter textfile (the HTTP server is in httpapi).
package metrics

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nizarcan/aisk/internal/alert"
	"github.com/nizarcan/aisk/internal/engine"
	"github.com/nizarcan/aisk/internal/fsutil"
)

const (
	typeGauge   = "gauge"
	typeCounter = "counter"
)

type family struct {
	name, help, typ string
	samples         []string
}

func (f *family) add(labels string, v float64) {
	if labels == "" {
		f.samples = append(f.samples, f.name+" "+formatFloat(v))
		return
	}
	f.samples = append(f.samples, f.name+"{"+labels+"} "+formatFloat(v))
}

func formatFloat(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func ts(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func esc(s string) string { return labelEscaper.Replace(s) }

// Render produces the Prometheus exposition text. alerts is nil when no account
// has alerts.
func Render(e *engine.Engine, alerts *alert.Monitor, version string) string {
	snaps, heartbeat := e.Snapshots()
	now := e.Now()
	slices.SortFunc(snaps, func(a, b engine.Snapshot) int { return cmp.Compare(a.Account.ID(), b.Account.ID()) })

	buildInfo := family{name: "aisk_build_info", typ: typeGauge, help: "aisk build information."}
	hbFam := family{name: "aisk_heartbeat_timestamp_seconds", typ: typeGauge, help: "Last time the aisk daemon loop was alive."}
	acctInfo := family{name: "aisk_account_info", typ: typeGauge, help: "Registered account (value is always 1)."}
	paused := family{name: "aisk_paused", typ: typeGauge, help: "1 while the account is paused."}
	probeOK := family{name: "aisk_probe_success", typ: typeGauge, help: "1 if the last usage check worked (an expired token the next ping refreshes counts as working)."}
	lastProbeOK := family{name: "aisk_last_probe_success_timestamp_seconds", typ: typeGauge, help: "Last successful usage check."}
	pingOK := family{name: "aisk_ping_success", typ: typeGauge, help: "1 if the last ping succeeded."}
	lastPing := family{name: "aisk_last_ping_timestamp_seconds", typ: typeGauge, help: "Last ping attempt."}
	lastPingOK := family{name: "aisk_last_successful_ping_timestamp_seconds", typ: typeGauge, help: "Last successful ping."}
	winResets := family{name: "aisk_window_resets_timestamp_seconds", typ: typeGauge, help: "End of the last running session window seen."}
	winUsed := family{name: "aisk_window_used_percent", typ: typeGauge, help: "Session window usage when last checked."}
	winConfirmed := family{name: "aisk_window_confirmed", typ: typeGauge, help: "1 if the current session window is confirmed as anchored."}
	pingsInBudget := family{name: "aisk_pings_in_budget", typ: typeGauge, help: "Unconfirmed pings in the current budget period."}
	budgetExhausted := family{name: "aisk_ping_budget_exhausted", typ: typeGauge, help: "1 while the ping budget blocks further pings."}
	nextCheck := family{name: "aisk_next_check_timestamp_seconds", typ: typeGauge, help: "When the account is checked next."}
	nextPing := family{name: "aisk_next_ping_timestamp_seconds", typ: typeGauge, help: "When the next keepalive ping is planned (accounting for active hours)."}
	loginExpires := family{name: "aisk_login_expires_timestamp_seconds", typ: typeGauge, help: "When the login ends and a fresh login is needed (only for providers that publish it)."}
	tokenExpires := family{name: "aisk_token_expires_timestamp_seconds", typ: typeGauge, help: "When the short-lived access token expires (renewed automatically by the provider CLI)."}
	subUntil := family{name: "aisk_subscription_active_until_timestamp_seconds", typ: typeGauge, help: "Subscription paid-through date carried by the login, as of its last token renewal."}
	usageChecked := family{name: "aisk_usage_checked_timestamp_seconds", typ: typeGauge, help: "When the usage windows below were last read."}
	usageUsed := family{name: "aisk_usage_used_percent", typ: typeGauge, help: "Usage of each provider window (session, weekly, ...) when last read."}
	usageResets := family{name: "aisk_usage_resets_timestamp_seconds", typ: typeGauge, help: "When each provider window resets."}
	usageLimited := family{name: "aisk_usage_limited", typ: typeGauge, help: "1 while the provider reports the window's limit as reached."}
	probesTotal := family{name: "aisk_probes_total", typ: typeCounter, help: "Total usage checks performed by this process, by outcome."}
	pingsTotal := family{name: "aisk_pings_total", typ: typeCounter, help: "Total keepalive pings performed by this process, by outcome."}
	refreshesTotal := family{name: "aisk_token_refreshes_total", typ: typeCounter, help: "Total non-ping access token renewals attempted by this process, by outcome."}
	pingCostTotal := family{name: "aisk_ping_cost_usd_total", typ: typeCounter, help: "Cumulative API-equivalent cost of pings reported by the provider CLI."}
	lastProbeDur := family{name: "aisk_last_probe_duration_seconds", typ: typeGauge, help: "Duration of the last usage check."}
	lastPingDur := family{name: "aisk_last_ping_duration_seconds", typ: typeGauge, help: "Duration of the last ping."}

	alertCheckOK := family{name: "aisk_alert_check_success", typ: typeGauge, help: "1 if the last usage alert check worked (usage read, windows found, alerts delivered)."}

	buildInfo.add(`version="`+esc(version)+`"`, 1)
	if !heartbeat.IsZero() {
		hbFam.add("", ts(heartbeat))
	}

	for _, s := range snaps {
		a, st := s.Account, s.State
		l := `provider="` + esc(a.Provider) + `",account="` + esc(a.Name) + `"`
		plan := ""
		if s.Login != nil {
			plan = s.Login.Plan
			if !s.Login.LoginExpiresAt.IsZero() {
				loginExpires.add(l, ts(s.Login.LoginExpiresAt))
			}
			if !s.Login.TokenExpiresAt.IsZero() {
				tokenExpires.add(l, ts(s.Login.TokenExpiresAt))
			}
			if !s.Login.SubscriptionUntil.IsZero() {
				subUntil.add(l, ts(s.Login.SubscriptionUntil))
			}
		}
		acctInfo.add(fmt.Sprintf(`%s,model="%s",adopted="%t",plan="%s"`, l, esc(s.Model), a.Adopted, esc(plan)), 1)
		paused.add(l, b2f(s.Paused))
		if st.ProbeKnown {
			probeOK.add(l, b2f(st.ProbeOK))
		}
		if !st.LastProbeOK.IsZero() {
			lastProbeOK.add(l, ts(st.LastProbeOK))
		}
		if st.PingKnown {
			pingOK.add(l, b2f(st.PingOK))
		}
		if !st.LastPing.IsZero() {
			lastPing.add(l, ts(st.LastPing))
		}
		if !st.LastPingOK.IsZero() {
			lastPingOK.add(l, ts(st.LastPingOK))
		}
		if !st.WindowResetsAt.IsZero() {
			winResets.add(l, ts(st.WindowResetsAt))
		}
		if st.WindowUsedPercent != nil {
			winUsed.add(l, *st.WindowUsedPercent)
		}
		winConfirmed.add(l, b2f(st.WindowConfirmed))
		pingsInBudget.add(l, float64(st.PingsInBudget))
		budgetExhausted.add(l, b2f(st.BudgetExhausted(now, s.MaxPings, s.WindowLength)))
		if !st.NextCheck.IsZero() {
			nextCheck.add(l, ts(st.NextCheck))
		}
		if !st.NextPing.IsZero() {
			nextPing.add(l, ts(st.NextPing))
		}
		if s.Usage != nil {
			usageChecked.add(l, ts(s.UsageAt))
			for w := range s.Usage.All() {
				wl := l + `,window="` + esc(w.Name) + `"`
				if w.HasUsed {
					usageUsed.add(wl, w.UsedPercent)
				}
				if !w.ResetsAt.IsZero() {
					usageResets.add(wl, ts(w.ResetsAt))
				}
				usageLimited.add(wl, b2f(w.Limited))
			}
		}

		if s.Stats.ProbesOK > 0 || s.Stats.ProbesError > 0 || s.Stats.ProbesTokenExpired > 0 {
			probesTotal.add(l+`,outcome="ok"`, float64(s.Stats.ProbesOK))
			probesTotal.add(l+`,outcome="error"`, float64(s.Stats.ProbesError))
			probesTotal.add(l+`,outcome="token_expired"`, float64(s.Stats.ProbesTokenExpired))
		}
		if s.Stats.PingsOK > 0 || s.Stats.PingsError > 0 {
			pingsTotal.add(l+`,outcome="ok"`, float64(s.Stats.PingsOK))
			pingsTotal.add(l+`,outcome="error"`, float64(s.Stats.PingsError))
		}
		if s.Stats.RefreshesOK > 0 || s.Stats.RefreshesError > 0 {
			refreshesTotal.add(l+`,outcome="ok"`, float64(s.Stats.RefreshesOK))
			refreshesTotal.add(l+`,outcome="error"`, float64(s.Stats.RefreshesError))
		}
		if s.Stats.PingCostUSDTotal > 0 {
			pingCostTotal.add(l, s.Stats.PingCostUSDTotal)
		}
		if s.Stats.LastProbeDuration > 0 {
			lastProbeDur.add(l, s.Stats.LastProbeDuration.Seconds())
		}
		if s.Stats.LastPingDuration > 0 {
			lastPingDur.add(l, s.Stats.LastPingDuration.Seconds())
		}
	}

	if alerts != nil {
		health := alerts.Health()
		for _, id := range slices.Sorted(maps.Keys(health)) {
			prov, name, _ := strings.Cut(id, ":")
			alertCheckOK.add(`provider="`+esc(prov)+`",account="`+esc(name)+`"`, b2f(health[id]))
		}
	}

	fams := []*family{
		&buildInfo, &hbFam, &acctInfo, &paused,
		&probeOK, &lastProbeOK, &pingOK, &lastPing, &lastPingOK,
		&winResets, &winUsed, &winConfirmed, &pingsInBudget, &budgetExhausted, &nextCheck, &nextPing,
		&loginExpires, &tokenExpires, &subUntil,
		&usageChecked, &usageUsed, &usageResets, &usageLimited,
		&probesTotal, &pingsTotal, &refreshesTotal, &pingCostTotal,
		&lastProbeDur, &lastPingDur, &alertCheckOK,
	}

	var b strings.Builder
	for _, f := range fams {
		if len(f.samples) == 0 {
			continue
		}
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", f.name, f.help, f.name, f.typ)
		for _, s := range f.samples {
			b.WriteString(s)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// WriteTextfile atomically writes the exposition to path (node_exporter
// textfile collector format).
func WriteTextfile(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsutil.WriteFileAtomicNoSync(path, []byte(text), 0o644)
}
