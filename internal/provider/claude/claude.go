// Package claude is the Claude (Pro/Max subscription) adapter.
//
// Usage comes from the OAuth usage endpoint Claude Code's /usage reads,
// authenticated with the login's access token (read-only). Pings run through
// the Claude Code CLI (`claude -p`) with no tools, MCP servers, settings, or
// session persistence, so they never show up in history; the CLI refreshes
// the token as it runs. An expired token is renewed without a ping through
// `claude auth status --text` (RefreshToken). The login is read from where Claude
// Code keeps it (the Keychain on macOS, .credentials.json elsewhere). aisk
// writes it only to carry a managed Keychain login along on rename.
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/paths"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/window"
)

const (
	defaultUsageURL = "https://api.anthropic.com/api/oauth/usage"
	pingTimeout     = 3 * time.Minute
	tokenSkew       = time.Minute
	refreshTimeout  = time.Minute
	// refreshRetry holds off renewal attempts after one failed, so frequent
	// live reads do not start the CLI on every request.
	refreshRetry = 5 * time.Minute
)

type adapter struct {
	kc         keychain
	refreshers sync.Map // config dir -> *refresher
}

func newAdapter(k keychain) *adapter { return &adapter{kc: k} }

func init() { provider.Register(newAdapter(defaultKeychain())) }

func (*adapter) ID() string           { return "claude" }
func (*adapter) DisplayName() string  { return "Claude" }
func (*adapter) DefaultModel() string { return "haiku" }

// Params: Claude floors reported window ends to the hour, projections
// included, so an unused window may look up to an hour shorter than five
// hours; the slack covers that.
func (*adapter) Params() window.Params {
	return window.Params{Length: 5 * time.Hour, Grace: time.Minute, Slack: 65 * time.Minute}
}

// ConfirmAt: Claude reports window ends on the hour, and a projected
// (unanchored) window floors the same way, so the two only become
// distinguishable once the projection crosses the next hour.
func (*adapter) ConfirmAt(pingAt time.Time) time.Time {
	return pingAt.Truncate(time.Hour).Add(65 * time.Minute)
}

// ReadInterval: read every minute, the usage endpoint answers more than half of
// the reads with HTTP 429, including the keepalive's own.
func (*adapter) ReadInterval() time.Duration { return 5 * time.Minute }

func usageURL() string {
	if u := os.Getenv("AISK_CLAUDE_USAGE_URL"); u != "" {
		return u
	}
	return defaultUsageURL
}

// configDir is the Claude Code configuration directory of the account.
func configDir(a *account.Account) string {
	if !a.Adopted {
		return a.HomeDir()
	}
	if d := a.AdoptedDir(); d != "" {
		return d
	}
	return filepath.Join(paths.Home(), ".claude")
}

// managedDropEnv lists parent auth overrides stripped for managed accounts so
// an ambient API key or token never hijacks or bills a subscription ping.
var managedDropEnv = []string{
	"ANTHROPIC_API_KEY",
	"CLAUDE_CODE_OAUTH_TOKEN",
}

func dropEnvFor(a *account.Account) []string {
	if !a.Adopted {
		return managedDropEnv
	}
	return nil
}

// envFor points the CLI at the account's configuration directory. The
// default directory is left implicit so Claude Code behaves exactly as it
// does interactively.
func envFor(a *account.Account) []string {
	dir := configDir(a)
	if dir == filepath.Join(paths.Home(), ".claude") {
		return nil
	}
	return []string{"CLAUDE_CONFIG_DIR=" + dir}
}

type credentials struct {
	OAuth struct {
		AccessToken           string  `json:"accessToken"`
		ExpiresAt             float64 `json:"expiresAt"`
		RefreshTokenExpiresAt float64 `json:"refreshTokenExpiresAt"`
		SubscriptionType      string  `json:"subscriptionType"`
	} `json:"claudeAiOauth"`
}

