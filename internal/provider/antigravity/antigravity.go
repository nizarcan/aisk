// Package antigravity is the Google Antigravity CLI (Google AI Pro/Ultra
// plan) adapter.
//
// Usage comes from `agy usage --json`, which reads the account's 5-hour and
// weekly quota buckets (both Gemini and third-party Claude/GPT pools) and
// refreshes the OAuth access token automatically. Pings run `agy -p` in
// sandbox mode with slash commands disabled and delete the throwaway
// conversation right after via `agy conversations clean --yes <id>`.
//
// Managed accounts isolate the CLI with HOME and XDG_CONFIG_HOME under the
// account home plus AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1, so they never touch
// the shared OS keyring or ~/.gemini. Adopted accounts use the user's normal
// ~/.gemini login, enabling file token storage automatically when a token
// file is present on disk (e.g. headless Linux) and otherwise letting agy
// read the OS keyring.
package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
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
	pingTimeout   = 3 * time.Minute
	probeTimeout  = 30 * time.Second
	cleanTimeout  = time.Minute
	modelCacheTTL = 6 * time.Hour
	prompt        = "Reply with one word: hi"
)

type adapter struct{}

func init() { provider.Register(adapter{}) }

func (adapter) ID() string          { return "antigravity" }
func (adapter) DisplayName() string { return "Antigravity" }

// DefaultModel is a family alias, resolved per ping (see resolveModel).
func (adapter) DefaultModel() string { return "hydrogen" }

func (adapter) Params() window.Params {
	return window.Params{Length: 5 * time.Hour, Grace: time.Minute, Slack: 5 * time.Minute}
}

// ConfirmAt: Antigravity reports exact unrounded window ends and fractional
// usage; if a fresh window ever reads 0%, 15 minutes distinguishes a running
// window from a projection.
func (adapter) ConfirmAt(pingAt time.Time) time.Time { return pingAt.Add(15 * time.Minute) }

// homeFor returns the HOME directory agy should use for a.
func homeFor(a *account.Account) string {
	if !a.Adopted {
		return a.HomeDir()
	}
	if d := a.AdoptedDir(); d != "" {
		if filepath.Base(d) == ".gemini" {
			return filepath.Dir(d)
		}
		return d
	}
	return paths.Home()
}

func tokenPaths(home string) []string {
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	return []string{
		filepath.Join(dir, "antigravity-oauth-token-unified"),
		filepath.Join(dir, "antigravity-oauth-token"),
	}
}

func hasTokenFile(home string) bool {
	for _, p := range tokenPaths(home) {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Size() > 0 {
			return true
		}
	}
	return false
}

var managedDropEnv = []string{
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
}

func dropEnvFor(a *account.Account) []string {
	if !a.Adopted {
		return managedDropEnv
	}
	return nil
}

func envFor(a *account.Account) []string {
	home := homeFor(a)
	if !a.Adopted {
		return []string{
			"HOME=" + home,
			"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
			"AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1",
		}
	}
	var env []string
	if home != paths.Home() {
		env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	}
	if hasTokenFile(home) {
		env = append(env, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1")
	}
	return env
}

type tokenFile struct {
	Token *struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Expiry       string `json:"expiry"`
	} `json:"token"`
	TierDisplayName string `json:"tier_display_name"`
}

func readTokenFile(a *account.Account) (*tokenFile, error) {
	home := homeFor(a)
	var lastErr error
	for _, p := range tokenPaths(home) {
		raw, err := os.ReadFile(p)
		if err != nil {
			lastErr = err
			continue
		}
		var tf tokenFile
		if err := json.Unmarshal(raw, &tf); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", provider.ErrNotLoggedIn, p, err)
		}
		if tf.Token == nil || (tf.Token.AccessToken == "" && tf.Token.RefreshToken == "") {
			return nil, fmt.Errorf("%w: no OAuth token in %s", provider.ErrNotLoggedIn, p)
		}
		return &tf, nil
	}
	if lastErr == nil {
		lastErr = os.ErrNotExist
	}
	return nil, fmt.Errorf("%w: %w", provider.ErrNotLoggedIn, lastErr)
}

