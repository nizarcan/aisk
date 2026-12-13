// Package window is the provider-neutral usage-window model and the pure
// decision logic the engine acts on.
package window

import (
	"fmt"
	"iter"
	"slices"
	"time"
)

// Window is one usage limit window as a provider reports it.
type Window struct {
	// Name is the provider's label ("five_hour", "rolling", "weekly", ...).
	Name string `json:"name"`
	// ResetsAt is when the window ends; zero when none is running.
	ResetsAt time.Time `json:"resets_at,omitzero"`
	// UsedPercent is the share of the window's limit already used.
	UsedPercent float64 `json:"used_percent,omitempty"`
	HasUsed     bool    `json:"has_used,omitempty"`
	// Limited is true when the provider reports the limit as reached.
	Limited bool `json:"limited,omitempty"`
}

// Usage is a provider's usage report: the session window the keepalive acts
// on, plus the other windows for display.
type Usage struct {
	Session Window   `json:"session"`
	Others  []Window `json:"others,omitempty"`
}

// All yields the session window followed by any secondary windows without
// allocating a combined slice.
func (u *Usage) All() iter.Seq[Window] {
	return func(yield func(Window) bool) {
		if u == nil {
			return
		}
		if !yield(u.Session) {
			return
		}
		for _, w := range u.Others {
			if !yield(w) {
				return
			}
		}
	}
}

// Clone returns a deep copy of u (or nil if u is nil).
func (u *Usage) Clone() *Usage {
	if u == nil {
		return nil
	}
	return &Usage{
		Session: u.Session,
		Others:  slices.Clone(u.Others),
	}
}

// Params tune the decision for one provider.
type Params struct {
	Length time.Duration // nominal session window length (5h)
	Grace  time.Duration // wait past the window end before pinging
	// Slack: a window reported at least Length-Slack ahead with no usage is
	// the provider projecting a window, not one that is actually running.
	Slack time.Duration
}

// Reason names why a decision was taken.
type Reason string

const (
	ReasonNone      Reason = "none"      // no window on record
	ReasonLapsed    Reason = "lapsed"    // the window ended
	ReasonProjected Reason = "projected" // nothing anchored; endpoint projects a full window
	ReasonActive    Reason = "active"    // a window is running
	ReasonLimited   Reason = "limited"   // running and at its limit
)

// Decision says whether to ping now, or when to look again.
type Decision struct {
	Due      bool
	Reason   Reason
	NextAt   time.Time // when to check again if not due
	ResetsAt time.Time
}

func (d Decision) String() string {
	if d.Due {
		return fmt.Sprintf("due (%s)", d.Reason)
	}
	return fmt.Sprintf("%s until %s", d.Reason, d.ResetsAt.UTC().Format(time.RFC3339))
}

// Unused reports whether the window shows no usage at all.
func (w Window) Unused() bool { return !w.HasUsed || w.UsedPercent <= 0 }

// Decide applies the keepalive policy to one session window.
func Decide(w Window, now time.Time, p Params) Decision {
	if w.ResetsAt.IsZero() {
		return Decision{Due: true, Reason: ReasonNone, NextAt: now}
	}
	next := w.ResetsAt.Add(p.Grace)
	if !now.Before(next) {
		return Decision{Due: true, Reason: ReasonLapsed, NextAt: now, ResetsAt: w.ResetsAt}
	}
	if w.Limited {
		return Decision{Reason: ReasonLimited, NextAt: next, ResetsAt: w.ResetsAt}
	}
	if w.Unused() && w.ResetsAt.Sub(now) >= p.Length-p.Slack {
		return Decision{Due: true, Reason: ReasonProjected, NextAt: now, ResetsAt: w.ResetsAt}
	}
	return Decision{Reason: ReasonActive, NextAt: next, ResetsAt: w.ResetsAt}
}

// SameEnd reports whether two reported window ends describe one window.
func SameEnd(a, b time.Time) bool {
	d := a.Sub(b)
	if d < 0 {
		d = -d
	}
	return d <= 2*time.Minute
}