// readCredentials reads the login the way Claude Code stores it: the
// Keychain on macOS, falling back to <config dir>/.credentials.json.
func (p *adapter) readCredentials(a *account.Account) (*credentials, error) {
	var kcErr error
	if p.kc != nil {
		service := keychainServiceFor(a)
		raw, err := p.kc.Read(service, keychainAccount())
		if err == nil {
			c, perr := parseCredentials(raw)
			if perr == nil {
				return c, nil
			}
			err = perr
		}
		kcErr = fmt.Errorf("Keychain %q: %v", service, err)
	}
	path := filepath.Join(configDir(a), ".credentials.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if u := errors.Unwrap(err); u != nil {
			err = u
		}
	} else {
		var c *credentials
		if c, err = parseCredentials(raw); err == nil {
			return c, nil
		}
	}
	if kcErr != nil {
		return nil, fmt.Errorf("%w: %v; %s: %w", provider.ErrNotLoggedIn, kcErr, path, err)
	}
	return nil, fmt.Errorf("%w: %s: %w", provider.ErrNotLoggedIn, path, err)
}

func parseCredentials(raw []byte) (*credentials, error) {
	var c credentials
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if c.OAuth.AccessToken == "" {
		return nil, errors.New("no OAuth login")
	}
	return &c, nil
}

func msTime(ms float64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(ms))
}

// LoginInfo: the refresh token ends the login (about four weeks after
// signing in); the access token lasts hours and is renewed by Claude Code.
func (p *adapter) LoginInfo(a *account.Account) (*provider.LoginInfo, error) {
	c, err := p.readCredentials(a)
	if err != nil {
		return nil, err
	}
	info := &provider.LoginInfo{
		Plan:           c.OAuth.SubscriptionType,
		LoginExpiresAt: msTime(c.OAuth.RefreshTokenExpiresAt),
		TokenExpiresAt: msTime(c.OAuth.ExpiresAt),
	}
	if info.LoginExpiresAt.IsZero() {
		info.Note = "credentials carry no refresh-token expiry"
	}
	return info, nil
}

// fresh reports whether the access token is usable for at least tokenSkew.
func (c *credentials) fresh() bool {
	return c.OAuth.ExpiresAt <= 0 || time.Now().Add(tokenSkew).Before(msTime(c.OAuth.ExpiresAt))
}

func (p *adapter) token(a *account.Account) (string, error) {
	c, err := p.readCredentials(a)
	if err != nil {
		return "", err
	}
	if !c.fresh() {
		return "", provider.ErrAuthExpired
	}
	return c.OAuth.AccessToken, nil
}

// refresher serializes token renewals of one config directory and holds
// off retries after a failure.
type refresher struct {
	mu       sync.Mutex
	failedAt time.Time
	lastErr  error
}

// RefreshToken has Claude Code renew an expired access token by running
// `claude auth status --text`, which makes no model call. The text report
// fetches the account profile, so Claude Code renews the token first;
// `--json` only reads local state and leaves it expired. The non-essential
// traffic switch the pings set is dropped too, in case it suppresses the
// fetch. Success means expiresAt moved.
func (p *adapter) RefreshToken(ctx context.Context, a *account.Account) error {
	v, _ := p.refreshers.LoadOrStore(configDir(a), &refresher{})
	r := v.(*refresher)
	r.mu.Lock()
	defer r.mu.Unlock()
	before, err := p.readCredentials(a)
	if err != nil {
		return err
	}
	if before.fresh() {
		return nil // renewed meanwhile (or rejected despite its expiry: nothing to renew)
	}
	if !r.failedAt.IsZero() && time.Since(r.failedAt) < refreshRetry {
		return fmt.Errorf("%w (retrying after %s)", r.lastErr, r.failedAt.Add(refreshRetry).UTC().Format(time.TimeOnly))
	}
	if err := p.runRefresh(ctx, a); err != nil {
		r.failedAt, r.lastErr = time.Now(), err
		return err
	}
	r.failedAt, r.lastErr = time.Time{}, nil
	return nil
}

