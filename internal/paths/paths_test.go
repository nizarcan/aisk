package paths

import (
	"path/filepath"
	"testing"
)

func TestExpand(t *testing.T) {
	home := Home()
	if got := Expand("~"); got != home {
		t.Fatalf("Expand(~) = %q, want %q", got, home)
	}
	if got := Expand("~/foo/bar"); got != filepath.Join(home, "foo/bar") {
		t.Fatalf("Expand(~/foo/bar) = %q", got)
	}
	if got := Expand("/abs/path"); got != "/abs/path" {
		t.Fatalf("Expand(/abs/path) = %q", got)
	}
	if got := Expand(""); got != "" {
		t.Fatalf("Expand('') = %q", got)
	}
}

func TestResolveAISKHome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AISK_HOME", root)
	l := Resolve()
	if l.ConfigFile != filepath.Join(root, "config.toml") {
		t.Fatalf("ConfigFile = %q", l.ConfigFile)
	}
	if l.DataDir != filepath.Join(root, "data") {
		t.Fatalf("DataDir = %q", l.DataDir)
	}
	if l.StateDir != filepath.Join(root, "state") {
		t.Fatalf("StateDir = %q", l.StateDir)
	}
	if l.AccountsDir() != filepath.Join(root, "data", "accounts") {
		t.Fatalf("AccountsDir = %q", l.AccountsDir())
	}
}

func TestResolveXDGAndRelativeIgnored(t *testing.T) {
	t.Setenv("AISK_HOME", "")
	cfg := filepath.Join(t.TempDir(), "cfg")
	data := filepath.Join(t.TempDir(), "data")
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_DATA_HOME", data)
	// Per XDG spec, relative paths must be ignored in favor of default.
	t.Setenv("XDG_STATE_HOME", "relative/state")

	l := Resolve()
	if l.ConfigFile != filepath.Join(cfg, "aisk", "config.toml") {
		t.Fatalf("ConfigFile = %q", l.ConfigFile)
	}
	if l.DataDir != filepath.Join(data, "aisk") {
		t.Fatalf("DataDir = %q", l.DataDir)
	}
	wantState := filepath.Join(Home(), ".local/state", "aisk")
	if l.StateDir != wantState {
		t.Fatalf("StateDir = %q, want %q", l.StateDir, wantState)
	}
}
