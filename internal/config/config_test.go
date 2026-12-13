package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadDefaultsWhenDefaultFileMissing(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine.MaxPingsPerWindow != 3 || cfg.Engine.Jitter.Duration != 15*time.Second ||
		cfg.HTTP.Port != DefaultHTTPPort || cfg.HTTP.Host != DefaultHTTPHost {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadExplicitMissingPathFails(t *testing.T) {
	t.Parallel()
	_, err := Load(filepath.Join(t.TempDir(), "does-not-exist.toml"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for explicit missing path, got %v", err)
	}
}

func TestLoadValidFullConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokFile, []byte("my-secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(dir, "config.toml")
	raw := `
[engine]
max_pings_per_window = 5
jitter = "30s"

[engine.active_hours]
from = "07:00"
to = "22:00"
timezone = "UTC"
days = ["mon", "tue", "wed", "thu", "fri"]

[http]
enabled = true
host = "0.0.0.0"
port = 9999
live_usage = true
min_interval = "5s"
probe_timeout = "15s"
auth_token_file = "` + tokFile + `"

[metrics]
interval = "15s"

[log]
format = "text"
level = "debug"
`
	if err := os.WriteFile(cfgFile, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine.MaxPingsPerWindow != 5 || cfg.Engine.Jitter.Duration != 30*time.Second ||
		cfg.HTTP.AuthToken != "my-secret-token" || !cfg.Engine.ActiveHours.Enabled() {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"unknown key":        `[engine]\nbogus = 1`,
		"bad max pings":      "[engine]\nmax_pings_per_window = 0\n",
		"negative jitter":    "[engine]\njitter = \"-1s\"\n",
		"bad active hours":   "[engine.active_hours]\nfrom = \"09:00\"\n",
		"interval too small": "[metrics]\ninterval = \"1s\"\n",
		"bad listen":         "[metrics]\nlisten = \"not-host-port\"\n",
		"bad port":           "[http]\nport = 70000\n",
		"bad log format":     "[log]\nformat = \"yaml\"\n",
		"bad log level":      "[log]\nlevel = \"verbose\"\n",
		"both auth fields":   "[http]\nauth_token = \"a\"\nauth_token_file = \"/tmp/b\"\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(f); err == nil {
				t.Fatalf("expected error for %s", name)
			}
		})
	}
}
