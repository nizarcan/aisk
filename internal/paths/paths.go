// Package paths resolves aisk's XDG directories.
//
// AISK_HOME, when set, roots everything under one directory (config.toml,
// data/, state/); tests and side-by-side installs use it. Otherwise the XDG
// base directories apply with their usual fallbacks.
package paths

import (
	"os"
	"path/filepath"
	"strings"
)

// Home returns the user's home directory, or "/" if it cannot be resolved.
func Home() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return "/"
}

// Expand replaces a leading "~" with the home directory.
func Expand(p string) string {
	if p == "~" {
		return Home()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(Home(), p[2:])
	}
	return p
}

func xdg(env, fallback string) string {
	if v := os.Getenv(env); v != "" && filepath.IsAbs(v) {
		return v
	}
	return filepath.Join(Home(), fallback)
}

func root(sub string) (string, bool) {
	if r := os.Getenv("AISK_HOME"); r != "" {
		return filepath.Join(Expand(r), sub), true
	}
	return "", false
}

// ConfigFile is the optional global configuration file.
func ConfigFile() string {
	if r, ok := root("config.toml"); ok {
		return r
	}
	return filepath.Join(xdg("XDG_CONFIG_HOME", ".config"), "aisk", "config.toml")
}

// DataDir holds account registrations, managed CLI homes, and secrets.
func DataDir() string {
	if r, ok := root("data"); ok {
		return r
	}
	return filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), "aisk")
}

// StateDir holds per-account runtime state.
func StateDir() string {
	if r, ok := root("state"); ok {
		return r
	}
	return filepath.Join(xdg("XDG_STATE_HOME", ".local/state"), "aisk")
}

// AccountsDir is the account registry root.
func AccountsDir() string { return filepath.Join(DataDir(), "accounts") }
