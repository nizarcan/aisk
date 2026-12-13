// Package opencodego is the OpenCode Go subscription adapter.
//
// Usage comes from the OpenCode Go usage endpoint with a read-only OpenCode
// Console token that aisk stores in the account's secrets directory (the
// only credential aisk keeps itself). Pings run through the OpenCode CLI in
// an archived throwaway session that is deleted right after.
//
// Managed accounts isolate the CLI with XDG directories under the account
// home and --standalone (a private server instead of the shared background
// service); adopted accounts use the user's normal OpenCode setup.
package opencodego

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/fsutil"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/window"
)

const (
	defaultUsageURL = "https://opencode.ai/zen/go/v1/usage"
	pingTimeout     = 3 * time.Minute
	deleteTimeout   = time.Minute
	tokenFileName   = "usage-token"
)

type adapter struct{}

func init() { provider.Register(adapter{}) }

func (adapter) ID() string          { return "opencode-go" }
func (adapter) DisplayName() string { return "OpenCode Go" }

// DefaultModel resolves per ping to the cheapest usable model (models.go).
func (adapter) DefaultModel() string { return CheapestAlias }

func (adapter) Params() window.Params {
	return window.Params{Length: 5 * time.Hour, Grace: time.Minute, Slack: 5 * time.Minute}
}

// ConfirmAt: OpenCode Go reports exact (unrounded) window ends, so a
// projection has visibly moved after a few minutes.
func (adapter) ConfirmAt(pingAt time.Time) time.Time { return pingAt.Add(15 * time.Minute) }

func usageURL() string {
	if u := os.Getenv("AISK_OPENCODE_GO_USAGE_URL"); u != "" {
		return u
	}
	return defaultUsageURL
}

func tokenFile(a *account.Account) string { return filepath.Join(a.SecretsDir(), tokenFileName) }

func readToken(a *account.Account) (string, error) {
	raw, err := os.ReadFile(tokenFile(a))
	if err != nil {
		return "", fmt.Errorf("%w: no usage token at %s (run `aisk login -p opencode-go -n %s` again)", provider.ErrNotLoggedIn, tokenFile(a), a.Name)
	}
	t := strings.TrimSpace(string(raw))
	if t == "" {
		return "", fmt.Errorf("%w: empty usage token at %s", provider.ErrNotLoggedIn, tokenFile(a))
	}
	return t, nil
}

// cliArgs prefixes OpenCode arguments for the account (managed accounts run
// a private server).
func cliArgs(a *account.Account, args ...string) []string {
	if a.Adopted {
		return args
	}
	return append([]string{"--standalone"}, args...)
}

var managedDropEnv = []string{
	"OPENCODE_API_KEY",
	"OPENCODE_CONFIG",
	"OPENCODE_CONFIG_CONTENT",
	"OPENCODE_SERVER_PASSWORD",
}

func dropEnvFor(a *account.Account) []string {
	if !a.Adopted {
		return managedDropEnv
	}
	return nil
}

// envFor isolates a managed account's OpenCode data and configuration.
func envFor(a *account.Account) []string {
	if a.Adopted {
		if d := a.AdoptedDir(); d != "" {
			return xdgEnv(d)
		}
		return nil
	}
	return xdgEnv(a.HomeDir())
}

