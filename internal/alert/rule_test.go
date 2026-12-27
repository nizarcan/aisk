package alert

import (
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/window"
)

func TestRuleValidate(t *testing.T) {
	cases := []struct {
		name    string
		rule    Rule
		wantErr string
	}{
		{"no windows", Rule{Thresholds: []int{80}}, "windows"},
		{"threshold zero", Rule{Windows: []string{"weekly"}, Thresholds: []int{0}}, "1-99"},
		{"threshold 100", Rule{Windows: []string{"weekly"}, Thresholds: []int{100}}, "1-99"},
		{"mention with at", Rule{Windows: []string{"weekly"}, Mention: []string{"@alice"}}, "without @"},
		{"valid", Rule{Windows: []string{"weekly"}, Thresholds: []int{1, 80, 99}, Mention: []string{"alice", "bob.smith", "carol-x_y"}}, ""},
		{"valid minimal", Rule{Windows: []string{"weekly"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.rule.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestRuleAdvance(t *testing.T) {
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	end1 := base.Add(5 * time.Hour)
	endJitter := end1.Add(90 * time.Second)
	endMoved := base.Add(10 * time.Hour)
	end2 := base.Add(12 * time.Hour)
	win := func(end time.Time, used float64, limited bool) window.Window {
		return window.Window{Name: "weekly", ResetsAt: end, UsedPercent: used, HasUsed: true, Limited: limited}
	}
	defaults := Rule{Thresholds: []int{80, 95}}
	type step struct {
		at     time.Time
		window window.Window
		due    bool
		want   mark
	}
	cases := []struct {
		name  string
		rule  Rule
		steps []step
	}{
		{
			name: "below all thresholds is silent",
			rule: defaults,
			steps: []step{
				{base, win(end1, 50, false), false, mark{}},
				{base.Add(10 * time.Minute), win(end1, 79.9, false), false, mark{}},
			},
		},
		{
			name: "crossing alerts once then next threshold",
			rule: defaults,
			steps: []step{
				{base.Add(time.Hour), win(end1, 80, false), true, mark{end1, 80}},
				{base.Add(time.Hour + 5*time.Minute), win(end1, 84, false), false, mark{end1, 80}},
				{base.Add(time.Hour + 10*time.Minute), win(end1, 95, false), true, mark{end1, 95}},
				{base.Add(time.Hour + 15*time.Minute), win(end1, 99, false), false, mark{end1, 95}},
			},
		},
		{
			name: "jump past several alerts once with highest",
			rule: defaults,
			steps: []step{
				{base.Add(time.Hour), win(end1, 97, false), true, mark{end1, 95}},
				{base.Add(time.Hour + 5*time.Minute), win(end1, 97, false), false, mark{end1, 95}},
			},
		},
		{
			name: "limited alerts at 100",
			rule: defaults,
			steps: []step{
				{base.Add(time.Hour), win(end1, 85, false), true, mark{end1, 80}},
				{base.Add(time.Hour + 5*time.Minute), win(end1, 85, true), true, mark{end1, 100}},
				{base.Add(time.Hour + 10*time.Minute), win(end1, 85, true), false, mark{end1, 100}},
			},
		},
		{
			name: "dip and re-cross within same window is silent",
			rule: defaults,
			steps: []step{
				{base.Add(time.Hour), win(end1, 85, false), true, mark{end1, 80}},
				{base.Add(time.Hour + 5*time.Minute), win(end1, 60, false), false, mark{end1, 80}},
				{base.Add(time.Hour + 10*time.Minute), win(end1, 90, false), false, mark{end1, 80}},
			},
		},
		{
			name: "end jitter under two minutes is same window",
			rule: defaults,
			steps: []step{
				{base.Add(time.Hour), win(end1, 85, false), true, mark{end1, 80}},
				{base.Add(time.Hour + 5*time.Minute), win(endJitter, 85, false), false, mark{end1, 80}},
			},
		},
		{
			name: "new window after old end alerts again",
			rule: defaults,
			steps: []step{
				{base.Add(time.Hour), win(end1, 85, false), true, mark{end1, 80}},
				{end1.Add(time.Minute), win(end2, 85, false), true, mark{end2, 80}},
			},
		},
		{
			name: "early reset re-arms",
			rule: defaults,
			steps: []step{
				{base.Add(time.Hour), win(end1, 85, false), true, mark{end1, 80}},
				{base.Add(time.Hour + 10*time.Minute), win(endMoved, 30, false), false, mark{}},
				{base.Add(time.Hour + 20*time.Minute), win(endMoved, 85, false), true, mark{endMoved, 80}},
			},
		},
		{
			name: "moved end with same level is silent before old end",
			rule: defaults,
			steps: []step{
				{base.Add(time.Hour), win(end1, 85, false), true, mark{end1, 80}},
				{base.Add(time.Hour + 10*time.Minute), win(endMoved, 85, false), false, mark{end1, 80}},
			},
		},
		{
			name: "zero or past resets is silent",
			rule: defaults,
			steps: []step{
				{base.Add(time.Hour), win(end1, 85, false), true, mark{end1, 80}},
				{base.Add(time.Hour + 5*time.Minute), win(time.Time{}, 99, true), false, mark{end1, 80}},
				{base.Add(time.Hour + 10*time.Minute), win(base.Add(-time.Hour), 99, true), false, mark{end1, 80}},
			},
		},
		{
			name: "empty thresholds alerts only at limit",
			rule: Rule{},
			steps: []step{
				{base.Add(time.Hour), win(end1, 90, false), false, mark{}},
				{base.Add(time.Hour + 5*time.Minute), win(end1, 100, false), false, mark{}},
				{base.Add(time.Hour + 10*time.Minute), win(end1, 100, true), true, mark{end1, 100}},
				{base.Add(time.Hour + 15*time.Minute), win(end1, 50, true), false, mark{end1, 100}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			last := mark{}
			for i, st := range tc.steps {
				next, due := tc.rule.advance(last, st.window, st.at)
				if due != st.due {
					t.Fatalf("step %d: due=%v, want %v", i, due, st.due)
				}
				if next.Level != st.want.Level || !next.ResetsAt.Equal(st.want.ResetsAt) {
					t.Fatalf("step %d: mark=%+v, want %+v", i, next, st.want)
				}
				last = next
			}
		})
	}
}