// LoginInfo: Google OAuth refresh tokens carry no published expiry; agy
// renews the 1-hour access token automatically on every usage check and ping.
func (adapter) LoginInfo(a *account.Account) (*provider.LoginInfo, error) {
	tf, err := readTokenFile(a)
	if err != nil {
		if a.Adopted && errors.Is(err, os.ErrNotExist) {
			return &provider.LoginInfo{Note: "refresh token stored in OS keyring; renewed automatically by agy"}, nil
		}
		return nil, err
	}
	info := &provider.LoginInfo{
		Plan: tf.TierDisplayName,
		Note: "refresh token has no published expiry; renewed automatically by agy",
	}
	if tf.Token != nil {
		info.TokenExpiresAt = provider.ParseTime(tf.Token.Expiry)
	}
	return info, nil
}

type usageBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

type usageResponse struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Command *struct {
		Name string `json:"name"`
		Data *struct {
			Groups []struct {
				Name    string        `json:"name"`
				Buckets []usageBucket `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

func convertBucket(b usageBucket) window.Window {
	w := window.Window{
		Name:     b.ID,
		ResetsAt: provider.ParseTime(b.ResetTime),
	}
	if b.RemainingFraction != nil {
		used := (1 - *b.RemainingFraction) * 100
		if used < 0 {
			used = 0
		} else if used > 100 {
			used = 100
		}
		// Keep two decimals of precision to avoid ugly float noise.
		w.UsedPercent = math.Round(used*100) / 100
		w.HasUsed = true
	}
	w.Limited = w.HasUsed && w.UsedPercent >= 100
	return w
}

func sessionBucketID(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if strings.HasPrefix(m, "claude-") || strings.HasPrefix(m, "gpt-") {
		return "3p-5h"
	}
	return "gemini-5h"
}

func looksNotSignedIn(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "not signed in") ||
		strings.Contains(l, "please sign in") ||
		strings.Contains(l, "not logged in")
}

// extractJSONObject strips ANSI escapes and slices from the first '{' to the
// last '}' so leading/trailing CLI status lines do not break JSON decoding.
func extractJSONObject(s string) []byte {
	clean := provider.Clean(s)
	if start := strings.IndexByte(clean, '{'); start >= 0 {
		if end := strings.LastIndexByte(clean, '}'); end >= start {
			return []byte(clean[start : end+1])
		}
	}
	return []byte(clean)
}

// workDir ensures and returns an empty per-account directory so agy does not
// treat /tmp (potentially hundreds of unrelated dirs) as a workspace to watch.
func workDir(a *account.Account) string {
	d := a.WorkDir()
	if err := os.MkdirAll(d, 0o700); err != nil {
		return os.TempDir()
	}
	return d
}

func (p adapter) Probe(ctx context.Context, a *account.Account) (*window.Usage, error) {
	cli, err := provider.FindCLI(a, p.ID(), "agy")
	if err != nil {
		return nil, err
	}
	res, err := provider.Run(ctx, probeTimeout, workDir(a), provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...), cli, "usage", "--json")
	if err != nil {
		return nil, err
	}
	combined := provider.Clean(res.Stderr + "\n" + res.Stdout)
	if looksNotSignedIn(combined) {
		return nil, fmt.Errorf("%w: %s", provider.ErrNotLoggedIn, provider.Tail(combined, 200))
	}
	var resp usageResponse
	if err := json.Unmarshal(extractJSONObject(res.Stdout), &resp); err != nil {
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("agy usage exited %d: %s", res.ExitCode, provider.Tail(combined, 200))
		}
		return nil, fmt.Errorf("agy usage: invalid JSON: %w", err)
	}
	if res.ExitCode != 0 || (resp.Status != "" && resp.Status != "SUCCESS") || resp.Error != "" {
		detail := resp.Error
		if detail == "" {
			detail = combined
		}
		if looksNotSignedIn(detail) {
			return nil, fmt.Errorf("%w: %s", provider.ErrNotLoggedIn, provider.Tail(detail, 200))
		}
		return nil, fmt.Errorf("agy usage failed (exit %d): %s", res.ExitCode, provider.Tail(detail, 200))
	}
	if resp.Command == nil || resp.Command.Data == nil {
		return nil, errors.New("agy usage: unexpected response shape (no command.data)")
	}

	target := sessionBucketID(provider.Model(p, a))
	var u window.Usage
	found := false
	for _, g := range resp.Command.Data.Groups {
		for _, b := range g.Buckets {
			w := convertBucket(b)
			if b.ID == target {
				u.Session = w
				found = true
			} else {
				u.Others = append(u.Others, w)
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("agy usage: no %s window reported (Google AI Pro or Ultra plan required for 5-hour windows)", target)
	}
	return &u, nil
}

// familyRE matches a bare Gemini model family such as "hydrogen", "carbon", or "neon".
var familyRE = regexp.MustCompile(`^[a-z]+$`)

// effortRank orders effort suffixes from cheapest/fastest to most expensive.
func effortRank(effort string) int {
	switch effort {
	case "low":
		return 0
	case "medium":
		return 1
	case "":
		return 2
	case "high":
		return 3
	case "xhigh":
		return 4
	default:
		return 5
	}
}

// parseGeminiModel parses "gemini-<version>-<family>[-<effort>]".
func parseGeminiModel(id, family string) (ver []int, effort string, ok bool) {
	rest, ok := strings.CutPrefix(id, "gemini-")
	if !ok {
		return nil, "", false
	}
	// Find "-<family>" either at the end or followed by "-<effort>".
	marker := "-" + family
	idx := strings.Index(rest, marker)
	if idx <= 0 {
		return nil, "", false
	}
	vStr := rest[:idx]
	tail := rest[idx+len(marker):]
	if tail != "" {
		if !strings.HasPrefix(tail, "-") {
			return nil, "", false
		}
		effort = tail[1:]
		if effort == "" || strings.Contains(effort, "-") {
			return nil, "", false
		}
	}
	ver, ok = provider.ParseDottedVersion(vStr)
	if !ok {
		return nil, "", false
	}
	return ver, effort, true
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
	return homeFor(a) + "\x00" + cli + "\x00" + alias
}

func invalidateModelCache(a *account.Account, cli, alias string) {
	modelCacheMu.Lock()
	delete(modelCache, modelCacheKey(a, cli, alias))
	modelCacheMu.Unlock()
}

// resolveModel turns a bare Gemini family alias ("hydrogen") into the newest
// listed "gemini-<version>-<family>-low" (preferring the lowest effort tier)
// from `agy models`. Full model IDs pass through unchanged.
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
	res, err := provider.Run(ctx, probeTimeout, workDir(a), provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...), cli, "models")
	if err != nil {
		return "", fmt.Errorf("resolve model %q: %w", model, err)
	}
	if res.ExitCode != 0 {
		detail := provider.Clean(res.Stderr + "\n" + res.Stdout)
		if looksNotSignedIn(detail) {
			return "", fmt.Errorf("%w: %s", provider.ErrNotLoggedIn, provider.Tail(detail, 200))
		}
		return "", fmt.Errorf("resolve model %q: `agy models` exited %d: %s", model, res.ExitCode, provider.Tail(detail, 200))
	}
	best, bestVer, bestRank := "", []int(nil), math.MaxInt
	sc := bufio.NewScanner(strings.NewReader(res.Stdout))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		id, _, _ := strings.Cut(line, "\t")
		id = strings.TrimSpace(id)
		ver, eff, ok := parseGeminiModel(id, model)
		if !ok {
			continue
		}
		rank := effortRank(eff)
		if best == "" {
			best, bestVer, bestRank = id, ver, rank
			continue
		}
		cmp := provider.CompareVersion(ver, bestVer)
		if cmp > 0 || (cmp == 0 && rank < bestRank) {
			best, bestVer, bestRank = id, ver, rank
		}
	}
	if best == "" {
		return "", fmt.Errorf("no listed Antigravity model in the %q family", model)
	}
	modelCacheMu.Lock()
	modelCache[key] = cachedModel{model: best, at: time.Now()}
	modelCacheMu.Unlock()
	return best, nil
}

type pingResponse struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error"`
}

func (p adapter) Ping(ctx context.Context, a *account.Account) (*provider.PingResult, error) {
	cli, err := provider.FindCLI(a, p.ID(), "agy")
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
	env := provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...)
	start := time.Now()
	res, err := provider.Run(ctx, pingTimeout, a.WorkDir(), env, cli,
		"-p", prompt,
		"--model", model,
		"--disable-slash-commands",
		"--sandbox",
		"--output-format", "json",
	)
	var resp pingResponse
	var parseErr error
	if res != nil && res.Stdout != "" {
		parseErr = json.Unmarshal(extractJSONObject(res.Stdout), &resp)
	}
	if resp.ConversationID != "" {
		defer func(id string) {
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanTimeout)
			defer cancel()
			cres, cerr := provider.Run(dctx, cleanTimeout, a.WorkDir(), env, cli, "conversations", "clean", "--yes", id)
			if cerr != nil {
				slog.Warn("antigravity throwaway conversation cleanup failed", "account", a.ID(), "conversation", id, "err", cerr)
			} else if cres.ExitCode != 0 {
				slog.Warn("antigravity throwaway conversation cleanup exited non-zero", "account", a.ID(), "conversation", id,
					"exit", cres.ExitCode, "detail", provider.Tail(provider.Clean(cres.Stderr), 200))
			}
		}(resp.ConversationID)
	}
	if err != nil {
		invalidateModelCache(a, cli, alias)
		return nil, err
	}
	if res.ExitCode != 0 || parseErr != nil || (resp.Status != "" && resp.Status != "SUCCESS") || resp.Error != "" || strings.TrimSpace(resp.Response) == "" {
		invalidateModelCache(a, cli, alias)
		detail := resp.Error
		if detail == "" {
			detail = provider.Clean(res.Stderr)
		}
		if detail == "" {
			detail = provider.Clean(res.Stdout)
		}
		if detail == "" {
			detail = "no reply"
		}
		return nil, fmt.Errorf("agy exited %d: %s", res.ExitCode, provider.Tail(detail, 300))
	}
	return &provider.PingResult{
		Reply:    provider.Tail(strings.TrimSpace(resp.Response), 200),
		Model:    model,
		Duration: time.Since(start),
	}, nil
}