func xdgEnv(root string) []string {
	return []string{
		"XDG_DATA_HOME=" + filepath.Join(root, "data"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
		"XDG_STATE_HOME=" + filepath.Join(root, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(root, "cache"),
	}
}

type usageWindow struct {
	Status   string   `json:"status"`
	Percent  *float64 `json:"percent"`
	ResetsAt string   `json:"resetsAt"`
}

type usageResponse struct {
	Usage *struct {
		Rolling *usageWindow `json:"rolling"`
		Weekly  *usageWindow `json:"weekly"`
		Monthly *usageWindow `json:"monthly"`
	} `json:"usage"`
}

func convert(name string, u *usageWindow) window.Window {
	w := window.Window{Name: name}
	if u == nil {
		return w
	}
	w.ResetsAt = provider.ParseTime(u.ResetsAt)
	if u.Percent != nil {
		w.UsedPercent, w.HasUsed = *u.Percent, true
	}
	status := strings.ToLower(u.Status)
	w.Limited = strings.Contains(status, "limit") || (w.HasUsed && w.UsedPercent >= 100)
	return w
}

// LoginInfo: OpenCode Go uses a static API key and a static Console usage
// token; both last until revoked.
func (adapter) LoginInfo(a *account.Account) (*provider.LoginInfo, error) {
	if _, err := readToken(a); err != nil {
		return nil, err
	}
	return &provider.LoginInfo{Plan: "go", Note: "static API key and usage token (no expiry)"}, nil
}

func (adapter) Probe(ctx context.Context, a *account.Account) (*window.Usage, error) {
	tok, err := readToken(a)
	if err != nil {
		return nil, err
	}
	var resp usageResponse
	if err := provider.GetJSON(ctx, usageURL(), map[string]string{"Authorization": "Bearer " + tok}, &resp); err != nil {
		return nil, err
	}
	if resp.Usage == nil || resp.Usage.Rolling == nil {
		return nil, errors.New("usage endpoint: unexpected response shape (no usage.rolling)")
	}
	u := &window.Usage{Session: convert("rolling", resp.Usage.Rolling)}
	if resp.Usage.Weekly != nil {
		u.Others = append(u.Others, convert("weekly", resp.Usage.Weekly))
	}
	if resp.Usage.Monthly != nil {
		u.Others = append(u.Others, convert("monthly", resp.Usage.Monthly))
	}
	return u, nil
}

func sessionID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "ses_aisk" + hex.EncodeToString(b)
}

type event struct {
	Type  string          `json:"type"`
	Error json.RawMessage `json:"error"`
	Part  struct {
		Type string   `json:"type"`
		Text string   `json:"text"`
		Cost *float64 `json:"cost"`
	} `json:"part"`
}

// isNonModelError reports errors that retrying a different model cannot fix
// (authentication failures, revoked credentials, unreachable network).
func isNonModelError(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"unauthorized",
		"not logged in",
		"not authenticated",
		"invalid api key",
		"authentication failed",
		"forbidden",
		"connection refused",
		"no such host",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// Ping tries the account's model; with the "cheapest" alias it falls
// through to the next cheapest model when one is refused (for example by
// the workspace privacy setting).
func (p adapter) Ping(ctx context.Context, a *account.Account) (*provider.PingResult, error) {
	cli, err := provider.FindCLI(a, p.ID(), "opencode")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(a.WorkDir(), 0o700); err != nil {
		return nil, err
	}
	models, err := candidates(ctx, a, cli, provider.Model(p, a), true)
	if err != nil {
		return nil, err
	}
	var errs []string
	for _, m := range models {
		res, err := pingOnce(ctx, a, cli, m.ID)
		if err == nil {
			res.Model = m.ID
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		errs = append(errs, fmt.Sprintf("%s: %v", m.ID, err))
		if isNonModelError(err) {
			break
		}
	}
	invalidateAvailableModels(a, cli)
	return nil, errors.New(strings.Join(errs, "; "))
}

func pingOnce(ctx context.Context, a *account.Account, cli, model string) (*provider.PingResult, error) {
	env := provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...)
	id := sessionID()
	// Always remove the throwaway session, also after failures and timeouts.
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimeout)
		defer cancel()
		dres, derr := provider.Run(dctx, deleteTimeout, a.WorkDir(), env, cli, cliArgs(a, "session", "delete", id)...)
		if derr != nil {
			slog.Warn("opencode throwaway session cleanup failed", "account", a.ID(), "session", id, "err", derr)
		} else if dres.ExitCode != 0 {
			slog.Warn("opencode throwaway session cleanup exited non-zero", "account", a.ID(), "session", id,
				"exit", dres.ExitCode, "detail", provider.Tail(provider.Clean(dres.Stderr), 200))
		}
	}()

	start := time.Now()
	res, err := provider.Run(ctx, pingTimeout, a.WorkDir(), env, cli, cliArgs(a,
		"run",
		"--session", id,
		"--archived",
		"--format", "json",
		"--title", "aisk",
		"-m", model,
		"hi",
	)...)
	if err != nil {
		return nil, err
	}

	var reply strings.Builder
	var cost *float64
	var errMsg string
	sc := bufio.NewScanner(strings.NewReader(res.Stdout))
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		var ev event
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch {
		case ev.Type == "text":
			reply.WriteString(ev.Part.Text)
		case ev.Type == "step_finish" && ev.Part.Cost != nil:
			if cost == nil {
				c := *ev.Part.Cost
				cost = &c
			} else {
				*cost += *ev.Part.Cost
			}
		case ev.Type == "error" || len(ev.Error) > 0:
			errMsg = provider.Clean(string(ev.Error))
		}
	}
	if serr := sc.Err(); serr != nil && errMsg == "" {
		errMsg = "reading output: " + serr.Error()
	}
	if res.ExitCode != 0 || errMsg != "" || reply.Len() == 0 {
		detail := errMsg
		if detail == "" {
			detail = provider.Clean(res.Stderr)
		}
		if detail == "" {
			detail = "no reply"
		}
		return nil, fmt.Errorf("opencode exited %d: %s", res.ExitCode, provider.Tail(detail, 300))
	}
	return &provider.PingResult{
		Reply:    provider.Tail(strings.TrimSpace(reply.String()), 200),
		CostUSD:  cost,
		Duration: time.Since(start),
	}, nil
}

