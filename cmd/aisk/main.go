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
	"github.com/nizarcan/aisk/internal/paths"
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
  aisk accounts [--json]
  aisk status [--no-probe] [--json] [account...]
  aisk ping <account> [--force] [--dry-run]
  aisk pause <account> | aisk resume <account>
  aisk remove <account> [--purge]
  aisk rename <account> <new-name>
  aisk doctor [--json] [account...]
  aisk run [--http [-p PORT] [--host ADDR] [--live-usage]]
  aisk completion <bash|zsh|fish>
  aisk version

aisk run only keeps windows alive. --http also serves /livez, /healthz,
/status and /metrics (default 127.0.0.1:9878); --live-usage adds /usage,
which reads every account's usage live on each request.

Accounts are named provider:name (e.g. claude:work). Providers: %s.
Global flag: --config FILE (default %s).
Run "aisk <command> --help" for subcommand flags.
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
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Stdin); err != nil {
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

var errHelpShown = errors.New("help shown")

func printUsage(w io.Writer) {
	fmt.Fprintf(w, usage, strings.Join(provider.IDs(), ", "), paths.ConfigFile())
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, stdin io.Reader) error {
	cfgPath := ""
	// --config / -config / --config=... may precede the subcommand.
	for len(args) > 0 {
		switch {
		case args[0] == "--config" || args[0] == "-config":
			if len(args) < 2 {
				return usagef("%s needs a file path", args[0])
			}
			cfgPath, args = args[1], args[2:]
		case strings.HasPrefix(args[0], "--config="):
			cfgPath, args = strings.TrimPrefix(args[0], "--config="), args[1:]
		case strings.HasPrefix(args[0], "-config="):
			cfgPath, args = strings.TrimPrefix(args[0], "-config="), args[1:]
		default:
			goto doneGlobal
		}
	}
doneGlobal:
	if len(args) == 0 {
		printUsage(stdout)
		return nil
	}
	cmd, rest := args[0], args[1:]
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		printUsage(stdout)
		return nil
	}
	if cmd == "version" || cmd == "--version" {
		fmt.Fprintln(stdout, "aisk", version)
		return nil
	}
	if cmd == "completion" {
		return (&app{stdout: stdout, stderr: stderr, stdin: stdin}).completion(rest)
	}

	// Subcommands accept --config too (before any "--" passthrough separator).
	var err error
	rest, cfgPath, err = extractConfig(rest, cfgPath)
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	provider.SetCLIOverrides(cfg.CLI)
	provider.SetUserAgent("aisk/" + version)
	a := &app{cfg: cfg, stdout: stdout, stderr: stderr, stdin: stdin}

	switch cmd {
	case "login":
		err = a.login(ctx, rest)
	case "accounts", "list", "ls":
		err = a.accounts(rest)
	case "status":
		err = a.status(ctx, rest)
	case "ping":
		err = a.ping(ctx, rest)
	case "pause":
		err = a.pause(rest, true)
	case "resume":
		err = a.pause(rest, false)
	case "remove", "rm":
		err = a.remove(rest)
	case "rename", "mv":
		err = a.rename(rest)
	case "doctor":
		err = a.doctor(ctx, rest)
	case "run", "daemon":
		err = a.daemon(ctx, rest)
	default:
		return usagef("unknown command %q", cmd)
	}
	if errors.Is(err, errHelpShown) {
		return nil
	}
	return err
}

func extractConfig(args []string, cur string) ([]string, string, error) {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			out = append(out, args[i:]...)
			break
		}
		switch {
		case args[i] == "--config" || args[i] == "-config":
			if i+1 >= len(args) {
				return nil, "", usagef("%s needs a file path", args[i])
			}
			cur = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--config="):
			cur = strings.TrimPrefix(args[i], "--config=")
		case strings.HasPrefix(args[i], "-config="):
			cur = strings.TrimPrefix(args[i], "-config=")
		default:
			out = append(out, args[i])
		}
	}
	return out, cur, nil
}

// parse parses flags interspersed with positional arguments, stopping flag
// parsing at "--" and printing subcommand help cleanly on -h/--help.
func (a *app) parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for len(args) > 0 {
		if args[0] == "--" {
			pos = append(pos, args[1:]...)
			return pos, nil
		}
		// Find any "--" ahead so fs.Parse does not swallow it before we can
		// treat the remainder as positional arguments.
		var tail []string
		for i, arg := range args {
			if arg == "--" {
				tail = args[i+1:]
				args = args[:i]
				break
			}
		}
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				out := a.stdout
				if out == nil {
					out = os.Stdout
				}
				fmt.Fprintf(out, "Usage: aisk %s [flags]\n\nFlags:\n", fs.Name())
				fs.SetOutput(out)
				fs.PrintDefaults()
				return nil, errHelpShown
			}
			return nil, usagef("%s: %v", fs.Name(), err)
		}
		rem := fs.Args()
		if len(rem) == 0 {
			pos = append(pos, tail...)
			return pos, nil
		}
		pos = append(pos, rem[0])
		args = append(rem[1:], tail...)
	}
	return pos, nil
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