func (p *adapter) runRefresh(ctx context.Context, a *account.Account) error {
	cli, err := provider.FindCLI(a, p.ID(), "claude")
	if err != nil {
		return err
	}
	drop := append([]string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"}, dropEnvFor(a)...)
	env := provider.EnvFiltered(cli, drop, append(envFor(a), "DISABLE_AUTOUPDATER=1")...)
	// Not cancelled with the caller (a live read's timeout, say): killing the
	// CLI mid-renewal could lose the rotated refresh token.
	res, err := provider.Run(context.WithoutCancel(ctx), refreshTimeout, os.TempDir(), env, cli, "auth", "status", "--text")
	if err != nil {
		return fmt.Errorf("claude auth status: %w", err)
	}
	after, err := p.readCredentials(a)
	if err != nil {
		return err
	}
	if after.fresh() {
		return nil
	}
	detail := fmt.Sprintf("claude auth status (exit %d) left the token expired since %s",
		res.ExitCode, msTime(after.OAuth.ExpiresAt).UTC().Format(time.RFC3339))
	if out := provider.Clean(res.Stderr); out != "" {
		detail += ": " + provider.Tail(out, 200)
	}
	return errors.New(detail)
}

type usageWindow struct {
	Utilization        *float64 `json:"utilization"`
	UtilizationPrecise *float64 `json:"utilization_precise"`
	ResetsAt           string   `json:"resets_at"`
	LockedReason       any      `json:"locked_reason"`
}

type usageResponse struct {
	FiveHour       *usageWindow `json:"five_hour"`
	SevenDay       *usageWindow `json:"seven_day"`
	SevenDayOpus   *usageWindow `json:"seven_day_opus"`
	SevenDaySonnet *usageWindow `json:"seven_day_sonnet"`
}

func convert(name string, u *usageWindow) window.Window {
	w := window.Window{Name: name}
	if u == nil {
		return w
	}
	w.ResetsAt = provider.ParseTime(u.ResetsAt)
	switch {
	case u.UtilizationPrecise != nil:
		w.UsedPercent, w.HasUsed = *u.UtilizationPrecise, true
	case u.Utilization != nil:
		w.UsedPercent, w.HasUsed = *u.Utilization, true
	}
	w.Limited = (u.LockedReason != nil && u.LockedReason != "") || (w.HasUsed && w.UsedPercent >= 100)
	return w
}

func (p *adapter) Probe(ctx context.Context, a *account.Account) (*window.Usage, error) {
	tok, err := p.token(a)
	if err != nil {
		return nil, err
	}
	var resp usageResponse
	err = provider.GetJSON(ctx, usageURL(), map[string]string{
		"Authorization":  "Bearer " + tok,
		"anthropic-beta": "oauth-2025-04-20",
	}, &resp)
	var he *provider.HTTPError
	if errors.As(err, &he) && he.Status == 401 {
		return nil, provider.ErrAuthExpired
	}
	if err != nil {
		return nil, err
	}
	u := &window.Usage{Session: convert("five_hour", resp.FiveHour)}
	for _, o := range []struct {
		name string
		w    *usageWindow
	}{{"seven_day", resp.SevenDay}, {"seven_day_opus", resp.SevenDayOpus}, {"seven_day_sonnet", resp.SevenDaySonnet}} {
		if o.w != nil {
			u.Others = append(u.Others, convert(o.name, o.w))
		}
	}
	return u, nil
}

var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

// removeProjectDir drops the per-project directory Claude Code creates for
// the ping working directory (it holds only an empty memory folder).
func removeProjectDir(a *account.Account) {
	wd := a.WorkDir()
	if resolved, err := filepath.EvalSymlinks(wd); err == nil {
		wd = resolved
	}
	key := nonAlnum.ReplaceAllString(wd, "-")
	target := filepath.Join(configDir(a), "projects", key)
	if fi, err := os.Stat(target); err == nil && fi.IsDir() {
		os.RemoveAll(target)
	}
}

type pingOutput struct {
	Result       string   `json:"result"`
	IsError      bool     `json:"is_error"`
	TotalCostUSD *float64 `json:"total_cost_usd"`
}

func (p *adapter) Ping(ctx context.Context, a *account.Account) (*provider.PingResult, error) {
	cli, err := provider.FindCLI(a, p.ID(), "claude")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(a.WorkDir(), 0o700); err != nil {
		return nil, err
	}
	defer removeProjectDir(a)
	env := provider.EnvFiltered(cli, dropEnvFor(a), append(envFor(a),
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1",
	)...)
	start := time.Now()
	res, err := provider.Run(ctx, pingTimeout, a.WorkDir(), env, cli,
		"-p",
		"--model", provider.Model(p, a),
		"--no-session-persistence",
		"--tools", "",
		"--strict-mcp-config",
		"--setting-sources", "",
		"--disable-slash-commands",
		"--system-prompt", "Reply with one word.",
		"--output-format", "json",
		"hi",
	)
	if err != nil {
		return nil, err
	}
	var out pingOutput
	if jerr := json.Unmarshal([]byte(provider.Clean(res.Stdout)), &out); jerr != nil {
		detail := provider.Clean(res.Stderr)
		if detail == "" {
			detail = provider.Clean(res.Stdout)
		}
		return nil, fmt.Errorf("claude exited %d: %s", res.ExitCode, provider.Tail(detail, 300))
	}
	if res.ExitCode != 0 || out.IsError {
		detail := out.Result
		if detail == "" {
			detail = provider.Clean(res.Stderr)
		}
		return nil, fmt.Errorf("claude exited %d: %s", res.ExitCode, provider.Tail(detail, 300))
	}
	return &provider.PingResult{
		Reply:    provider.Tail(strings.TrimSpace(out.Result), 200),
		CostUSD:  out.TotalCostUSD,
		Duration: time.Since(start),
	}, nil
}

func (p *adapter) Login(ctx context.Context, a *account.Account, opts provider.LoginOptions) error {
	if a.Adopted {
		if _, err := p.readCredentials(a); err != nil {
			return fmt.Errorf("%w; log in with `claude auth login` first, or drop --adopt for a separate login", err)
		}
		return nil
	}
	cli, err := provider.FindCLI(a, p.ID(), "claude")
	if err != nil {
		return err
	}
	fmt.Fprintf(opts.Stdout, "Starting Claude Code login for %s (config dir %s)\n", a.ID(), configDir(a))
	env := provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...)
	if err := provider.RunInteractive(ctx, opts, configDir(a), env, cli, append([]string{"auth", "login"}, opts.ExtraArgs...)...); err != nil {
		return fmt.Errorf("claude auth login: %w", err)
	}
	if _, err := p.readCredentials(a); err != nil {
		return fmt.Errorf("login finished but %w", err)
	}
	return nil
}