func (p adapter) Login(ctx context.Context, a *account.Account, opts provider.LoginOptions) error {
	cli, err := provider.FindCLI(a, p.ID(), "agy")
	if err != nil {
		return err
	}
	if a.Adopted {
		res, err := provider.Run(ctx, probeTimeout, workDir(a), provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...), cli, "login", "--status")
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			detail := provider.Clean(res.Stderr + "\n" + res.Stdout)
			return fmt.Errorf("adopted Antigravity login is not signed in (%s); run `agy login` first", provider.Tail(detail, 200))
		}
		return nil
	}
	if err := os.MkdirAll(a.HomeDir(), 0o700); err != nil {
		return err
	}
	fmt.Fprintf(opts.Stdout, "Starting Antigravity login for %s (isolated under %s)\n", a.ID(), a.HomeDir())
	args := append([]string{"login"}, opts.ExtraArgs...)
	if err := provider.RunInteractive(ctx, opts, a.HomeDir(), provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...), cli, args...); err != nil {
		return fmt.Errorf("agy login: %w", err)
	}
	return nil
}

func (p adapter) Doctor(ctx context.Context, a *account.Account) []provider.Check {
	var checks []provider.Check
	cli, cliChk, ok := provider.CheckCLI(ctx, a, p.ID(), "agy", envFor(a))
	checks = append(checks, cliChk)
	if !ok {
		return checks
	}
	env := provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...)

	lres, lerr := provider.Run(ctx, probeTimeout, workDir(a), env, cli, "login", "--status")
	if lerr != nil || lres.ExitCode != 0 {
		d := "not signed in"
		if lerr != nil {
			d = lerr.Error()
		} else if s := provider.Clean(lres.Stderr + "\n" + lres.Stdout); s != "" {
			d = provider.Tail(s, 200)
		}
		checks = append(checks, provider.Check{Name: "login", Detail: d})
		return checks
	}
	checks = append(checks, provider.Check{Name: "login", OK: true, Detail: provider.Clean(lres.Stdout)})

	alias := provider.Model(p, a)
	var (
		resolved string
		merr     error
		u        *window.Usage
		uerr     error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		resolved, merr = resolveModel(ctx, a, cli, alias, false)
	}()
	go func() {
		defer wg.Done()
		u, uerr = p.Probe(ctx, a)
	}()
	wg.Wait()

	if merr != nil {
		checks = append(checks, provider.Check{Name: "model", Detail: merr.Error()})
	} else {
		d := resolved
		if resolved != alias {
			d = alias + " -> " + resolved
		}
		checks = append(checks, provider.Check{Name: "model", OK: true, Detail: d})
	}
	if uerr != nil {
		checks = append(checks, provider.Check{Name: "usage", Detail: uerr.Error()})
	} else {
		checks = append(checks, provider.Check{
			Name:   "usage",
			OK:     true,
			Detail: fmt.Sprintf("%s %.1f%% used, resets %s", u.Session.Name, u.Session.UsedPercent, provider.FormatResetTime(u.Session.ResetsAt)),
		})
	}
	return checks
}
