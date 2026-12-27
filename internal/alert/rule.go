// Package alert tells people when a subscription's usage window fills up. It
// is independent of the keepalive engine: accounts opt in with Rules, and only
// those are read.
package alert

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/nizarcan/aisk/internal/window"
)

// Rules are one account's alert settings. Rules may share a window, so that
// different people are tagged at different thresholds.
type Rules []Rule

// Rule tags people when one of its windows reaches one of its thresholds.
type Rule struct {
	// Windows are the provider's window names to alert on ("weekly", ...).
	Windows []string `toml:"windows"`
	// Thresholds are used percentages; reaching the limit always alerts.
	Thresholds []int `toml:"thresholds"`
	// Mention lists the usernames tagged in the message.
	Mention []string `toml:"mention"`
}

// DefaultThresholds apply to a rule that sets none.
var DefaultThresholds = []int{80, 95}

// limitLevel is the level of a window whose limit is reached.
const limitLevel = 100

var usernameRE = regexp.MustCompile(`^[a-z0-9._-]+$`)

// Validate reports the first invalid setting.
func (r Rule) Validate() error {
	if len(r.Windows) == 0 {
		return errors.New("windows must name at least one usage window")
	}
	for _, t := range r.Thresholds {
		if t < 1 || t >= limitLevel {
			return fmt.Errorf("thresholds must be 1-99 (got %d; reaching the limit always alerts)", t)
		}
	}
	for _, m := range r.Mention {
		if !usernameRE.MatchString(m) {
			return fmt.Errorf("mention %q must be a username without @", m)
		}
	}
	return nil
}

// level is the highest threshold w has reached: 0 below all of them or when
// the rule does not watch w, limitLevel at the limit.
func (r Rule) level(w window.Window) int {
	if !slices.Contains(r.Windows, w.Name) {
		return 0
	}
	if w.Limited {
		return limitLevel
	}
	level := 0
	for _, t := range r.Thresholds {
		if w.UsedPercent >= float64(t) {
			level = max(level, t)
		}
	}
	return level
}

// windows lists every window name the rules watch, once.
func (rs Rules) windows() []string {
	var names []string
	for _, r := range rs {
		for _, name := range r.Windows {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// mark is the last alert sent for a window.
type mark struct {
	ResetsAt time.Time `json:"resets_at,omitzero"`
	Level    int       `json:"level,omitempty"`
}

// advance compares a reading with the last alert. due says to send one, tagging
// mention, and next is what to remember once it is sent. Each level alerts once
// per window, and tags the people of every rule that newly reached a level.
func (rs Rules) advance(last mark, w window.Window, now time.Time) (next mark, mention []string, due bool) {
	if !w.ResetsAt.After(now) {
		return last, nil, false // no window running, or a stale report of an ended one
	}
	level := 0
	for _, r := range rs {
		level = max(level, r.level(w))
	}
	// A moved end alone is not a new window: some providers shift it while the
	// window runs, which would repeat the alert on every reading.
	if !window.SameEnd(last.ResetsAt, w.ResetsAt) && (!now.Before(last.ResetsAt) || level < last.Level) {
		last = mark{}
	}
	if level <= last.Level {
		return last, nil, false
	}
	for _, r := range rs {
		if r.level(w) <= last.Level {
			continue
		}
		for _, name := range r.Mention {
			if !slices.Contains(mention, name) {
				mention = append(mention, name)
			}
		}
	}
	return mark{ResetsAt: w.ResetsAt, Level: level}, mention, true
}
