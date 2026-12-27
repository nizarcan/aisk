// Package provider defines the adapter interface each subscription provider
// implements, plus the shared helpers adapters use.
package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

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
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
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

// ReadLimiter is implemented by providers whose usage endpoint refuses frequent
// reads.
type ReadLimiter interface {
	// ReadInterval is the shortest sustainable time between periodic reads.
	ReadInterval() time.Duration
}

// ReadInterval is p's ReadLimiter interval, or 0 when it has none.
func ReadInterval(p Provider) time.Duration {
	if l, ok := p.(ReadLimiter); ok {
		return l.ReadInterval()
	}
	return 0
}

// Registry holds provider adapters keyed by provider ID and is safe for
// concurrent use.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewRegistry returns an empty provider registry.
func NewRegistry() *Registry {
	return &Registry{providers: map[string]Provider{}}
}

// Register adds a provider to r.
func (r *Registry) Register(p Provider) {
	r.mu.Lock()
	r.providers[p.ID()] = p
	r.mu.Unlock()
}

// Get returns a registered provider from r.
func (r *Registry) Get(id string) (Provider, error) {
	r.mu.RLock()
	p, ok := r.providers[id]
	r.mu.RUnlock()
	if ok {
		return p, nil
	}
	return nil, fmt.Errorf("unknown provider %q (known: %s)", id, strings.Join(r.IDs(), ", "))
}

// IDs lists registered providers in sorted order.
func (r *Registry) IDs() []string {
	r.mu.RLock()
	ids := make([]string, 0, len(r.providers))
	for id := range r.providers {
		ids = append(ids, id)
	}
	r.mu.RUnlock()
	slices.Sort(ids)
	return ids
}

// DefaultRegistry is the process-wide registry populated by built-in adapters.
var DefaultRegistry = NewRegistry()

// Register adds a provider to DefaultRegistry; called from adapter init functions.
func Register(p Provider) { DefaultRegistry.Register(p) }

// Get returns a registered provider from DefaultRegistry.
func Get(id string) (Provider, error) { return DefaultRegistry.Get(id) }

// IDs lists providers registered in DefaultRegistry.
func IDs() []string { return DefaultRegistry.IDs() }

// Model is the account's ping model, defaulting to the provider's.
func Model(p Provider, a *account.Account) string {
	if a.Model != "" {
		return a.Model
	}
	return p.DefaultModel()
}

var (
	runtimeMu    sync.RWMutex
	cliOverrides = map[string]string{}
	userAgent    = "aisk/dev"
)

// SetCLIOverrides replaces the configured CLI path overrides (from config.toml).
func SetCLIOverrides(m map[string]string) {
	runtimeMu.Lock()
	cliOverrides = make(map[string]string, len(m))
	for k, v := range m {
		cliOverrides[k] = v
	}
	runtimeMu.Unlock()
}

// CLIOverride returns the configured CLI path override for providerID, if any.
func CLIOverride(providerID string) string {
	runtimeMu.RLock()
	v := cliOverrides[providerID]
	runtimeMu.RUnlock()
	return v
}

// SetUserAgent sets the User-Agent header sent on outbound HTTP requests.
func SetUserAgent(ua string) {
	runtimeMu.Lock()
	userAgent = ua
	runtimeMu.Unlock()
}

