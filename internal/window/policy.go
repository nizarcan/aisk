package window

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ActiveHours restricts when keepalive pings may run. An empty ActiveHours
// (From == "" && To == "" && len(Days) == 0) allows pings at all times.
type ActiveHours struct {
	// From and To are 24-hour "HH:MM" wall-clock times in Timezone.
	// When From > To the range spans midnight (e.g. "22:00" to "06:00").
	From string `json:"from,omitempty" toml:"from"`
	To   string `json:"to,omitempty" toml:"to"`
	// Timezone is an IANA timezone name (e.g. "America/New_York", "UTC");
	// empty means the host's local timezone.
	Timezone string `json:"timezone,omitempty" toml:"timezone"`
	// Days optionally restricts active weekdays (e.g. ["mon","tue","wed","thu","fri"]).
	// Empty means every day of the week.
	Days []string `json:"days,omitempty" toml:"days"`
}

// Enabled reports whether any active-hours restriction is configured.
func (a ActiveHours) Enabled() bool {
	return a.From != "" || a.To != "" || len(a.Days) > 0
}

type parsedPolicy struct {
	hasHours     bool
	fromH, fromM int
	toH, toM     int
	loc          *time.Location
	days         [7]bool
}

func parseHHMM(s string) (h, m int, err error) {
	hs, ms, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok || len(ms) != 2 {
		return 0, 0, fmt.Errorf("invalid time %q (want HH:MM)", s)
	}
	h, err = strconv.Atoi(hs)
	if err != nil || h < 0 || h > 23 {
		return 0, 0, fmt.Errorf("invalid hour in %q (want 00-23)", s)
	}
	m, err = strconv.Atoi(ms)
	if err != nil || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("invalid minute in %q (want 00-59)", s)
	}
	return h, m, nil
}

func parseWeekday(s string) (time.Weekday, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "sun", "sunday":
		return time.Sunday, nil
	case "mon", "monday":
		return time.Monday, nil
	case "tue", "tues", "tuesday":
		return time.Tuesday, nil
	case "wed", "wednesday":
		return time.Wednesday, nil
	case "thu", "thur", "thurs", "thursday":
		return time.Thursday, nil
	case "fri", "friday":
		return time.Friday, nil
	case "sat", "saturday":
		return time.Saturday, nil
	default:
		return 0, fmt.Errorf("unknown weekday %q", s)
	}
}

func (a ActiveHours) parse() (parsedPolicy, error) {
	var p parsedPolicy
	p.loc = time.Local
	if tz := strings.TrimSpace(a.Timezone); tz != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			return p, fmt.Errorf("timezone %q: %w", tz, err)
		}
		p.loc = loc
	}
	if a.From != "" || a.To != "" {
		if a.From == "" || a.To == "" {
			return p, fmt.Errorf("active_hours requires both from and to")
		}
		var err error
		if p.fromH, p.fromM, err = parseHHMM(a.From); err != nil {
			return p, fmt.Errorf("active_hours.from: %w", err)
		}
		if p.toH, p.toM, err = parseHHMM(a.To); err != nil {
			return p, fmt.Errorf("active_hours.to: %w", err)
		}
		if p.fromH == p.toH && p.fromM == p.toM {
			return p, fmt.Errorf("active_hours.from and to cannot be equal (%s)", a.From)
		}
		p.hasHours = true
	}
	if len(a.Days) == 0 {
		for i := range p.days {
			p.days[i] = true
		}
	} else {
		for _, d := range a.Days {
			wd, err := parseWeekday(d)
			if err != nil {
				return p, fmt.Errorf("active_hours.days: %w", err)
			}
			p.days[wd] = true
		}
	}
	return p, nil
}

// Validate checks that a is well-formed.
func (a ActiveHours) Validate() error {
	if !a.Enabled() {
		return nil
	}
	_, err := a.parse()
	return err
}

// NextAllowed reports whether now falls inside a's active hours. When allowed
// is false, next is the earliest time after now when pings are allowed again.
func (a ActiveHours) NextAllowed(now time.Time) (allowed bool, next time.Time, err error) {
	if !a.Enabled() {
		return true, now, nil
	}
	p, err := a.parse()
	if err != nil {
		return false, time.Time{}, err
	}
	t := now.In(p.loc)
	y, mo, d := t.Date()
	mins := t.Hour()*60 + t.Minute()

	if !p.hasHours {
		if p.days[t.Weekday()] {
			return true, now, nil
		}
		for offset := 1; offset <= 7; offset++ {
			cand := time.Date(y, mo, d+offset, 0, 0, 0, 0, p.loc)
			if p.days[cand.Weekday()] {
				return false, cand, nil
			}
		}
		return false, now, fmt.Errorf("active_hours has no enabled days")
	}

	fromMin := p.fromH*60 + p.fromM
	toMin := p.toH*60 + p.toM

	if fromMin < toMin {
		// Same-day range: [from, to) on allowed weekdays.
		if p.days[t.Weekday()] && mins >= fromMin && mins < toMin {
			return true, now, nil
		}
		startOffset := 0
		if mins >= fromMin {
			startOffset = 1
		}
		for offset := startOffset; offset <= 7; offset++ {
			cand := time.Date(y, mo, d+offset, p.fromH, p.fromM, 0, 0, p.loc)
			if p.days[cand.Weekday()] {
				return false, cand, nil
			}
		}
	} else {
		// Overnight range: [from, 24:00) on an allowed day, continuing [00:00, to)
		// into the following calendar day.
		yesterday := (t.Weekday() + 6) % 7
		if (p.days[t.Weekday()] && mins >= fromMin) || (p.days[yesterday] && mins < toMin) {
			return true, now, nil
		}
		for offset := 0; offset <= 7; offset++ {
			cand := time.Date(y, mo, d+offset, p.fromH, p.fromM, 0, 0, p.loc)
			if !cand.After(t) {
				continue
			}
			if p.days[cand.Weekday()] {
				return false, cand, nil
			}
		}
	}
	return false, now, fmt.Errorf("active_hours has no enabled days")
}
