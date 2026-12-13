package account

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newAccount(t *testing.T, name string) *Account {
	t.Helper()
	a := &Account{Provider: "claude", Name: name, Model: "haiku", CreatedAt: time.Now().UTC()}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestMove(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := newAccount(t, "old")
	os.WriteFile(filepath.Join(a.HomeDir(), ".credentials.json"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(a.SecretsDir(), "usage-token"), []byte("tok\n"), 0o600)
	os.MkdirAll(a.StateDir(), 0o700)
	os.WriteFile(filepath.Join(a.StateDir(), "paused"), []byte("x"), 0o600)

	to, err := Move(a, "new")
	if err != nil {
		t.Fatal(err)
	}
	if to.ID() != "claude:new" || to.Model != "haiku" {
		t.Fatalf("moved %+v", to)
	}
	got, err := Get("claude:new")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "new" || !got.CreatedAt.Equal(a.CreatedAt) {
		t.Fatalf("loaded %+v", got)
	}
	for _, f := range []string{
		filepath.Join(got.HomeDir(), ".credentials.json"),
		filepath.Join(got.SecretsDir(), "usage-token"),
		filepath.Join(got.StateDir(), "paused"),
	} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("not moved: %v", err)
		}
	}
	if _, err := Get("claude:old"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old still registered: %v", err)
	}
	for _, d := range []string{a.Dir(), a.StateDir()} {
		if _, err := os.Stat(d); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind", d)
		}
	}
	if a.Registered() || !got.Registered() {
		t.Fatal("Registered wrong")
	}
	if all, _ := List(); len(all) != 1 {
		t.Fatalf("list %v", all)
	}
}

func TestMoveWithoutStateDir(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := newAccount(t, "old")
	if _, err := Move(a, "new"); err != nil {
		t.Fatal(err)
	}
	if _, err := Get("claude:new"); err != nil {
		t.Fatal(err)
	}
}

func TestMoveRefusesTakenOrInvalidNames(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := newAccount(t, "old")
	newAccount(t, "taken")
	// A removed-but-not-purged account leaves its directory (and login).
	left := newAccount(t, "leftover")
	if err := Remove(left, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"taken", "leftover"} {
		if _, err := Move(a, name); !errors.Is(err, ErrExists) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	for _, name := range []string{"old", "Bad Name", ""} {
		if _, err := Move(a, name); err == nil {
			t.Errorf("%q: expected an error", name)
		}
	}
	// Refusals leave the account registered.
	if _, err := Get("claude:old"); err != nil {
		t.Fatal(err)
	}
}

func TestMoveRollsBack(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := newAccount(t, "old")
	os.MkdirAll(a.StateDir(), 0o700)
	// Block the registry move: the provider directory is read-only.
	provDir := filepath.Dir(a.Dir())
	os.Chmod(provDir, 0o500)
	defer os.Chmod(provDir, 0o700)
	if _, err := Move(a, "new"); err == nil {
		t.Fatal("expected an error")
	}
	os.Chmod(provDir, 0o700)
	if _, err := Get("claude:old"); err != nil {
		t.Fatalf("not restored: %v", err)
	}
	if _, err := os.Stat(a.StateDir()); err != nil {
		t.Fatalf("state not restored: %v", err)
	}
}

func TestDirConcurrentSafe(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &Account{Provider: "claude", Name: "concurrent"}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = a.Dir()
			_ = a.HomeDir()
			_ = a.SecretsDir()
		}()
	}
	wg.Wait()
}

func TestListHandlesGlobCharsAndIsolatesCorrupt(t *testing.T) {
	// Include glob metacharacters in AISK_HOME.
	home := filepath.Join(t.TempDir(), "aisk[test]*?")
	t.Setenv("AISK_HOME", home)

	good := newAccount(t, "good")
	bad := newAccount(t, "bad")
	// Corrupt bad's account.json.
	if err := os.WriteFile(filepath.Join(bad.Dir(), "account.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A removed-without-purge directory should be silently skipped, not an error.
	removed := newAccount(t, "removed")
	if err := Remove(removed, false); err != nil {
		t.Fatal(err)
	}

	accts, loadErrs, err := ListPartial()
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	if len(accts) != 1 || accts[0].ID() != good.ID() {
		t.Fatalf("expected only %s, got %+v", good.ID(), accts)
	}
	if len(loadErrs) != 1 {
		t.Fatalf("expected 1 load error, got %+v", loadErrs)
	}

	// List returns both valid accounts and the joined error.
	all, err := List()
	if err == nil {
		t.Fatal("expected joined error from List")
	}
	if len(all) != 1 || all[0].ID() != good.ID() {
		t.Fatalf("expected valid account alongside error, got %+v", all)
	}
}
