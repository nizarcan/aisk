package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
)

func TestExtractConfigStopsAtDoubleDash(t *testing.T) {
	t.Parallel()
	out, cfg, err := extractConfig([]string{"-p", "codex", "--config=/a.toml", "--", "--config", "/cli.toml"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg != "/a.toml" {
		t.Fatalf("cfg = %q, want /a.toml", cfg)
	}
	want := "-p codex -- --config /cli.toml"
	if got := strings.Join(out, " "); got != want {
		t.Fatalf("out = %q, want %q", got, want)
	}

	if _, _, err := extractConfig([]string{"--config"}, ""); err == nil {
		t.Fatal("expected error for dangling --config")
	}
}

func TestConfigFlagBeforeSubcommandWithEquals(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AISK_HOME", dir)
	cfgFile := filepath.Join(dir, "custom.toml")
	if err := os.WriteFile(cfgFile, []byte("[engine]\nmax_pings_per_window = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := run(context.Background(), []string{"--config=" + cfgFile, "accounts", "--json"}, &out, &errOut, strings.NewReader("")); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("unexpected output: %q", out.String())
	}

	// Explicit nonexistent config must fail.
	if err := run(context.Background(), []string{"--config=" + filepath.Join(dir, "missing.toml"), "accounts"}, &out, &errOut, strings.NewReader("")); err == nil {
		t.Fatal("expected error for missing explicit config file")
	}
}

func TestSubcommandHelpExitsZero(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	for _, sub := range []string{"login", "accounts", "status", "ping", "remove", "doctor", "run"} {
		t.Run(sub, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if err := run(context.Background(), []string{sub, "--help"}, &out, &errOut, strings.NewReader("")); err != nil {
				t.Fatalf("%s --help returned %v", sub, err)
			}
			if !strings.Contains(out.String(), "Usage: aisk "+sub) {
				t.Fatalf("%s --help output missing usage: %q", sub, out.String())
			}
		})
	}
}

func TestAccountsStatusPauseResumeDryRunRemoveJSON(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "codex", Name: "work", CreatedAt: time.Now().UTC()}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}

	execCmd := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		err := run(context.Background(), args, &out, &errOut, strings.NewReader(""))
		return out.String(), err
	}

	// accounts --json
	raw, err := execCmd("accounts", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []accountRowJSON
	if err := json.Unmarshal([]byte(raw), &rows); err != nil || len(rows) != 1 || rows[0].ID != "codex:work" {
		t.Fatalf("accounts --json: %v %s", err, raw)
	}

	// pause
	if _, err := execCmd("pause", "codex:work"); err != nil {
		t.Fatal(err)
	}

	// ping --dry-run while paused
	dryOut, err := execCmd("ping", "codex:work", "--dry-run")
	if err != nil || !strings.Contains(dryOut, "would skip (paused") {
		t.Fatalf("dry-run paused: err=%v out=%q", err, dryOut)
	}

	// status --no-probe --json
	raw, err = execCmd("status", "--no-probe", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var statuses []statusEntryJSON
	if err := json.Unmarshal([]byte(raw), &statuses); err != nil || len(statuses) != 1 || !statuses[0].Paused {
		t.Fatalf("status --json: %v %s", err, raw)
	}

	// resume
	if _, err := execCmd("resume", "codex:work"); err != nil {
		t.Fatal(err)
	}

	// remove --purge
	if _, err := execCmd("remove", "--purge", "codex:work"); err != nil {
		t.Fatal(err)
	}
	raw, err = execCmd("accounts", "--json")
	if err != nil || strings.TrimSpace(raw) != "[]" {
		t.Fatalf("after remove: err=%v out=%q", err, raw)
	}
}

func TestCompletion(t *testing.T) {
	t.Parallel()
	for _, sh := range []string{"bash", "zsh", "fish"} {
		var out, errOut bytes.Buffer
		if err := run(context.Background(), []string{"completion", sh}, &out, &errOut, strings.NewReader("")); err != nil {
			t.Fatalf("completion %s: %v", sh, err)
		}
		if !strings.Contains(out.String(), "aisk") || !strings.Contains(out.String(), "claude") {
			t.Fatalf("completion %s missing expected content", sh)
		}
	}
	var out, errOut bytes.Buffer
	if err := run(context.Background(), []string{"completion", "tcsh"}, &out, &errOut, strings.NewReader("")); err == nil {
		t.Fatal("expected error for unsupported shell")
	}
}
