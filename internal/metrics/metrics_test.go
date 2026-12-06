package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/engine"
	"github.com/nizarcan/aisk/internal/provider"
	_ "github.com/nizarcan/aisk/internal/provider/claude"
	"github.com/nizarcan/aisk/internal/state"
	"github.com/nizarcan/aisk/internal/window"
)

func TestRender(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	e := engine.New(engine.Options{})
	e.Beat()
	a := &account.Account{Provider: "claude", Name: "work"}
	p, _ := provider.Get("claude")
	used := 4.0
	e.Record(a, p, &state.State{
		ProbeKnown: true, ProbeOK: true, PingKnown: true, PingOK: false,
		WindowResetsAt: time.Unix(1796515200, 0), WindowUsedPercent: &used, WindowConfirmed: true,
		Usage: &window.Usage{
			Session: window.Window{Name: "five_hour", UsedPercent: 4, HasUsed: true, ResetsAt: time.Unix(1796515200, 0)},
			Others:  []window.Window{{Name: "seven_day", UsedPercent: 41.5, HasUsed: true, Limited: true}},
		},
		UsageAt: time.Unix(1796500000, 0),
	})
	out := Render(e, "v0.1.0")
	if strings.Contains(out, "aisk_login_expires_timestamp_seconds{") {
		t.Error("no credentials file: login expiry must be omitted")
	}
	for _, want := range []string{
		`aisk_build_info{version="v0.1.0"} 1`,
		`aisk_probe_success{provider="claude",account="work"} 1`,
		`aisk_ping_success{provider="claude",account="work"} 0`,
		`aisk_window_resets_timestamp_seconds{provider="claude",account="work"} 1796515200`,
		`aisk_window_used_percent{provider="claude",account="work"} 4`,
		`aisk_account_info{provider="claude",account="work",model="haiku",adopted="false",plan=""} 1`,
		"# TYPE aisk_heartbeat_timestamp_seconds gauge",
		`aisk_usage_checked_timestamp_seconds{provider="claude",account="work"} 1796500000`,
		`aisk_usage_used_percent{provider="claude",account="work",window="seven_day"} 41.500000`,
		`aisk_usage_resets_timestamp_seconds{provider="claude",account="work",window="five_hour"} 1796515200`,
		`aisk_usage_limited{provider="claude",account="work",window="seven_day"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "aisk_last_ping_timestamp_seconds{") {
		t.Error("unset timestamps must be omitted")
	}
}