func (p *adapter) Doctor(ctx context.Context, a *account.Account) []provider.Check {
	var checks []provider.Check
	_, cliChk, _ := provider.CheckCLI(ctx, a, p.ID(), "claude", envFor(a))
	checks = append(checks, cliChk)
	c, err := p.readCredentials(a)
	if err != nil {
		checks = append(checks, provider.Check{Name: "login", Detail: err.Error()})
		return checks
	}
	detail := fmt.Sprintf("%s (%s)", configDir(a), c.OAuth.SubscriptionType)
	checks = append(checks, provider.Check{Name: "login", OK: true, Detail: detail})
	u, refreshed, err := provider.ProbeFresh(ctx, p, a)
	if refreshed {
		checks = append(checks, provider.Check{Name: "token", OK: true, Detail: "access token was expired; renewed it"})
	}
	switch {
	case errors.Is(err, provider.ErrAuthExpired):
		checks = append(checks, provider.Check{Name: "usage", OK: true, Detail: provider.ExpiredDetail(err)})
	case err != nil:
		checks = append(checks, provider.Check{Name: "usage", Detail: err.Error()})
	default:
		checks = append(checks, provider.Check{Name: "usage", OK: true,
			Detail: fmt.Sprintf("five_hour %.1f%% used, resets %s", u.Session.UsedPercent, provider.FormatResetTime(u.Session.ResetsAt))})
	}
	return checks
}
