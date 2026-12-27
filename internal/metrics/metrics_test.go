package metrics

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/alert"
	"github.com/nizarcan/aisk/internal/engine"
	"github.com/nizarcan/aisk/internal/live"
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
	out := Render(e, nil, "v0.1.0")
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
		`aisk_usage_used_percent{provider="claude",account="work",window="seven_day"} 41.5`,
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

type counterProv struct {
	pinged bool
}

func (c *counterProv) ID() string           { return "counterprov" }
func (c *counterProv) DisplayName() string  { return "Counter" }
func (c *counterProv) DefaultModel() string { return "m" }
func (c *counterProv) Params() window.Params {
	return window.Params{Length: 5 * time.Hour, Grace: time.Minute}
}
func (c *counterProv) ConfirmAt(p time.Time) time.Time { return p.Add(15 * time.Minute) }
func (c *counterProv) Login(context.Context, *account.Account, provider.LoginOptions) error {
	return nil
}
func (c *counterProv) Doctor(context.Context, *account.Account) []provider.Check { return nil }
func (c *counterProv) LoginInfo(*account.Account) (*provider.LoginInfo, error) {
	return &provider.LoginInfo{Plan: "pro"}, nil
}
func (c *counterProv) Probe(context.Context, *account.Account) (*window.Usage, error) {
	if !c.pinged {
		return &window.Usage{Session: window.Window{Name: "five_hour"}}, nil
	}
	return &window.Usage{Session: window.Window{Name: "five_hour", ResetsAt: time.Now().Add(5 * time.Hour), UsedPercent: 1, HasUsed: true}}, nil
}
func (c *counterProv) Ping(context.Context, *account.Account) (*provider.PingResult, error) {
	c.pinged = true
	cost := 0.00012
	return &provider.PingResult{Reply: "hi", CostUSD: &cost, Duration: 250 * time.Millisecond}, nil
}

func TestRenderCountersAndDurations(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "counterprov", Name: "one"}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	e := engine.New(engine.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if _, err := e.Step(context.Background(), a, &counterProv{}, false); err != nil {
		t.Fatal(err)
	}
	out := Render(e, nil, "v1.0.0")
	for _, want := range []string{
		"# TYPE aisk_probes_total counter",
		`aisk_probes_total{provider="counterprov",account="one",outcome="ok"} 1`,
		"# TYPE aisk_pings_total counter",
		`aisk_pings_total{provider="counterprov",account="one",outcome="ok"} 1`,
		"# TYPE aisk_ping_cost_usd_total counter",
		`aisk_ping_cost_usd_total{provider="counterprov",account="one"} 0.00012`,
		`aisk_last_ping_duration_seconds{provider="counterprov",account="one"} 0.25`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestRenderAlertHealth(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	e := engine.New(engine.Options{})
	rules := map[string]alert.Rules{
		"fake:bad":  {},
		"fake:good": {},
	}
	mon := alert.NewMonitor(alert.Options{
		Rules:    rules,
		Interval: time.Hour,
		Reader:   live.NewReader(context.Background(), live.Options{Timeout: time.Second}),
		Send:     func(context.Context, string) error { return nil },
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Account: func(id string) (*account.Account, error) {
			if id == "fake:bad" {
				return nil, errors.New("no such account")
			}
			return &account.Account{Provider: "fake", Name: "good"}, nil
		},
		Provider: func(string) (provider.Provider, error) { return &counterProv{}, nil },
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mon.Run(ctx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for len(mon.Health()) != 2 {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("health=%v", mon.Health())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("monitor did not stop")
	}
	out := Render(e, mon, "v1.0.0")
	for _, want := range []string{
		"# TYPE aisk_alert_check_success gauge",
		`aisk_alert_check_success{provider="fake",account="bad"} 0`,
		`aisk_alert_check_success{provider="fake",account="good"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
