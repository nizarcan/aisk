// Package codex is the Codex (ChatGPT plan) adapter.
//
// Usage comes from the ChatGPT backend usage endpoint the Codex CLI reads
// for /status, authenticated with the login's access token (read-only):
// primary_window is the 5-hour session window, secondary_window the weekly
// one. Pings run `codex exec --ephemeral` (no session files) in a read-only
// sandbox; the CLI refreshes the token as it runs. aisk never writes
// auth.json.
package codex

import (
	"bufio"
	"context"
	"encoding/base64"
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
	defaultUsageURL = "https://chatgpt.com/backend-api/wham/usage"
	pingTimeout     = 3 * time.Minute
	tokenSkew       = time.Minute
	modelCacheTTL   = 6 * time.Hour
	prompt          = "Reply with one word: hi"
)

type adapter struct{}

func init() { provider.Register(adapter{}) }

func (adapter) ID() string          { return "codex" }
func (adapter) DisplayName() string { return "Codex" }

// DefaultModel is a family alias, resolved per ping (see resolveModel).
func (adapter) DefaultModel() string { return "luna" }

func (adapter) Params() window.Params {
	return window.Params{Length: 5 * time.Hour, Grace: time.Minute, Slack: 5 * time.Minute}
}

// ConfirmAt: Codex reports exact window ends but whole-percent usage, so a
// fresh window reads 0%; after a few minutes a projection has visibly moved.
func (adapter) ConfirmAt(pingAt time.Time) time.Time { return pingAt.Add(15 * time.Minute) }

func usageURL() string {
	if u := os.Getenv("AISK_CODEX_USAGE_URL"); u != "" {
		return u
	}
	return defaultUsageURL
}

func defaultDir() string { return filepath.Join(paths.Home(), ".codex") }

func codexHome(a *account.Account) string {
	if !a.Adopted {
		return a.HomeDir()
	}
	if d := a.AdoptedDir(); d != "" {
		return d
	}
	return defaultDir()
}

var managedDropEnv = []string{
	"OPENAI_API_KEY",
	"OPENAI_BASE_URL",
	"CODEX_API_KEY",
}

func dropEnvFor(a *account.Account) []string {
	if !a.Adopted {
		return managedDropEnv
	}
	return nil
}

func envFor(a *account.Account) []string {
	dir := codexHome(a)
	if dir == defaultDir() {
		return nil
	}
	return []string{"CODEX_HOME=" + dir}
}

type authFile struct {
	AuthMode string `json:"auth_mode"`
	Tokens   *struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
		AccountID   string `json:"account_id"`
	} `json:"tokens"`
}

type claims struct {
	Exp  int64 `json:"exp"`
	Auth struct {
		Plan        string `json:"chatgpt_plan_type"`
		ActiveUntil string `json:"chatgpt_subscription_active_until"`
	} `json:"https://api.openai.com/auth"`
}

// decodeClaims reads a JWT payload without verifying it (expiry and plan
// are informational; the server is the authority).
func decodeClaims(jwt string) (*claims, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, errors.New("access token is not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, err
	}
	var c claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

type login struct {
	token, accountID string
	claims           *claims
	idClaims         *claims
}

func readLogin(a *account.Account) (*login, error) {
	path := filepath.Join(codexHome(a), "auth.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %s missing", provider.ErrNotLoggedIn, path)
	}
	var f authFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", provider.ErrNotLoggedIn, path, err)
	}
	if f.Tokens == nil || f.Tokens.AccessToken == "" {
		return nil, fmt.Errorf("%w: no ChatGPT login in %s (an API key login has no subscription windows)", provider.ErrNotLoggedIn, path)
	}
	l := &login{token: f.Tokens.AccessToken, accountID: f.Tokens.AccountID}
	l.claims, _ = decodeClaims(l.token)
	if f.Tokens.IDToken != "" {
		l.idClaims, _ = decodeClaims(f.Tokens.IDToken)
	}
	return l, nil
}

// LoginInfo: Codex's refresh token is opaque and OpenAI publishes no
// lifetime for it; Codex renews the 10-day access token automatically while
// the login is used (aisk's pings count). The ID token carries the
// subscription's paid-through date as of the last renewal.
func (adapter) LoginInfo(a *account.Account) (*provider.LoginInfo, error) {
	l, err := readLogin(a)
	if err != nil {
		return nil, err
	}
	info := &provider.LoginInfo{Note: "refresh token has no published expiry; renewed automatically while in use"}
	if l.claims != nil {
		info.Plan = l.claims.Auth.Plan
		if l.claims.Exp > 0 {
			info.TokenExpiresAt = time.Unix(l.claims.Exp, 0)
		}
	}
	if l.idClaims != nil {
		info.SubscriptionUntil = provider.ParseTime(l.idClaims.Auth.ActiveUntil)
	}
	return info, nil
}

func (l *login) expired() bool {
	return l.claims != nil && l.claims.Exp > 0 && !time.Now().Add(tokenSkew).Before(time.Unix(l.claims.Exp, 0))
}

