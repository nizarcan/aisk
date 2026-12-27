// Package config loads the optional global configuration file.
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/alert"
	"github.com/nizarcan/aisk/internal/paths"
	"github.com/nizarcan/aisk/internal/window"
)

// Duration is a time.Duration written as a string ("90s", "5m").
type Duration struct{ time.Duration }

// UnmarshalText parses a Go duration string.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// HTTP configures the optional status server of `aisk run`. It is off unless
// Enabled is set or `aisk run --http` is used; flags override these values.
type HTTP struct {
	Enabled bool   `toml:"enabled"`
	Host    string `toml:"host"`
	Port    int    `toml:"port"`
	// LiveUsage enables /usage, which reads the usage endpoints per request.
	LiveUsage bool `toml:"live_usage"`
	// MinInterval: a live read younger than this is served again instead of
	// querying the provider (0 = query on every request).
	MinInterval Duration `toml:"min_interval"`
	// ProbeTimeout bounds one live read of one account.
	ProbeTimeout Duration `toml:"probe_timeout"`
	// AuthToken, when set, requires `Authorization: Bearer <token>` on all
	// endpoints except /livez.
	AuthToken string `toml:"auth_token"`
	// AuthTokenFile reads AuthToken from a file (0600 recommended).
	AuthTokenFile string `toml:"auth_token_file"`
}

// Alerts configures usage alerts. An account listed in Accounts is opted in;
// without any, nothing is read or sent.
type Alerts struct {
	// WebhookURL is read from WebhookURLFile (0600 recommended).
	WebhookURL     string `toml:"-"`
	WebhookURLFile string `toml:"webhook_url_file"`
	// Interval is how often each opted-in account's usage is checked.
	Interval Duration `toml:"interval"`
	// Accounts is keyed by account ID ("claude:work").
	Accounts map[string]alert.Rules `toml:"accounts"`
}

// Default HTTP settings.
const (
	DefaultHTTPHost = "127.0.0.1"
	DefaultHTTPPort = 9878
)

// Config is config.toml.
type Config struct {
	Engine struct {
		MaxPingsPerWindow int `toml:"max_pings_per_window"`
		// Jitter adds up to [0, Jitter) past window boundaries so aligned
		// accounts do not stampede providers simultaneously ("0s" disables).
		Jitter Duration `toml:"jitter"`
		// ActiveHours restricts when keepalive pings may fire (empty = always).
		ActiveHours window.ActiveHours `toml:"active_hours"`
	} `toml:"engine"`
	HTTP    HTTP   `toml:"http"`
	Alerts  Alerts `toml:"alerts"`
	Metrics struct {
		// Listen is deprecated: the old way to enable the HTTP server at an
		// address. Use [http] or `aisk run --http`.
		Listen string `toml:"listen"`
		// Textfile is a node_exporter textfile path; empty disables.
		Textfile string `toml:"textfile"`
		// Interval is how often the textfile is rewritten.
		Interval Duration `toml:"interval"`
	} `toml:"metrics"`
	// CLI overrides provider CLI paths, keyed by provider ID.
	CLI map[string]string `toml:"cli"`
	Log struct {
		// Format is "json" (default for the daemon) or "text".
		Format string `toml:"format"`
		Level  string `toml:"level"`
	} `toml:"log"`
}