func (p adapter) Login(ctx context.Context, a *account.Account, opts provider.LoginOptions) error {
	if !a.Adopted {
		cli, err := provider.FindCLI(a, p.ID(), "opencode")
		if err != nil {
			return err
		}
		fmt.Fprintf(opts.Stdout, "Starting OpenCode login for %s (isolated under %s)\n", a.ID(), a.HomeDir())
		env := provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...)
		if err := provider.RunInteractive(ctx, opts, a.HomeDir(), env, cli, cliArgs(a, append([]string{"auth", "login", "opencode-go"}, opts.ExtraArgs...)...)...); err != nil {
			return fmt.Errorf("opencode auth login: %w", err)
		}
	}
	tok := strings.TrimSpace(opts.UsageToken)
	if tok == "" {
		fmt.Fprintln(opts.Stdout, "aisk needs a read-only OpenCode Console token to read the Go usage windows.")
		var err error
		tok, err = provider.PromptSecret(opts, "Usage token")
		if err != nil {
			return err
		}
	}
	if tok == "" {
		if _, err := readToken(a); err == nil {
			fmt.Fprintln(opts.Stdout, "Keeping the existing usage token.")
			return nil
		}
		return errors.New("a usage token is required")
	}
	if err := os.MkdirAll(a.SecretsDir(), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(tokenFile(a), []byte(tok+"\n"), 0o600)
}

func (p adapter) Doctor(ctx context.Context, a *account.Account) []provider.Check {
	var checks []provider.Check
	cli, cliChk, ok := provider.CheckCLI(ctx, a, p.ID(), "opencode", envFor(a))
	checks = append(checks, cliChk)
	if ok {
		lres, lerr := provider.Run(ctx, time.Minute, os.TempDir(), provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...), cli, cliArgs(a, "auth", "list")...)
		found := lerr == nil && strings.Contains(provider.Clean(lres.Stdout), "OpenCode Go")
		d := "OpenCode Go credential present"
		if !found {
			d = "no OpenCode Go credential in `opencode auth list`"
		}
		checks = append(checks, provider.Check{Name: "login", OK: found, Detail: d})
		alias := provider.Model(p, a)
		if models, merr := candidates(ctx, a, cli, alias, false); merr != nil {
			checks = append(checks, provider.Check{Name: "model", Detail: merr.Error()})
		} else {
			var names []string
			for _, m := range models {
				if m.Input > 0 {
					names = append(names, fmt.Sprintf("%s ($%.2f/$%.2f per 1M, ~$%.5f/ping)", m.ID, m.Input, m.Output, m.PingCost()))
				} else {
					names = append(names, m.ID)
				}
			}
			d := strings.Join(names, ", then ")
			if alias == CheapestAlias {
				d = "cheapest -> " + d
			}
			checks = append(checks, provider.Check{Name: "model", OK: true, Detail: d})
		}
	}
	if _, err := readToken(a); err != nil {
		checks = append(checks, provider.Check{Name: "usage token", Detail: err.Error()})
		return checks
	}
	u, err := p.Probe(ctx, a)
	if err != nil {
		checks = append(checks, provider.Check{Name: "usage", Detail: err.Error()})
	} else {
		checks = append(checks, provider.Check{Name: "usage", OK: true,
			Detail: fmt.Sprintf("rolling %.0f%% used, resets %s", u.Session.UsedPercent, provider.FormatResetTime(u.Session.ResetsAt))})
	}
	return checks
}