// GetUserAgent returns the current User-Agent header value.
func GetUserAgent() string {
	runtimeMu.RLock()
	ua := userAgent
	runtimeMu.RUnlock()
	return ua
}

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
	for _, c := range []string{a.CLI, CLIOverride(providerID)} {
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

// Env builds a child environment: the current one, a deduplicated PATH that
// includes the CLI's directory and the usual install locations, plus extra
// variables (overriding any existing keys with the same name).
func Env(cli string, extra ...string) []string {
	return EnvFiltered(cli, nil, extra...)
}

// EnvFiltered builds a child environment like Env, additionally stripping any
// variables whose names appear in drop (used to isolate managed accounts from
// parent API-key or token overrides).
func EnvFiltered(cli string, drop []string, extra ...string) []string {
	skip := make(map[string]struct{}, len(drop)+len(extra)+1)
	skip["PATH"] = struct{}{}
	for _, k := range drop {
		skip[k] = struct{}{}
	}
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok {
			skip[k] = struct{}{}
		}
	}

	orig := os.Environ()
	env := make([]string, 0, len(orig)+len(extra)+1)
	for _, kv := range orig {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, blocked := skip[k]; blocked {
			continue
		}
		env = append(env, kv)
	}

	var pathParts []string
	seenPath := map[string]struct{}{}
	addPath := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seenPath[p]; ok {
			return
		}
		seenPath[p] = struct{}{}
		pathParts = append(pathParts, p)
	}
	if cli != "" {
		addPath(filepath.Dir(cli))
	}
	for p := range strings.SplitSeq(os.Getenv("PATH"), string(os.PathListSeparator)) {
		addPath(p)
	}
	for _, d := range searchPath() {
		addPath(d)
	}
	env = append(env, "PATH="+strings.Join(pathParts, string(os.PathListSeparator)))
	return append(env, extra...)
}

// maxOutputBytes bounds captured stdout and stderr per Run call so a runaway
// CLI cannot exhaust memory.
const maxOutputBytes = 4 << 20

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if rem := l.limit - l.buf.Len(); rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		l.buf.Write(p)
	}
	// Report full write so the child process does not receive EPIPE.
	return n, nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }

// RunResult is a finished command.
type RunResult struct {
	Stdout, Stderr string
	ExitCode       int
}

// Run executes a command with a timeout in its own session and process group
// (detached from any controlling terminal so CLIs cannot stop on SIGTTIN/SIGTTOU),
// capturing bounded stdout and stderr. On timeout or cancellation the entire
// process group is killed so spawned helper processes are not orphaned.
func Run(ctx context.Context, timeout time.Duration, dir string, env []string, name string, args ...string) (*RunResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Kill the entire process group; fall back to the single PID on ESRCH.
		if err := unix.Kill(-cmd.Process.Pid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
			return cmd.Process.Kill()
		}
		return nil
	}
	out := &limitedBuffer{limit: maxOutputBytes}
	errb := &limitedBuffer{limit: maxOutputBytes}
	cmd.Stdout, cmd.Stderr = out, errb
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	res := &RunResult{Stdout: out.String(), Stderr: errb.String()}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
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

// CheckCLI resolves a provider CLI and verifies `<cli> --version` for doctor.
func CheckCLI(ctx context.Context, a *account.Account, providerID, name string, envExtra []string) (string, Check, bool) {
	cli, err := FindCLI(a, providerID, name)
	if err != nil {
		return "", Check{Name: "cli", Detail: err.Error()}, false
	}
	res, rerr := Run(ctx, 30*time.Second, os.TempDir(), Env(cli, envExtra...), cli, "--version")
	ok := rerr == nil && res.ExitCode == 0
	detail := cli
	if res != nil {
		if v := Clean(res.Stdout); v != "" {
			detail += " " + v
		}
	}
	if !ok && rerr != nil {
		detail += " (" + rerr.Error() + ")"
	}
	return cli, Check{Name: "cli", OK: ok, Detail: detail}, ok
}

// FormatResetTime formats a window reset timestamp for doctor checks.
func FormatResetTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// ParseDottedVersion parses a dotted integer version such as "6.2" or "4".
func ParseDottedVersion(s string) ([]int, bool) {
	if s == "" {
		return nil, false
	}
	parts := strings.Split(s, ".")
	out := make([]int, 0, len(parts))
	for _, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// CompareVersion compares two dotted integer versions, returning -1, 0, or 1.
func CompareVersion(a, b []int) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x > y {
				return 1
			}
			return -1
		}
	}
	return 0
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
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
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

// RateLimited reports whether err is a usage endpoint refusing a read because
// of too many recent ones.
func RateLimited(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Status == http.StatusTooManyRequests
}
