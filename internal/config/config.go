// Package config loads the optional global configuration file.
package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/nizarcan/aisk/internal/paths"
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

// Config is config.toml.
type Config struct {
	Engine struct {
		MaxPingsPerWindow int `toml:"max_pings_per_window"`
	} `toml:"engine"`
	Metrics struct {
		// Listen is the /metrics address ("127.0.0.1:9877"); empty disables.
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

// Load reads path (or the default location); a missing file is defaults.
func Load(path string) (*Config, error) {
	c := &Config{}
	c.Engine.MaxPingsPerWindow = 3
	c.Metrics.Interval.Duration = 30 * time.Second
	if path == "" {
		path = paths.ConfigFile()
	}
	md, err := toml.DecodeFile(path, c)
	if errors.Is(err, os.ErrNotExist) {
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
	if c.Metrics.Interval.Duration < 5*time.Second {
		c.Metrics.Interval.Duration = 5 * time.Second
	}
	c.Metrics.Textfile = paths.Expand(c.Metrics.Textfile)
	return c, nil
}