type usageWindow struct {
	UsedPercent        *float64 `json:"used_percent"`
	LimitWindowSeconds int64    `json:"limit_window_seconds"`
	ResetAt            int64    `json:"reset_at"`
}

type usageResponse struct {
	RateLimit *struct {
		LimitReached bool         `json:"limit_reached"`
		Primary      *usageWindow `json:"primary_window"`
		Secondary    *usageWindow `json:"secondary_window"`
	} `json:"rate_limit"`
	RateLimitReachedType *string `json:"rate_limit_reached_type"`
}

func convert(name string, u *usageWindow) window.Window {
	w := window.Window{Name: name}
	if u == nil {
		return w
	}
	if u.ResetAt > 0 {
		w.ResetsAt = time.Unix(u.ResetAt, 0)
	}
	if u.UsedPercent != nil {
		w.UsedPercent, w.HasUsed = *u.UsedPercent, true
	}
	w.Limited = w.HasUsed && w.UsedPercent >= 100
	return w
}

func (adapter) Probe(ctx context.Context, a *account.Account) (*window.Usage, error) {
	l, err := readLogin(a)
	if err != nil {
		return nil, err
	}
	if l.expired() {
		return nil, provider.ErrAuthExpired
	}
	headers := map[string]string{"Authorization": "Bearer " + l.token}
	if l.accountID != "" {
		headers["ChatGPT-Account-Id"] = l.accountID
	}
	var resp usageResponse
	err = provider.GetJSON(ctx, usageURL(), headers, &resp)
	var he *provider.HTTPError
	if errors.As(err, &he) && he.Status == 401 {
		return nil, provider.ErrAuthExpired
	}
	if err != nil {
		return nil, err
	}
	if resp.RateLimit == nil {
		return nil, errors.New("usage endpoint: unexpected response shape (no rate_limit)")
	}
	u := &window.Usage{Session: convert("five_hour", resp.RateLimit.Primary)}
	if resp.RateLimit.Secondary != nil {
		u.Others = append(u.Others, convert("weekly", resp.RateLimit.Secondary))
	}
	if resp.RateLimit.LimitReached {
		kind := ""
		if resp.RateLimitReachedType != nil {
			kind = strings.ToLower(*resp.RateLimitReachedType)
		}
		// Unknown kinds count against the session window: never ping into
		// a reported limit.
		if kind == "" || strings.Contains(kind, "primary") || strings.Contains(kind, "five") {
			u.Session.Limited = true
		}
	}
	return u, nil
}

// familyRE matches a bare model family such as "luna" or "sol".
var familyRE = regexp.MustCompile(`^[a-z]+$`)

type catalog struct {
	Models []struct {
		Slug       string          `json:"slug"`
		Visibility string          `json:"visibility"`
		Upgrade    json.RawMessage `json:"upgrade"`
	} `json:"models"`
}

// version parses the dotted version of "gpt-<version>-<family>".
func version(slug, family string) ([]int, bool) {
	v, ok := strings.CutPrefix(slug, "gpt-")
	if !ok {
		return nil, false
	}
	v, ok = strings.CutSuffix(v, "-"+family)
	if !ok || v == "" {
		return nil, false
	}
	return provider.ParseDottedVersion(v)
}

type cachedModel struct {
	model string
	at    time.Time
}

var (
	modelCacheMu sync.Mutex
	modelCache   = map[string]cachedModel{}
)

func modelCacheKey(a *account.Account, cli, alias string) string {
	return codexHome(a) + "\x00" + cli + "\x00" + alias
}

func invalidateModelCache(a *account.Account, cli, alias string) {
	modelCacheMu.Lock()
	delete(modelCache, modelCacheKey(a, cli, alias))
	modelCacheMu.Unlock()
}

// resolveModel turns a family alias ("luna") into the newest listed,
// non-retiring "gpt-<version>-<family>" in the account's Codex model
// catalog, the way Claude Code resolves "haiku". Full model names pass
// through unchanged. Codex itself rejects bare family names.
func resolveModel(ctx context.Context, a *account.Account, cli, model string, useCache bool) (string, error) {
	if !familyRE.MatchString(model) {
		return model, nil
	}
	key := modelCacheKey(a, cli, model)
	if useCache {
		modelCacheMu.Lock()
		c, ok := modelCache[key]
		modelCacheMu.Unlock()
		if ok && time.Since(c.at) < modelCacheTTL {
			return c.model, nil
		}
	}
	res, err := provider.Run(ctx, 30*time.Second, os.TempDir(), provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...), cli, "debug", "models")
	if err != nil {
		return "", fmt.Errorf("resolve model %q: %w", model, err)
	}
	var cat catalog
	if err := json.Unmarshal([]byte(provider.Clean(res.Stdout)), &cat); err != nil || res.ExitCode != 0 {
		return "", fmt.Errorf("resolve model %q: cannot read `codex debug models` (exit %d)", model, res.ExitCode)
	}
	best, bestVersion := "", []int(nil)
	for _, m := range cat.Models {
		retiring := len(m.Upgrade) > 0 && string(m.Upgrade) != "null"
		if m.Visibility == "hide" || retiring {
			continue
		}
		if v, ok := version(m.Slug, model); ok && (best == "" || provider.CompareVersion(v, bestVersion) > 0) {
			best, bestVersion = m.Slug, v
		}
	}
	if best == "" {
		return "", fmt.Errorf("no listed Codex model in the %q family", model)
	}
	modelCacheMu.Lock()
	modelCache[key] = cachedModel{model: best, at: time.Now()}
	modelCacheMu.Unlock()
	return best, nil
}