// Load reads path (or the default location when path is ""). A missing default
// file returns defaults; an explicitly supplied missing path returns an error.
func Load(path string) (*Config, error) {
	c := &Config{}
	c.Engine.MaxPingsPerWindow = 3
	c.Engine.Jitter.Duration = 15 * time.Second
	c.Metrics.Interval.Duration = 30 * time.Second
	c.HTTP.Host, c.HTTP.Port = DefaultHTTPHost, DefaultHTTPPort
	c.HTTP.MinInterval.Duration = 10 * time.Second
	c.HTTP.ProbeTimeout.Duration = 10 * time.Second
	c.Alerts.Interval.Duration = time.Minute

	explicit := path != ""
	if !explicit {
		path = paths.ConfigFile()
	}
	md, err := toml.DecodeFile(path, c)
	if errors.Is(err, os.ErrNotExist) && !explicit {
		return c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		return nil, fmt.Errorf("%s: unknown keys: %v", path, und)
	}
	if c.Engine.MaxPingsPerWindow <= 0 {
		return nil, fmt.Errorf("%s: engine.max_pings_per_window must be positive", path)
	}
	if c.Engine.Jitter.Duration < 0 || c.Engine.Jitter.Duration > 5*time.Minute {
		return nil, fmt.Errorf("%s: engine.jitter must be between 0s and 5m", path)
	}
	if err := c.Engine.ActiveHours.Validate(); err != nil {
		return nil, fmt.Errorf("%s: engine.%w", path, err)
	}
	if c.Metrics.Interval.Duration < 5*time.Second {
		return nil, fmt.Errorf("%s: metrics.interval must be at least 5s", path)
	}
	if c.Metrics.Listen != "" {
		if _, _, err := net.SplitHostPort(c.Metrics.Listen); err != nil {
			return nil, fmt.Errorf("%s: metrics.listen %q: %w", path, c.Metrics.Listen, err)
		}
	}
	if c.HTTP.Port <= 0 || c.HTTP.Port > 65535 {
		return nil, fmt.Errorf("%s: http.port must be 1-65535", path)
	}
	if c.HTTP.MinInterval.Duration < 0 || c.HTTP.ProbeTimeout.Duration <= 0 {
		return nil, fmt.Errorf("%s: http.min_interval must be >= 0 and http.probe_timeout positive", path)
	}
	switch strings.ToLower(c.Log.Format) {
	case "", "json", "text":
	default:
		return nil, fmt.Errorf("%s: log.format must be \"json\" or \"text\" (got %q)", path, c.Log.Format)
	}
	switch strings.ToLower(c.Log.Level) {
	case "", "debug", "info", "warn", "warning", "error":
	default:
		return nil, fmt.Errorf("%s: log.level must be debug, info, warn, or error (got %q)", path, c.Log.Level)
	}
	if err := c.Alerts.load(); err != nil {
		return nil, fmt.Errorf("%s: alerts.%w", path, err)
	}
	c.Metrics.Textfile = paths.Expand(c.Metrics.Textfile)
	for k, v := range c.CLI {
		c.CLI[k] = paths.Expand(v)
	}
	if c.HTTP.AuthTokenFile != "" {
		if c.HTTP.AuthToken != "" {
			return nil, fmt.Errorf("%s: set only one of http.auth_token or http.auth_token_file", path)
		}
		raw, err := os.ReadFile(paths.Expand(c.HTTP.AuthTokenFile))
		if err != nil {
			return nil, fmt.Errorf("%s: http.auth_token_file: %w", path, err)
		}
		c.HTTP.AuthToken = strings.TrimSpace(string(raw))
		if c.HTTP.AuthToken == "" {
			return nil, fmt.Errorf("%s: http.auth_token_file is empty", path)
		}
	}
	return c, nil
}

// load validates the section, fills in defaults and reads the webhook URL.
func (al *Alerts) load() error {
	if al.Interval.Duration < 30*time.Second {
		return errors.New("interval must be at least 30s")
	}
	if len(al.Accounts) == 0 {
		return nil
	}
	for id, rules := range al.Accounts {
		if _, _, err := account.ParseID(id); err != nil {
			return fmt.Errorf("accounts: %w", err)
		}
		for i := range rules {
			if rules[i].Thresholds == nil {
				rules[i].Thresholds = alert.DefaultThresholds
			}
			if err := rules[i].Validate(); err != nil {
				return fmt.Errorf("accounts.%q: %w", id, err)
			}
		}
	}
	if al.WebhookURLFile == "" {
		return errors.New("webhook_url_file is required to alert on accounts")
	}
	raw, err := os.ReadFile(paths.Expand(al.WebhookURLFile))
	if err != nil {
		return fmt.Errorf("webhook_url_file: %w", err)
	}
	al.WebhookURL = strings.TrimSpace(string(raw))
	if err := alert.ValidateWebhookURL(al.WebhookURL); err != nil {
		return fmt.Errorf("webhook_url_file: %w", err)
	}
	return nil
}
