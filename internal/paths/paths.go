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

// Layout holds a resolved set of aisk directories.
type Layout struct {
	ConfigFile string
	DataDir    string
	StateDir   string
}

// AccountsDir is the account registry root within l.
func (l Layout) AccountsDir() string { return filepath.Join(l.DataDir, "accounts") }

// FromHome builds a self-contained Layout rooted under root.
func FromHome(root string) Layout {
	r := Expand(root)
	return Layout{
		ConfigFile: filepath.Join(r, "config.toml"),
		DataDir:    filepath.Join(r, "data"),
		StateDir:   filepath.Join(r, "state"),
	}
}

// Resolve computes the current Layout from AISK_HOME or XDG environment
// variables.
func Resolve() Layout {
	if r := os.Getenv("AISK_HOME"); r != "" {
		return FromHome(r)
	}
	return Layout{
		ConfigFile: filepath.Join(xdg("XDG_CONFIG_HOME", ".config"), "aisk", "config.toml"),
		DataDir:    filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), "aisk"),
		StateDir:   filepath.Join(xdg("XDG_STATE_HOME", ".local/state"), "aisk"),
	}
}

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

// ConfigFile is the optional global configuration file.
func ConfigFile() string { return Resolve().ConfigFile }

// DataDir holds account registrations, managed CLI homes, and secrets.
func DataDir() string { return Resolve().DataDir }

// StateDir holds per-account runtime state.
func StateDir() string { return Resolve().StateDir }

// AccountsDir is the account registry root.
func AccountsDir() string { return Resolve().AccountsDir() }
