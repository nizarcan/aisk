package alert

import (
	"fmt"
	"strings"
	"time"

	"github.com/nizarcan/aisk/internal/window"
)

// message renders the alert for w as Markdown.
func message(id string, w window.Window, mention []string, now time.Time) string {
	name := strings.ReplaceAll(w.Name, "_", " ")
	var b strings.Builder
	if w.Limited {
		fmt.Fprintf(&b, "🚨 **%s**: %s limit reached", id, name)
	} else {
		fmt.Fprintf(&b, "⚠️ **%s**: %s usage at %d%%", id, name, int(w.UsedPercent))
	}
	fmt.Fprintf(&b, ", resets in %s (%s)", remaining(w.ResetsAt.Sub(now)), resetTime(w.ResetsAt, now))
	if len(mention) > 0 {
		b.WriteString(" cc: @" + strings.Join(mention, " @"))
	}
	return b.String()
}

// remaining rounds d to its largest useful unit; the exact time follows it.
func remaining(d time.Duration) string {
	if m := d.Round(time.Minute); m < time.Hour {
		return fmt.Sprintf("%dm", int(m.Minutes()))
	}
	if h := d.Round(time.Hour); h < 48*time.Hour {
		return fmt.Sprintf("%dh", int(h.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Round(24*time.Hour).Hours())/24)
}

// resetTime names the weekday while that is unambiguous, else the date.
func resetTime(t, now time.Time) string {
	layout := "Mon 15:04 UTC"
	if t.Sub(now) > 6*24*time.Hour {
		layout = "2 Jan 15:04 UTC"
	}
	return t.UTC().Round(time.Minute).Format(layout)
}
