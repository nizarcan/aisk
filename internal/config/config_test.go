package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/alert"
)

func TestLoadDefaultsWhenDefaultFileMissing(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine.MaxPingsPerWindow != 3 || cfg.Engine.Jitter.Duration != 15*time.Second ||
		cfg.HTTP.Port != DefaultHTTPPort || cfg.HTTP.Host != DefaultHTTPHost ||
		cfg.Alerts.Interval.Duration != time.Minute {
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

func TestLoadAlertsParse(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hook := filepath.Join(dir, "webhook")
	if err := os.WriteFile(hook, []byte("\n  https://mm.example.com/hooks/abc  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(dir, "config.toml")
	raw := `
[alerts]
webhook_url_file = "` + hook + `"
interval = "2m"

[[alerts.accounts."opencode-go:personal"]]
windows = ["weekly", "five_hour"]
thresholds = [80, 95]
mention = ["alice", "bob"]

[[alerts.accounts."opencode-go:personal"]]
windows = ["five_hour"]
thresholds = [50]
mention = ["bob"]

[[alerts.accounts."fake:omitted"]]
windows = ["weekly"]

[[alerts.accounts."fake:empty"]]
windows = ["weekly"]
thresholds = []
`
	if err := os.WriteFile(cfgFile, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	al := cfg.Alerts
	if al.Interval.Duration != 2*time.Minute {
		t.Fatalf("interval=%v", al.Interval.Duration)
	}
	if al.WebhookURLFile != hook || al.WebhookURL != "https://mm.example.com/hooks/abc" {
		t.Fatalf("webhook file=%q url=%q", al.WebhookURLFile, al.WebhookURL)
	}
	want := map[string]alert.Rules{
		"opencode-go:personal": {
			{Windows: []string{"weekly", "five_hour"}, Thresholds: []int{80, 95}, Mention: []string{"alice", "bob"}},
			{Windows: []string{"five_hour"}, Thresholds: []int{50}, Mention: []string{"bob"}},
		},
		"fake:omitted": {{Windows: []string{"weekly"}, Thresholds: alert.DefaultThresholds}},
		"fake:empty":   {{Windows: []string{"weekly"}, Thresholds: []int{}}},
	}
	if !reflect.DeepEqual(al.Accounts, want) {
		t.Fatalf("accounts=%+v, want %+v", al.Accounts, want)
	}
}

func TestLoadAlertsDefaults(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hook := filepath.Join(dir, "webhook")
	if err := os.WriteFile(hook, []byte("https://mm.example.com/hooks/abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(dir, "config.toml")
	raw := `
[alerts]
webhook_url_file = "` + hook + `"

[[alerts.accounts."fake:a"]]
windows = ["weekly"]
`
	if err := os.WriteFile(cfgFile, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Alerts.Interval.Duration != time.Minute {
		t.Fatalf("default interval=%v", cfg.Alerts.Interval.Duration)
	}
	rules := cfg.Alerts.Accounts["fake:a"]
	if len(rules) != 1 || !slices.Equal(rules[0].Thresholds, alert.DefaultThresholds) {
		t.Fatalf("rules=%+v", rules)
	}
}

func TestLoadAlertsWithoutAccountsNeedsNoWebhook(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing-webhook")
	cases := map[string]string{
		"no webhook field":     "[alerts]\ninterval = \"45s\"\n",
		"missing webhook file": "[alerts]\nwebhook_url_file = \"" + missing + "\"\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			cfgFile := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(cfgFile, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(cfgFile)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if len(cfg.Alerts.Accounts) != 0 || cfg.Alerts.WebhookURL != "" {
				t.Fatalf("alerts=%+v", cfg.Alerts)
			}
		})
	}
}

func TestLoadAlertsErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hook := filepath.Join(dir, "webhook")
	if err := os.WriteFile(hook, []byte("https://mm.example.com/hooks/abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badHook := filepath.Join(dir, "bad-webhook")
	if err := os.WriteFile(badHook, []byte("not a url secret-content-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	hookDir := filepath.Join(dir, "hook-dir")
	if err := os.Mkdir(hookDir, 0o700); err != nil {
		t.Fatal(err)
	}
	replacer := strings.NewReplacer("@HOOK@", hook, "@BAD@", badHook, "@MISSING@", missing, "@DIR@", hookDir)
	cases := []struct {
		name      string
		body      string
		wantErr   string
		forbidden string
	}{
		{
			name: "bad account id",
			body: `[alerts]
webhook_url_file = "@HOOK@"

[[alerts.accounts."NoColon"]]
windows = ["weekly"]
`,
			wantErr: "invalid account id",
		},
		{
			name: "no windows",
			body: `[alerts]
webhook_url_file = "@HOOK@"

[[alerts.accounts."fake:a"]]
thresholds = [80]
`,
			wantErr: "windows",
		},
		{
			name: "bad threshold",
			body: `[alerts]
webhook_url_file = "@HOOK@"

[[alerts.accounts."fake:a"]]
windows = ["weekly"]
thresholds = [100]
`,
			wantErr: "thresholds",
		},
		{
			name: "bad mention",
			body: `[alerts]
webhook_url_file = "@HOOK@"

[[alerts.accounts."fake:a"]]
windows = ["weekly"]
mention = ["@alice"]
`,
			wantErr: "mention",
		},
		{
			name: "bad second rule",
			body: `[alerts]
webhook_url_file = "@HOOK@"

[[alerts.accounts."fake:a"]]
windows = ["weekly"]

[[alerts.accounts."fake:a"]]
windows = ["weekly"]
thresholds = [0]
`,
			wantErr: "thresholds",
		},
		{
			name: "missing webhook_url_file",
			body: `[alerts]

[[alerts.accounts."fake:a"]]
windows = ["weekly"]
`,
			wantErr: "webhook_url_file",
		},
		{
			name: "unreadable webhook file",
			body: `[alerts]
webhook_url_file = "@DIR@"

[[alerts.accounts."fake:a"]]
windows = ["weekly"]
`,
			wantErr: "webhook_url_file",
		},
		{
			name: "non-url webhook content",
			body: `[alerts]
webhook_url_file = "@BAD@"

[[alerts.accounts."fake:a"]]
windows = ["weekly"]
`,
			wantErr:   "not an http(s) URL",
			forbidden: "secret-content-123",
		},
		{
			name: "interval below 30s",
			body: `[alerts]
interval = "29s"
`,
			wantErr: "interval",
		},
		{
			name: "unknown key in account",
			body: `[alerts]
webhook_url_file = "@HOOK@"

[[alerts.accounts."fake:a"]]
windows = ["weekly"]
bogus = true
`,
			wantErr: "unknown keys",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgFile := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(cfgFile, []byte(replacer.Replace(tc.body)), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(cfgFile)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q missing %q", err, tc.wantErr)
			}
			if tc.forbidden != "" && strings.Contains(err.Error(), tc.forbidden) {
				t.Fatalf("error leaks webhook content: %q", err)
			}
		})
	}
}
