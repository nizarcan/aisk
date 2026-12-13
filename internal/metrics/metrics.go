// Package metrics renders engine snapshots in the Prometheus text format and
// writes them to a node_exporter textfile (the HTTP server is in httpapi).
package metrics

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nizarcan/aisk/internal/engine"
	"github.com/nizarcan/aisk/internal/fsutil"
	"github.com/nizarcan/aisk/internal/window"
)

type family struct {
	name, help string
	samples    []string
}

func (f *family) add(labels string, v float64) {
	f.samples = append(f.samples, fmt.Sprintf("%s{%s} %s", f.name, labels, formatFloat(v)))
}

func formatFloat(v float64) string {
	if v == float64(int64(v)) && v < 1e15 && v > -1e15 {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.6f", v)
}

func ts(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func esc(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// Render produces the exposition text.
func Render(e *engine.Engine, version string) string {
	snaps, heartbeat := e.Snapshots()
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Account.ID() < snaps[j].Account.ID() })

	fams := []*family{
		{name: "aisk_build_info", help: "aisk build information."},
		{name: "aisk_heartbeat_timestamp_seconds", help: "Last time the aisk daemon loop was alive."},
		{name: "aisk_account_info", help: "Registered account (value is always 1)."},
		{name: "aisk_paused", help: "1 while the account is paused."},
		{name: "aisk_probe_success", help: "1 if the last usage check worked (an expired token the next ping refreshes counts as working)."},
		{name: "aisk_last_probe_success_timestamp_seconds", help: "Last successful usage check."},
		{name: "aisk_ping_success", help: "1 if the last ping succeeded."},
		{name: "aisk_last_ping_timestamp_seconds", help: "Last ping attempt."},
		{name: "aisk_last_successful_ping_timestamp_seconds", help: "Last successful ping."},
		{name: "aisk_window_resets_timestamp_seconds", help: "End of the last running session window seen."},
		{name: "aisk_window_used_percent", help: "Session window usage when last checked."},
		{name: "aisk_window_confirmed", help: "1 if the current session window is confirmed as anchored."},
		{name: "aisk_pings_in_budget", help: "Unconfirmed pings in the current budget period."},
		{name: "aisk_ping_budget_exhausted", help: "1 while the ping budget blocks further pings."},
		{name: "aisk_next_check_timestamp_seconds", help: "When the account is checked next."},
		{name: "aisk_login_expires_timestamp_seconds", help: "When the login ends and a fresh login is needed (only for providers that publish it)."},
		{name: "aisk_token_expires_timestamp_seconds", help: "When the short-lived access token expires (renewed automatically by the provider CLI)."},
		{name: "aisk_subscription_active_until_timestamp_seconds", help: "Subscription paid-through date carried by the login, as of its last token renewal."},
		{name: "aisk_usage_checked_timestamp_seconds", help: "When the usage windows below were last read."},
		{name: "aisk_usage_used_percent", help: "Usage of each provider window (session, weekly, ...) when last read."},
		{name: "aisk_usage_resets_timestamp_seconds", help: "When each provider window resets."},
		{name: "aisk_usage_limited", help: "1 while the provider reports the window's limit as reached."},
	}
	byName := map[string]*family{}
	for _, f := range fams {
		byName[f.name] = f
	}
	byName["aisk_build_info"].add(fmt.Sprintf(`version="%s"`, esc(version)), 1)
	if !heartbeat.IsZero() {
		byName["aisk_heartbeat_timestamp_seconds"].samples = append(byName["aisk_heartbeat_timestamp_seconds"].samples,
			"aisk_heartbeat_timestamp_seconds "+formatFloat(ts(heartbeat)))
	}

	for _, s := range snaps {
		a, st := s.Account, s.State
		l := fmt.Sprintf(`provider="%s",account="%s"`, esc(a.Provider), esc(a.Name))
		plan := ""
		if s.Login != nil {
			plan = s.Login.Plan
			if !s.Login.LoginExpiresAt.IsZero() {
				byName["aisk_login_expires_timestamp_seconds"].add(l, ts(s.Login.LoginExpiresAt))
			}
			if !s.Login.TokenExpiresAt.IsZero() {
				byName["aisk_token_expires_timestamp_seconds"].add(l, ts(s.Login.TokenExpiresAt))
			}
			if !s.Login.SubscriptionUntil.IsZero() {
				byName["aisk_subscription_active_until_timestamp_seconds"].add(l, ts(s.Login.SubscriptionUntil))
			}
		}
		byName["aisk_account_info"].add(fmt.Sprintf(`%s,model="%s",adopted="%t",plan="%s"`, l, esc(s.Model), a.Adopted, esc(plan)), 1)
		byName["aisk_paused"].add(l, b2f(s.Paused))
		if st.ProbeKnown {
			byName["aisk_probe_success"].add(l, b2f(st.ProbeOK))
		}
		if !st.LastProbeOK.IsZero() {
			byName["aisk_last_probe_success_timestamp_seconds"].add(l, ts(st.LastProbeOK))
		}
		if st.PingKnown {
			byName["aisk_ping_success"].add(l, b2f(st.PingOK))
		}
		if !st.LastPing.IsZero() {
			byName["aisk_last_ping_timestamp_seconds"].add(l, ts(st.LastPing))
		}
		if !st.LastPingOK.IsZero() {
			byName["aisk_last_successful_ping_timestamp_seconds"].add(l, ts(st.LastPingOK))
		}
		if !st.WindowResetsAt.IsZero() {
			byName["aisk_window_resets_timestamp_seconds"].add(l, ts(st.WindowResetsAt))
		}
		if st.WindowUsedPercent != nil {
			byName["aisk_window_used_percent"].add(l, *st.WindowUsedPercent)
		}
		byName["aisk_window_confirmed"].add(l, b2f(st.WindowConfirmed))
		byName["aisk_pings_in_budget"].add(l, float64(st.PingsInBudget))
		byName["aisk_ping_budget_exhausted"].add(l, b2f(st.Reason == "ping budget exhausted"))
		if !st.NextCheck.IsZero() {
			byName["aisk_next_check_timestamp_seconds"].add(l, ts(st.NextCheck))
		}
		if s.Usage != nil {
			byName["aisk_usage_checked_timestamp_seconds"].add(l, ts(s.UsageAt))
			for _, w := range append([]window.Window{s.Usage.Session}, s.Usage.Others...) {
				wl := fmt.Sprintf(`%s,window="%s"`, l, esc(w.Name))
				if w.HasUsed {
					byName["aisk_usage_used_percent"].add(wl, w.UsedPercent)
				}
				if !w.ResetsAt.IsZero() {
					byName["aisk_usage_resets_timestamp_seconds"].add(wl, ts(w.ResetsAt))
				}
				byName["aisk_usage_limited"].add(wl, b2f(w.Limited))
			}
		}
	}

	var b strings.Builder
	for _, f := range fams {
		if len(f.samples) == 0 {
			continue
		}
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", f.name, f.help, f.name)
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
