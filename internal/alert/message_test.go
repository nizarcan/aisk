package alert

import (
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/window"
)

func TestMessage(t *testing.T) {
	now := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		id      string
		window  window.Window
		mention []string
		want    string
	}{
		{
			name:    "exact example",
			id:      "opencode-go:personal",
			window:  window.Window{Name: "weekly", UsedPercent: 88, HasUsed: true, ResetsAt: time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)},
			mention: []string{"alice", "bob"},
			want:    "⚠️ **opencode-go:personal**: weekly usage at 88%, resets in 7h (Mon 00:00 UTC) cc: @alice @bob",
		},
		{
			name:    "limit variant and underscores",
			id:      "claude:work",
			window:  window.Window{Name: "five_hour", UsedPercent: 100, HasUsed: true, Limited: true, ResetsAt: now.Add(2 * time.Hour)},
			mention: []string{"alice"},
			want:    "🚨 **claude:work**: five hour limit reached, resets in 2h (Sun 19:00 UTC) cc: @alice",
		},
		{
			name:    "no mentions means no cc",
			id:      "fake:a",
			window:  window.Window{Name: "weekly", UsedPercent: 20, HasUsed: true, ResetsAt: now.Add(7 * time.Hour)},
			mention: nil,
			want:    "⚠️ **fake:a**: weekly usage at 20%, resets in 7h (Mon 00:00 UTC)",
		},
		{
			name:    "empty mention list",
			id:      "fake:a",
			window:  window.Window{Name: "weekly", UsedPercent: 20, HasUsed: true, ResetsAt: now.Add(45 * time.Minute)},
			mention: []string{},
			want:    "⚠️ **fake:a**: weekly usage at 20%, resets in 45m (Sun 17:45 UTC)",
		},
		{
			name:    "percent truncation underscores days and multiple mentions",
			id:      "fake:work",
			window:  window.Window{Name: "seven_day_opus", UsedPercent: 99.6, HasUsed: true, ResetsAt: now.Add(50 * time.Hour)},
			mention: []string{"alice", "bob"},
			want:    "⚠️ **fake:work**: seven day opus usage at 99%, resets in 2d (Tue 19:00 UTC) cc: @alice @bob",
		},
		{
			name:    "date form over six days",
			id:      "fake:long",
			window:  window.Window{Name: "monthly", UsedPercent: 30, HasUsed: true, ResetsAt: now.Add(7 * 24 * time.Hour)},
			mention: nil,
			want:    "⚠️ **fake:long**: monthly usage at 30%, resets in 7d (3 Jan 17:00 UTC)",
		},
		{
			name:    "reset rounds to next minute",
			id:      "fake:a",
			window:  window.Window{Name: "weekly", UsedPercent: 12, HasUsed: true, ResetsAt: time.Date(2026, 12, 27, 18, 59, 59, 900000000, time.UTC)},
			mention: nil,
			want:    "⚠️ **fake:a**: weekly usage at 12%, resets in 2h (Sun 19:00 UTC)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := message(tc.id, tc.window, tc.mention, now)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
