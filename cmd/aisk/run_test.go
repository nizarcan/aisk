package main

import (
	"testing"

	"github.com/nizarcan/aisk/internal/config"
)

func TestParseRun(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	load := func(t *testing.T) *app {
		cfg, err := config.Load("")
		if err != nil {
			t.Fatal(err)
		}
		return &app{cfg: cfg}
	}
	for _, tc := range []struct {
		name   string
		args   []string
		tweak  func(*config.Config)
		on     bool
		addr   string
		live   bool
		legacy bool
	}{
		{name: "plain run is keepalive only", args: nil},
		{name: "http on default port", args: []string{"--http"}, on: true, addr: "127.0.0.1:9878"},
		{name: "custom port and live", args: []string{"--http", "-p", "9900", "--live-usage"}, on: true, addr: "127.0.0.1:9900", live: true},
		{name: "--port implies --http", args: []string{"--port", "9901"}, on: true, addr: "127.0.0.1:9901"},
		{name: "host", args: []string{"--http", "--host", "0.0.0.0"}, on: true, addr: "0.0.0.0:9878"},
		{name: "config enables", tweak: func(c *config.Config) { c.HTTP.Enabled, c.HTTP.Port = true, 9000 }, on: true, addr: "127.0.0.1:9000"},
		{name: "--http=false beats config", args: []string{"--http=false"}, tweak: func(c *config.Config) { c.HTTP.Enabled = true }},
		{name: "live_usage alone does not enable", tweak: func(c *config.Config) { c.HTTP.LiveUsage = true }},
		{name: "legacy metrics.listen", tweak: func(c *config.Config) { c.Metrics.Listen = "127.0.0.1:9877" }, on: true, addr: "127.0.0.1:9877", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := load(t)
			if tc.tweak != nil {
				tc.tweak(a.cfg)
			}
			hs, on, err := a.parseRun(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if on != tc.on || (on && (hs.addr != tc.addr || hs.live != tc.live || hs.legacy != tc.legacy)) {
				t.Fatalf("got on=%v %+v", on, hs)
			}
		})
	}
	if _, _, err := load(t).parseRun([]string{"--http", "-p", "70000"}); err == nil {
		t.Fatal("bad port accepted")
	}
	if _, _, err := load(t).parseRun([]string{"extra"}); err == nil {
		t.Fatal("positional argument accepted")
	}
}