type event struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error"`
	Item *struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
}

func (p adapter) Ping(ctx context.Context, a *account.Account) (*provider.PingResult, error) {
	cli, err := provider.FindCLI(a, p.ID(), "codex")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(a.WorkDir(), 0o700); err != nil {
		return nil, err
	}
	alias := provider.Model(p, a)
	model, err := resolveModel(ctx, a, cli, alias, true)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	res, err := provider.Run(ctx, pingTimeout, a.WorkDir(), provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...), cli,
		"exec",
		"--ephemeral",
		"--skip-git-repo-check",
		"--ignore-user-config",
		"--ignore-rules",
		"--sandbox", "read-only",
		"--model", model,
		"-c", "model_reasoning_effort=low",
		"--json",
		prompt,
	)
	if err != nil {
		invalidateModelCache(a, cli, alias)
		return nil, err
	}
	var reply, errMsg string
	completed := false
	sc := bufio.NewScanner(strings.NewReader(res.Stdout))
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		var ev event
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "item.completed":
			if ev.Item != nil && ev.Item.Type == "agent_message" {
				reply = ev.Item.Text
			}
		case "turn.completed":
			completed = true
		case "turn.failed", "error":
			switch {
			case ev.Error != nil && ev.Error.Message != "":
				errMsg = ev.Error.Message
			case ev.Message != "":
				errMsg = ev.Message
			default:
				errMsg = ev.Type
			}
		}
	}
	if serr := sc.Err(); serr != nil && errMsg == "" {
		errMsg = "reading output: " + serr.Error()
	}
	if res.ExitCode != 0 || errMsg != "" || !completed {
		invalidateModelCache(a, cli, alias)
		detail := errMsg
		if detail == "" {
			detail = provider.Clean(res.Stderr)
		}
		return nil, fmt.Errorf("codex exited %d: %s", res.ExitCode, provider.Tail(detail, 300))
	}
	return &provider.PingResult{Reply: provider.Tail(strings.TrimSpace(reply), 200), Model: model, Duration: time.Since(start)}, nil
}

func (p adapter) Login(ctx context.Context, a *account.Account, opts provider.LoginOptions) error {
	if a.Adopted {
		if _, err := readLogin(a); err != nil {
			return fmt.Errorf("%w; log in with `codex login` first, or drop --adopt for a separate login", err)
		}
		return nil
	}
	cli, err := provider.FindCLI(a, p.ID(), "codex")
	if err != nil {
		return err
	}
	fmt.Fprintf(opts.Stdout, "Starting Codex login for %s (CODEX_HOME %s)\n", a.ID(), codexHome(a))
	args := append([]string{"login"}, opts.ExtraArgs...)
	if err := provider.RunInteractive(ctx, opts, codexHome(a), provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...), cli, args...); err != nil {
		return fmt.Errorf("codex login: %w", err)
	}
	if _, err := readLogin(a); err != nil {
		return fmt.Errorf("login finished but %w", err)
	}
	return nil
}

func (p adapter) Doctor(ctx context.Context, a *account.Account) []provider.Check {
	var checks []provider.Check
	cli, cliChk, ok := provider.CheckCLI(ctx, a, p.ID(), "codex", envFor(a))
	checks = append(checks, cliChk)
	if ok {
		alias := provider.Model(p, a)
		if model, merr := resolveModel(ctx, a, cli, alias, false); merr != nil {
			checks = append(checks, provider.Check{Name: "model", Detail: merr.Error()})
		} else {
			d := model
			if model != alias {
				d = fmt.Sprintf("%s -> %s", alias, model)
			}
			checks = append(checks, provider.Check{Name: "model", OK: true, Detail: d})
		}
	}
	l, err := readLogin(a)
	if err != nil {
		checks = append(checks, provider.Check{Name: "login", Detail: err.Error()})
		return checks
	}
	detail := codexHome(a)
	if l.claims != nil && l.claims.Auth.Plan != "" {
		detail += " (" + l.claims.Auth.Plan + ")"
	}
	checks = append(checks, provider.Check{Name: "login", OK: true, Detail: detail})
	u, err := p.Probe(ctx, a)
	switch {
	case errors.Is(err, provider.ErrAuthExpired):
		checks = append(checks, provider.Check{Name: "usage", OK: true, Detail: provider.ExpiredDetail(err)})
	case err != nil:
		checks = append(checks, provider.Check{Name: "usage", Detail: err.Error()})
	default:
		checks = append(checks, provider.Check{Name: "usage", OK: true,
			Detail: fmt.Sprintf("five_hour %.0f%% used, resets %s", u.Session.UsedPercent, provider.FormatResetTime(u.Session.ResetsAt))})
	}
	return checks
}
