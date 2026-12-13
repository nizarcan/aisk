package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
)

func TestSaveLoadAndModTime(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "claude", Name: "work"}

	// Missing state returns empty state, zero ModTime.
	st, err := Load(a)
	if err != nil {
		t.Fatal(err)
	}
	if !st.LastCheck.IsZero() || !ModTime(a).IsZero() {
		t.Fatalf("expected empty state and zero modtime, got %+v %v", st, ModTime(a))
	}

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	used := 42.5
	want := &State{
		LastCheck:         now,
		ProbeKnown:        true,
		ProbeOK:           true,
		WindowResetsAt:    now.Add(5 * time.Hour),
		WindowUsedPercent: &used,
		WindowConfirmed:   true,
		Reason:            "active",
	}
	if err := Save(a, want); err != nil {
		t.Fatal(err)
	}
	if ModTime(a).IsZero() {
		t.Fatal("expected non-zero ModTime after Save")
	}

	got, err := Load(a)
	if err != nil {
		t.Fatal(err)
	}
	if !got.LastCheck.Equal(now) || !got.WindowConfirmed || got.WindowUsedPercent == nil || *got.WindowUsedPercent != 42.5 {
		t.Fatalf("reloaded mismatch: %+v", got)
	}
}

func TestLoadCorruptStateBacksUpAndRecovers(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "claude", Name: "broken"}
	if err := os.MkdirAll(a.StateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.StateDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := Load(a)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt, got %v", err)
	}
	if st == nil || !st.LastCheck.IsZero() {
		t.Fatalf("expected empty usable state, got %+v", st)
	}
	if _, serr := os.Stat(path + ".corrupt"); serr != nil {
		t.Fatalf("corrupt state was not backed up: %v", serr)
	}
}

func TestLockFileContentionAndUnlockIdempotent(t *testing.T) {
	t.Parallel()
	lockPath := filepath.Join(t.TempDir(), "sub", "daemon.lock")

	l1, err := LockFile(lockPath, false)
	if err != nil {
		t.Fatal(err)
	}
	// Non-blocking lock must fail while held.
	if _, err := LockFile(lockPath, false); err == nil {
		t.Fatal("expected second non-blocking lock to fail")
	}

	// Blocking lock succeeds once l1 unlocks.
	done := make(chan error, 1)
	go func() {
		l2, err := LockFile(lockPath, true)
		if err == nil {
			l2.Unlock()
		}
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	l1.Unlock()
	l1.Unlock() // idempotent

	if err := <-done; err != nil {
		t.Fatalf("blocking lock failed: %v", err)
	}
}

func TestPaused(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "codex", Name: "p"}
	if Paused(a) {
		t.Fatal("should not be paused initially")
	}
	if err := os.MkdirAll(a.StateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(PausedFile(a), []byte("now\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !Paused(a) {
		t.Fatal("expected paused")
	}
}
