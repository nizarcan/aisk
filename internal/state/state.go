// Package state persists per-account runtime state and serialises access
// between the daemon and manual commands.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/fsutil"
	"github.com/nizarcan/aisk/internal/window"
)

// ErrCorrupt reports a state file that could not be parsed as JSON. Load still
// returns a usable empty State alongside an error wrapping ErrCorrupt so
// callers can log it and continue without wedging the account.
var ErrCorrupt = errors.New("corrupt state file")

// Engine state reasons stored in State.Reason.
const (
	ReasonPaused             = "paused"
	ReasonOutsideActiveHours = "outside active hours"
	ReasonConfirming         = "confirming"
	ReasonBudgetExhausted    = "ping budget exhausted"
	ReasonProbeFailing       = "usage check failing"
	ReasonPingFailing        = "ping failing"
	ReasonNoWindowAfterPing  = "no window after ping"
	ReasonTokenExpired       = "token-expired"
	ReasonUnconfirmed        = "unconfirmed"
	ReasonForced             = "forced"
)

// Pending is a ping whose window has not been confirmed yet.
type Pending struct {
	PingAt   time.Time `json:"ping_at"`
	ResetsAt time.Time `json:"resets_at"`
	// CheckAt is when a re-probe can tell a running window from a projection.
	CheckAt time.Time `json:"check_at"`
}

// State is everything the engine remembers about one account.
type State struct {
	LastCheck time.Time `json:"last_check,omitzero"`

	ProbeKnown      bool      `json:"probe_known,omitempty"`
	ProbeOK         bool      `json:"probe_ok,omitempty"`
	ProbeError      string    `json:"probe_error,omitempty"`
	LastProbeOK     time.Time `json:"last_probe_ok,omitzero"`
	ProbeFailures   int       `json:"probe_failures,omitempty"`
	AuthNeedRefresh bool      `json:"auth_need_refresh,omitempty"`

	PingKnown     bool      `json:"ping_known,omitempty"`
	PingOK        bool      `json:"ping_ok,omitempty"`
	PingDetail    string    `json:"ping_detail,omitempty"`
	PingCostUSD   *float64  `json:"ping_cost_usd,omitempty"`
	LastPing      time.Time `json:"last_ping,omitzero"`
	LastPingOK    time.Time `json:"last_ping_ok,omitzero"`
	PingFailures  int       `json:"ping_failures,omitempty"`
	PingsInBudget int       `json:"pings_in_budget,omitempty"`
	BudgetStart   time.Time `json:"budget_start,omitzero"`

	WindowResetsAt    time.Time `json:"window_resets_at,omitzero"`
	WindowUsedPercent *float64  `json:"window_used_percent,omitempty"`
	WindowConfirmed   bool      `json:"window_confirmed,omitempty"`
	LastConfirmed     time.Time `json:"last_confirmed,omitzero"`
	Pending           *Pending  `json:"pending,omitempty"`

	// Usage is the last full usage report (every window), for display.
	Usage   *window.Usage `json:"usage,omitempty"`
	UsageAt time.Time     `json:"usage_at,omitzero"`

	NextCheck time.Time `json:"next_check,omitzero"`
	NextPing  time.Time `json:"next_ping,omitzero"`
	Reason    string    `json:"reason,omitempty"`
}

// Clone returns a deep copy of s safe for concurrent readers.
func (s State) Clone() State {
	if s.PingCostUSD != nil {
		v := *s.PingCostUSD
		s.PingCostUSD = &v
	}
	if s.WindowUsedPercent != nil {
		v := *s.WindowUsedPercent
		s.WindowUsedPercent = &v
	}
	if s.Pending != nil {
		p := *s.Pending
		s.Pending = &p
	}
	s.Usage = s.Usage.Clone()
	return s
}

// BudgetExhausted reports whether the ping budget currently blocks pings.
func (s State) BudgetExhausted(now time.Time, maxPings int, windowLen time.Duration) bool {
	if maxPings > 0 && !s.BudgetStart.IsZero() && windowLen > 0 {
		return s.PingsInBudget >= maxPings && now.Sub(s.BudgetStart) < windowLen
	}
	return s.Reason == ReasonBudgetExhausted
}

func file(a *account.Account) string { return filepath.Join(a.StateDir(), "state.json") }

// PausedFile exists while the account is paused.
func PausedFile(a *account.Account) string { return filepath.Join(a.StateDir(), "paused") }

// Paused reports whether the account is paused.
func Paused(a *account.Account) bool {
	_, err := os.Stat(PausedFile(a))
	return err == nil
}

// Load reads the account state; a missing file is an empty state. A corrupt
// file is backed up to state.json.corrupt and Load returns an empty State
// alongside an error wrapping ErrCorrupt.
func Load(a *account.Account) (*State, error) {
	path := file(a)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &State{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil {
		// Preserve the corrupt file for inspection without wedging the account.
		_ = os.Rename(path, path+".corrupt")
		return &State{}, fmt.Errorf("%w (%s): %v", ErrCorrupt, path, err)
	}
	return &s, nil
}

// Save writes the state atomically.
func Save(a *account.Account, s *State) error {
	if err := os.MkdirAll(a.StateDir(), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(file(a), append(raw, '\n'), 0o600)
}

// ModTime is the state file's modification time (zero if missing).
func ModTime(a *account.Account) time.Time {
	fi, err := os.Stat(file(a))
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// Lock is an exclusive advisory lock on a file.
type Lock struct{ f *os.File }

// LockFile takes an exclusive flock on path. With wait=false it fails fast
// when the lock is held.
func LockFile(path string, wait bool) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := unix.LOCK_EX
	if !wait {
		how |= unix.LOCK_NB
	}
	for {
		err := unix.Flock(int(f.Fd()), how)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		break
	}
	return &Lock{f: f}, nil
}

// LockAccount serialises state changes for one account.
func LockAccount(a *account.Account) (*Lock, error) {
	return LockFile(filepath.Join(a.StateDir(), "lock"), true)
}

// Unlock releases the lock.
func (l *Lock) Unlock() {
	if l != nil && l.f != nil {
		_ = unix.Flock(int(l.f.Fd()), unix.LOCK_UN)
		l.f.Close()
		l.f = nil
	}
}
