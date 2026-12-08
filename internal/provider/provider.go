// Package provider defines the adapter interface each subscription provider
// implements, plus the shared helpers adapters use.
package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/paths"
	"github.com/nizarcan/aisk/internal/window"
)

var (
	// ErrAuthExpired: the access token is stale and only the provider CLI
	// can refresh it (a Refresher's RefreshToken, or a ping). Routine, not a
	// failure.
	ErrAuthExpired = errors.New("access token expired")
	// ErrNotLoggedIn: there is no usable login at all.
	ErrNotLoggedIn = errors.New("not logged in")
)

// PingResult is the outcome of one successful ping.
type PingResult struct {
	Reply string
	// Model is the model actually used, when the provider resolved an alias.
	Model    string
	CostUSD  *float64
	Duration time.Duration
}

// LoginOptions carry the terminal and optional pre-supplied secrets.
type LoginOptions struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// UsageToken, when set, is stored instead of prompting for it.
	UsageToken string
	// ExtraArgs are passed to the provider CLI's login command
	// (`aisk login ... -- --device-auth`).
	ExtraArgs []string
}

// LoginInfo describes how long an account's login lasts.
type LoginInfo struct {
	Plan string
	// LoginExpiresAt is when only a fresh login fixes the account (e.g. the
	// refresh token's end); zero when the provider publishes no expiry.
	LoginExpiresAt time.Time
	// TokenExpiresAt is the short-lived access token's end; the CLI renews
	// it automatically.
	TokenExpiresAt time.Time
	// SubscriptionUntil is the paid-through date, when the login carries it.
	SubscriptionUntil time.Time
	// Note explains a missing LoginExpiresAt.
	Note string
}

// LoginWarnBefore is how early an expiring login is flagged (status,
// doctor, health).
const LoginWarnBefore = 3 * 24 * time.Hour

// Check is one doctor result.
type Check struct {
	Name   string
	OK     bool
	Detail string
}

// Provider is one subscription provider adapter.
type Provider interface {
	// ID is the provider name used in account IDs ("claude").
	ID() string
	DisplayName() string
	DefaultModel() string
	// Params are the window-decision parameters for this provider.
	Params() window.Params
	// ConfirmAt is when, after a ping at pingAt, a re-probe can tell a
	// running window from a projection.
	ConfirmAt(pingAt time.Time) time.Time
	// AdoptHint describes what --adopt uses when no directory is given.
	AdoptHint() string

	// Login performs (managed) or verifies (adopted) the account's login.
	Login(ctx context.Context, a *account.Account, opts LoginOptions) error
	// Probe reads the account's usage windows.
	Probe(ctx context.Context, a *account.Account) (*window.Usage, error)
	// Ping sends the minimal request that starts a window.
	Ping(ctx context.Context, a *account.Account) (*PingResult, error)
	// Doctor checks the CLI, login, and usage endpoint without pinging.
	Doctor(ctx context.Context, a *account.Account) []Check
	// LoginInfo reads the login's lifetime from local files (no network).
	LoginInfo(a *account.Account) (*LoginInfo, error)
}

// LoginMover is implemented by providers that keep part of a managed
// login outside the account directory, keyed on that directory's path (the
// macOS Keychain). The directory itself is moved by aisk.
type LoginMover interface {
	// CopyLogin copies that part of from's login to to; copied is false
	// when there was nothing to copy.
	CopyLogin(from, to *account.Account) (copied bool, err error)
	// DropLogin deletes it (after a rename, or a purge).
	DropLogin(a *account.Account) error
}

var registry = map[string]Provider{}

// Register adds a provider; called from adapter init functions.
func Register(p Provider) { registry[p.ID()] = p }

// Get returns a registered provider.
func Get(id string) (Provider, error) {
	if p, ok := registry[id]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("unknown provider %q (known: %s)", id, strings.Join(IDs(), ", "))
}

// IDs lists registered providers.
func IDs() []string {
	var ids []string
	for id := range registry {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Model is the account's ping model, defaulting to the provider's.
func Model(p Provider, a *account.Account) string {
	if a.Model != "" {
		return a.Model
	}
	return p.DefaultModel()
}

// CLIOverrides maps provider ID to a configured CLI path (from config.toml).
var CLIOverrides = map[string]string{}

// searchPath is appended to PATH when looking for CLIs, because services
// often run with a minimal PATH.
func searchPath() []string {
	h := paths.Home()
	return []string{
		filepath.Join(h, ".local/bin"),
		filepath.Join(h, ".opencode/bin"),
		"/home/linuxbrew/.linuxbrew/bin",
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
	}
}

// FindCLI resolves a provider CLI: account override, config override, PATH,
// then well-known install locations.
func FindCLI(a *account.Account, providerID, name string) (string, error) {
	for _, c := range []string{a.CLI, CLIOverrides[providerID]} {
		if c != "" {
			c = paths.Expand(c)
			if _, err := os.Stat(c); err != nil {
				return "", fmt.Errorf("configured %s CLI %s: %w", name, c, err)
			}
			return c, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, d := range searchPath() {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s CLI not found in PATH or the usual install locations", name)
}

// Env builds a child environment: the current one, a PATH that includes the
// CLI's directory and the usual install locations, plus extra variables.
func Env(cli string, extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") {
			env = append(env, kv)
		}
	}
	parts := []string{filepath.Dir(cli)}
	if cur := os.Getenv("PATH"); cur != "" {
		parts = append(parts, cur)
	}
	parts = append(parts, searchPath()...)
	env = append(env, "PATH="+strings.Join(parts, ":"))
	return append(env, extra...)
}

// RunResult is a finished command.
type RunResult struct {
	Stdout, Stderr string
	ExitCode       int
}

// Run executes a command with a timeout, capturing output.
func Run(ctx context.Context, timeout time.Duration, dir string, env []string, name string, args ...string) (*RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = nil
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	res := &RunResult{Stdout: out.String(), Stderr: errb.String()}
	if ctx.Err() == context.DeadlineExceeded {
		return res, fmt.Errorf("%s timed out after %s", filepath.Base(name), timeout)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.ExitCode = ee.ExitCode()
		return res, nil
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

// RunInteractive runs a command attached to the given terminal streams.
func RunInteractive(ctx context.Context, opts LoginOptions, dir string, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = opts.Stdin, opts.Stdout, opts.Stderr
	return cmd.Run()
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

// Clean strips ANSI escapes and surrounding space.
func Clean(s string) string { return strings.TrimSpace(ansi.ReplaceAllString(s, "")) }

// Tail returns at most n trailing bytes of s.
func Tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// ParseTime parses an ISO-8601 timestamp; empty or invalid gives zero.
func ParseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999Z07:00", "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// HTTPError is a non-2xx usage endpoint answer.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("usage endpoint HTTP %d: %s", e.Status, Tail(e.Body, 200))
	}
	return fmt.Sprintf("usage endpoint HTTP %d", e.Status)
}
