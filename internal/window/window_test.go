package window

import (
	"testing"
	"time"
)

var params = Params{Length: 5 * time.Hour, Grace: time.Minute, Slack: 5 * time.Minute}

func TestDecide(t *testing.T) {
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		w      Window
		due    bool
		reason Reason
	}{
		{"no window", Window{}, true, ReasonNone},
		{"active", Window{ResetsAt: now.Add(2 * time.Hour), UsedPercent: 30, HasUsed: true}, false, ReasonActive},
		{"inside grace", Window{ResetsAt: now.Add(-30 * time.Second), UsedPercent: 30, HasUsed: true}, false, ReasonActive},
		{"lapsed", Window{ResetsAt: now.Add(-2 * time.Minute)}, true, ReasonLapsed},
		{"projected", Window{ResetsAt: now.Add(5 * time.Hour), HasUsed: true}, true, ReasonProjected},
		{"fresh with usage", Window{ResetsAt: now.Add(5 * time.Hour), UsedPercent: 0.1, HasUsed: true}, false, ReasonActive},
		{"unused but shorter", Window{ResetsAt: now.Add(3 * time.Hour), HasUsed: true}, false, ReasonActive},
		{"limited", Window{ResetsAt: now.Add(time.Hour), UsedPercent: 100, HasUsed: true, Limited: true}, false, ReasonLimited},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := Decide(c.w, now, params)
			if d.Due != c.due || d.Reason != c.reason {
				t.Fatalf("got due=%v reason=%s, want due=%v reason=%s", d.Due, d.Reason, c.due, c.reason)
			}
			if !d.Due && !d.NextAt.Equal(c.w.ResetsAt.Add(params.Grace)) {
				t.Fatalf("next %s, want resets+grace", d.NextAt)
			}
		})
	}
}

func TestSameEnd(t *testing.T) {
	a := time.Date(2026, 12, 5, 19, 0, 0, 0, time.UTC)
	if !SameEnd(a, a.Add(90*time.Second)) || SameEnd(a, a.Add(5*time.Minute)) {
		t.Fatal("SameEnd tolerance wrong")
	}
}
