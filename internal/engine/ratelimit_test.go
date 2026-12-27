package engine

import (
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/provider"
	_ "github.com/nizarcan/aisk/internal/provider/antigravity"
	_ "github.com/nizarcan/aisk/internal/provider/claude"
	_ "github.com/nizarcan/aisk/internal/provider/codex"
	_ "github.com/nizarcan/aisk/internal/provider/opencodego"
	"github.com/nizarcan/aisk/internal/window"
)

var errRateLimited = &provider.HTTPError{Status: 429, Body: "Rate limited."}

func session(resets time.Time, used float64) *window.Usage {
	return &window.Usage{Session: window.Window{Name: "five_hour", ResetsAt: resets, UsedPercent: used, HasUsed: true}}
}

// The usage endpoint refuses every keepalive read from the ping on, while alert
// reads get through and still show the new window as unused.
func TestRateLimitedAfterPingUsesObservedUsage(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock, anchors: true}
	calls := 0
	f.probeFn = func() (*window.Usage, error) {
		if calls++; calls == 1 {
			return session(clock.Add(5*time.Hour), 0), nil
		}
		return nil, errRateLimited
	}
	_, st := step(t, e, a, f, clock)
	if f.pings != 1 || st.ProbeOK {
		t.Fatalf("ping step: pings=%d probeOK=%v", f.pings, st.ProbeOK)
	}
	ends := f.resets

	*clock = clock.Add(time.Minute)
	e.ObserveUsage(a.ID(), session(ends, 0), *clock)
	*clock = clock.Add(time.Minute)
	d, st := step(t, e, a, f, clock)
	if f.pings != 1 || !st.ProbeOK || st.Reason != "confirming" || !st.WindowResetsAt.Equal(ends) {
		t.Fatalf("with a recent reading: pings=%d state=%+v", f.pings, st)
	}
	if d != 13*time.Minute {
		t.Fatalf("next check in %s, want at the confirmation time", d)
	}

	// A reading from before the confirmation time cannot confirm.
	e.ObserveUsage(a.ID(), session(ends, 0), clock.Add(12*time.Minute))
	*clock = clock.Add(13 * time.Minute)
	if _, st = step(t, e, a, f, clock); st.ProbeOK || st.WindowConfirmed {
		t.Fatalf("confirmed by an early reading: %+v", st)
	}

	*clock = clock.Add(2 * time.Minute)
	e.ObserveUsage(a.ID(), session(ends, 0), clock.Add(-time.Minute))
	if _, st = step(t, e, a, f, clock); f.pings != 1 || !st.WindowConfirmed || st.ProbeFailures != 0 {
		t.Fatalf("not confirmed: pings=%d state=%+v", f.pings, st)
	}
}

func TestRateLimitedAtWindowEndStillPings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		age   time.Duration
		err   error
		pings int
	}{
		{"recent reading", 4 * time.Minute, errRateLimited, 1},
		{"old reading", 6 * time.Minute, errRateLimited, 0},
		{"other errors do not fall back", 4 * time.Minute, &provider.HTTPError{Status: 500}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, a, clock := setup(t)
			ends := clock.Add(10 * time.Minute)
			f := &fake{t: t, clock: clock, anchors: true, resets: ends, used: 40}
			step(t, e, a, f, clock)

			*clock = ends.Add(time.Minute)
			e.ObserveUsage(a.ID(), session(ends, 41), clock.Add(-tc.age))
			f.probeFn = func() (*window.Usage, error) { return nil, tc.err }
			if step(t, e, a, f, clock); f.pings != tc.pings {
				t.Fatalf("pings=%d, want %d", f.pings, tc.pings)
			}
		})
	}
}

func TestRecentUsageWithinEverySlack(t *testing.T) {
	for _, id := range provider.IDs() {
		p, err := provider.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if s := p.Params().Slack; recentUsage > s {
			t.Errorf("%s: recentUsage %s exceeds slack %s", id, recentUsage, s)
		}
	}
}
