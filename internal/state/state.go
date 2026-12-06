// Package state persists per-account runtime state and serialises access
// between the daemon and manual commands.
package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/window"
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
	Reason    string    `json:"reason,omitempty"`
}

func file(a *account.Account) string { return filepath.Join(a.StateDir(), "state.json") }

// PausedFile exists while the account is paused.
func PausedFile(a *account.Account) string { return filepath.Join(a.StateDir(), "paused") }

// Paused reports whether the account is paused.
func Paused(a *account.Account) bool {
	_, err := os.Stat(PausedFile(a))
	return err == nil
}

// Load reads the account state; a missing file is an empty state.
func Load(a *account.Account) (*State, error) {
	raw, err := os.ReadFile(file(a))
	if errors.Is(err, os.ErrNotExist) {
		return &State{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil {
		// A corrupt state file must not wedge the account; start over.
		return &State{}, nil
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
	return account.WriteFileAtomic(file(a), append(raw, '\n'), 0o600)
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
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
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
		syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
		l.f.Close()
	}
}
