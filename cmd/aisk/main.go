// Command aisk keeps AI subscription usage windows rolling.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/nizarcan/aisk/internal/config"
	"github.com/nizarcan/aisk/internal/provider"

	_ "github.com/nizarcan/aisk/internal/provider/antigravity"
	_ "github.com/nizarcan/aisk/internal/provider/claude"
	_ "github.com/nizarcan/aisk/internal/provider/codex"
	_ "github.com/nizarcan/aisk/internal/provider/opencodego"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `aisk - AI subscription keepalive

Starts each subscription's next usage window as soon as the previous one ends,
by sending a one-word prompt through the provider's own CLI.

Usage:
  aisk login -p <provider> -n <name> [--adopt] [--config-dir DIR] [--model M] [-- CLI login args]
  aisk accounts
  aisk status [account...]
  aisk ping <account> [--force]
  aisk pause <account> | aisk resume <account>
  aisk remove <account> [--purge]
  aisk rename <account> <new-name>
  aisk doctor [account...]
  aisk run [--http [-p PORT] [--host ADDR] [--live-usage]]
  aisk version

aisk run only keeps windows alive. --http also serves /livez, /healthz,
/status and /metrics (default 127.0.0.1:9878); --live-usage adds /usage,
which reads every account's usage live on each request.

Accounts are named provider:name (e.g. claude:work). Providers: %s.
Global flag: --config FILE (default %s).
`

type app struct {
	cfg    *config.Config
	stdout io.Writer
	stderr io.Writer
	stdin  io.Reader
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		var ue usageError
		if errors.As(err, &ue) {
			fmt.Fprintf(os.Stderr, "aisk: %v\n\n", err)
			printUsage(os.Stderr)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "aisk: %v\n", err)
		os.Exit(1)
	}
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

func printUsage(w io.Writer) {
	fmt.Fprintf(w, usage, strings.Join(provider.IDs(), ", "), configPathHint())
}

func run(ctx context.Context, args []string) error {
	cfgPath := ""
	// --config may precede the subcommand.
	for len(args) >= 2 && (args[0] == "--config" || args[0] == "-config") {
		cfgPath, args = args[1], args[2:]
	}
	if len(args) == 0 {
		printUsage(os.Stdout)
		return nil
	}
	cmd, rest := args[0], args[1:]
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		printUsage(os.Stdout)
		return nil
	}
	if cmd == "version" || cmd == "--version" {
		fmt.Println("aisk", version)
		return nil
	}

	// Subcommands accept --config too; pull it out before their own flags.
	rest, cfgPath = extractConfig(rest, cfgPath)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	for id, path := range cfg.CLI {
		provider.CLIOverrides[id] = path
	}
	provider.UserAgent = "aisk/" + version
	a := &app{cfg: cfg, stdout: os.Stdout, stderr: os.Stderr, stdin: os.Stdin}

	switch cmd {
	case "login":
		return a.login(ctx, rest)
	case "accounts", "list", "ls":
		return a.accounts(rest)
	case "status":
		return a.status(ctx, rest)
	case "ping":
		return a.ping(ctx, rest)
	case "pause":
		return a.pause(rest, true)
	case "resume":
		return a.pause(rest, false)
	case "remove", "rm":
		return a.remove(rest)
	case "rename", "mv":
		return a.rename(rest)
	case "doctor":
		return a.doctor(ctx, rest)
	case "run", "daemon":
		return a.daemon(ctx, rest)
	default:
		return usagef("unknown command %q", cmd)
	}
}

func extractConfig(args []string, cur string) ([]string, string) {
	var out []string
	for i := 0; i < len(args); i++ {
		switch {
		case (args[i] == "--config" || args[i] == "-config") && i+1 < len(args):
			cur = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--config="):
			cur = strings.TrimPrefix(args[i], "--config=")
		default:
			out = append(out, args[i])
		}
	}
	return out, cur
}

// parse parses flags interspersed with positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usagef("%s: %v", fs.Name(), err)
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func newLogger(cfg *config.Config, w io.Writer, forceText bool) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.Log.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if forceText || strings.EqualFold(cfg.Log.Format, "text") {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}
