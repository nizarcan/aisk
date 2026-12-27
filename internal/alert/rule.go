// Package alert tells people when a subscription's usage window fills up. It
// is independent of the keepalive engine: accounts opt in with a Rule, and only
// those are read.
package alert

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/nizarcan/aisk/internal/window"
)

// Rule is one account's alert settings.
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

// level is the highest threshold w has reached: 0 below all of them,
// limitLevel at the limit.
func (r Rule) level(w window.Window) int {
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

// mark is the last alert sent for a window.
type mark struct {
	ResetsAt time.Time `json:"resets_at,omitzero"`
	Level    int       `json:"level,omitempty"`
}

// advance compares a reading with the last alert. due says to send one, and
// next is what to remember once it is sent. Each level alerts once per window.
func (r Rule) advance(last mark, w window.Window, now time.Time) (next mark, due bool) {
	if !w.ResetsAt.After(now) {
		return last, false // no window running, or a stale report of an ended one
	}
	level := r.level(w)
	// A moved end alone is not a new window: some providers shift it while the
	// window runs, which would repeat the alert on every reading.
	if !window.SameEnd(last.ResetsAt, w.ResetsAt) && (!now.Before(last.ResetsAt) || level < last.Level) {
		last = mark{}
	}
	if level <= last.Level {
		return last, false
	}
	return mark{ResetsAt: w.ResetsAt, Level: level}, true
}
