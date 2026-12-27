package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/alert"
	"github.com/nizarcan/aisk/internal/engine"
	"github.com/nizarcan/aisk/internal/httpapi"
	"github.com/nizarcan/aisk/internal/live"
	"github.com/nizarcan/aisk/internal/metrics"
	"github.com/nizarcan/aisk/internal/paths"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/state"
	"github.com/nizarcan/aisk/internal/window"
)

func (a *app) writeJSON(v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = a.stdout.Write(append(raw, '\n'))
	return err
}

func (a *app) listAccounts() ([]*account.Account, error) {
	accts, loadErrs, err := account.ListPartial()
	if err != nil {
		return nil, err
	}
	for _, le := range loadErrs {
		fmt.Fprintf(a.stderr, "aisk: warning: skipping corrupt account %s: %v\n", le.Dir, le.Err)
	}
	return accts, nil
}

func (a *app) loadState(acct *account.Account) *state.State {
	st, err := state.Load(acct)
	if err != nil {
		fmt.Fprintf(a.stderr, "aisk: warning: %s state: %v\n", acct.ID(), err)
	}
	if st == nil {
		return &state.State{}
	}
	return st
}

func (a *app) login(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	prov := fs.String("p", "", "provider")
	fs.StringVar(prov, "provider", "", "provider")
	name := fs.String("n", "", "account name")
	fs.StringVar(name, "name", "", "account name")
	adopt := fs.Bool("adopt", false, "use the CLI's existing login instead of a separate one")
	configDir := fs.String("config-dir", "", "adopted CLI configuration directory")
	model := fs.String("model", "", "ping model")
	cli := fs.String("cli", "", "provider CLI path")
	tokenFile := fs.String("usage-token-file", "", "read the usage token from this file")
	var extra []string
	for i, arg := range args {
		if arg == "--" {
			args, extra = args[:i], args[i+1:]
			break
		}
	}
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 1 && *prov == "" && *name == "" {
		if p, n, perr := account.ParseID(pos[0]); perr == nil {
			*prov, *name = p, n
		}
	} else if len(pos) > 0 {
		return usagef("login: unexpected arguments %v", pos)
	}
	if *prov == "" || *name == "" {
		return usagef("login needs -p <provider> and -n <name>")
	}
	p, err := provider.Get(*prov)
	if err != nil {
		return err
	}
	if !account.ValidName(*name) {
		return fmt.Errorf("invalid name %q: use lowercase letters, digits, '-' and '_' (max 32)", *name)
	}
	if *configDir != "" {
		*adopt = true
	}

	acct, err := account.Get(*prov + ":" + *name)
	isNew := errors.Is(err, account.ErrNotFound)
	switch {
	case isNew:
		acct = &account.Account{Provider: *prov, Name: *name, Adopted: *adopt, ConfigDir: *configDir, CreatedAt: time.Now().UTC()}
	case err != nil:
		return err
	default:
		if acct.Adopted != *adopt && (*adopt || *configDir != "") {
			return fmt.Errorf("%s already exists as a %s account; remove it first to switch", acct.ID(), mode(acct))
		}
		fmt.Fprintf(a.stdout, "Re-running login for existing account %s\n", acct.ID())
	}
	if *model != "" {
		acct.Model = *model
	}
	if *cli != "" {
		acct.CLI = paths.Expand(*cli)
	}
	// A new account's metadata is written only after the login succeeds, so
	// a running daemon never picks up a half-finished account.
	if err := acct.EnsureDirs(); err != nil {
		return err
	}
	if !isNew {
		if err := acct.Save(); err != nil {
			return err
		}
	}

	opts := provider.LoginOptions{Stdin: a.stdin, Stdout: a.stdout, Stderr: a.stderr, ExtraArgs: extra}
	if *tokenFile != "" {
		raw, err := os.ReadFile(paths.Expand(*tokenFile))
		if err != nil {
			return err
		}
		opts.UsageToken = strings.TrimSpace(string(raw))
	}
	if err := p.Login(ctx, acct, opts); err != nil {
		if isNew {
			if m, ok := p.(provider.LoginMover); ok {
				_ = m.DropLogin(acct)
			}
			_ = account.Remove(acct, true)
		}
		return err
	}
	if isNew {
		if err := acct.Save(); err != nil {
			if m, ok := p.(provider.LoginMover); ok {
				_ = m.DropLogin(acct)
			}
			_ = account.Remove(acct, true)
			return err
		}
	}
	engine.Notify(paths.StateDir(), "scan")
	fmt.Fprintf(a.stdout, "\nAccount %s ready (%s, model %s).\n", acct.ID(), mode(acct), provider.Model(p, acct))
	for _, c := range p.Doctor(ctx, acct) {
		printCheck(a, c)
	}
	return nil
}

func mode(a *account.Account) string {
	if !a.Adopted {
		return "managed"
	}
	if a.ConfigDir != "" {
		return "adopted " + a.ConfigDir
	}
	return "adopted"
}

func printCheck(a *app, c provider.Check) {
	mark := "ok  "
	if !c.OK {
		mark = "FAIL"
	}
	fmt.Fprintf(a.stdout, "  [%s] %-12s %s\n", mark, c.Name, c.Detail)
}

type accountRowJSON struct {
	ID        string    `json:"id"`
	Provider  string    `json:"provider"`
	Name      string    `json:"name"`
	Mode      string    `json:"mode"`
	Adopted   bool      `json:"adopted"`
	Model     string    `json:"model"`
	Paused    bool      `json:"paused"`
	State     string    `json:"state"`
	NextCheck time.Time `json:"next_check,omitzero"`
	NextPing  time.Time `json:"next_ping,omitzero"`
}

func (a *app) accounts(args []string) error {
	fs := flag.NewFlagSet("accounts", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("accounts takes no positional arguments")
	}
	accts, err := a.listAccounts()
	if err != nil {
		return err
	}
	if *asJSON {
		rows := make([]accountRowJSON, 0, len(accts))
		for _, acct := range accts {
			p, perr := provider.Get(acct.Provider)
			model := acct.Model
			if perr == nil {
				model = provider.Model(p, acct)
			}
			st := a.loadState(acct)
			paused := state.Paused(acct)
			reason := st.Reason
			if paused {
				reason = state.ReasonPaused
			}
			rows = append(rows, accountRowJSON{
				ID: acct.ID(), Provider: acct.Provider, Name: acct.Name,
				Mode: mode(acct), Adopted: acct.Adopted, Model: model,
				Paused: paused, State: reason, NextCheck: st.NextCheck, NextPing: st.NextPing,
			})
		}
		return a.writeJSON(rows)
	}
	if len(accts) == 0 {
		fmt.Fprintln(a.stdout, "No accounts. Add one with: aisk login -p <provider> -n <name>")
		return nil
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ACCOUNT\tMODE\tMODEL\tSTATE\tNEXT CHECK")
	for _, acct := range accts {
		p, err := provider.Get(acct.Provider)
		model := acct.Model
		if err == nil {
			model = provider.Model(p, acct)
		}
		st := a.loadState(acct)
		reason, next := "-", "-"
		if st.Reason != "" {
			reason = st.Reason
		}
		if state.Paused(acct) {
			reason = state.ReasonPaused
		}
		if !st.NextCheck.IsZero() {
			next = fmtWhen(st.NextCheck)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", acct.ID(), mode(acct), model, reason, next)
	}
	return tw.Flush()
}

func (a *app) resolve(ids []string) ([]*account.Account, error) {
	if len(ids) == 0 {
		return a.listAccounts()
	}
	var out []*account.Account
	for _, id := range ids {
		acct, err := account.Get(id)
		if err != nil {
			return nil, err
		}
		out = append(out, acct)
	}
	return out, nil
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05 UTC")
}

func fmtWhen(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Until(t)
	rel := "in " + human(d)
	if d < 0 {
		rel = human(-d) + " ago"
	}
	return fmt.Sprintf("%s (%s)", t.UTC().Format("2006-01-02 15:04 UTC"), rel)
}

func human(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
	case d >= time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
}

type probeResult struct {
	usage *window.Usage
	err   error
}

type statusEntryJSON struct {
	ID            string          `json:"id"`
	Provider      string          `json:"provider"`
	Name          string          `json:"name"`
	Mode          string          `json:"mode"`
	Model         string          `json:"model"`
	Paused        bool            `json:"paused"`
	State         string          `json:"state"`
	WindowEnds    time.Time       `json:"window_resets_at,omitzero"`
	Confirmed     bool            `json:"window_confirmed"`
	NextCheck     time.Time       `json:"next_check,omitzero"`
	NextPing      time.Time       `json:"next_ping,omitzero"`
	Login         string          `json:"login,omitempty"`
	UsageError    string          `json:"usage_error,omitempty"`
	TokenExpired  bool            `json:"token_expired,omitempty"`
	Windows       []window.Window `json:"windows,omitempty"`
	Decision      string          `json:"decision,omitempty"`
	LastPing      time.Time       `json:"last_ping,omitzero"`
	LastPingOK    *bool           `json:"last_ping_ok,omitempty"`
	LastPingReply string          `json:"last_ping_detail,omitempty"`
}

func (a *app) status(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	noProbe := fs.Bool("no-probe", false, "show stored state only, without querying usage endpoints")
	asJSON := fs.Bool("json", false, "output JSON")
	ids, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	accts, err := a.resolve(ids)
	if err != nil {
		return err
	}
	if len(accts) == 0 {
		if *asJSON {
			return a.writeJSON([]statusEntryJSON{})
		}
		fmt.Fprintln(a.stdout, "No accounts. Add one with: aisk login -p <provider> -n <name>")
		return nil
	}
	results := make([]probeResult, len(accts))
	if !*noProbe {
		var wg sync.WaitGroup
		for i, acct := range accts {
			p, err := provider.Get(acct.Provider)
			if err != nil {
				results[i].err = err
				continue
			}
			wg.Add(1)
			go func(i int, acct *account.Account, p provider.Provider) {
				defer wg.Done()
				pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				results[i].usage, _, results[i].err = provider.ProbeFresh(pctx, p, acct)
			}(i, acct, p)
		}
		wg.Wait()
	}
	if *asJSON {
		entries := make([]statusEntryJSON, 0, len(accts))
		for i, acct := range accts {
			entries = append(entries, a.buildStatusJSON(acct, results[i], *noProbe))
		}
		return a.writeJSON(entries)
	}
	for i, acct := range accts {
		if i > 0 {
			fmt.Fprintln(a.stdout)
		}
		a.printStatus(acct, results[i], *noProbe)
	}
	return nil
}

func (a *app) buildStatusJSON(acct *account.Account, pr probeResult, noProbe bool) statusEntryJSON {
	p, perr := provider.Get(acct.Provider)
	model := acct.Model
	if perr == nil {
		model = provider.Model(p, acct)
	}
	st := a.loadState(acct)
	paused := state.Paused(acct)
	reason := st.Reason
	if paused {
		reason = state.ReasonPaused
	}
	entry := statusEntryJSON{
		ID:         acct.ID(),
		Provider:   acct.Provider,
		Name:       acct.Name,
		Mode:       mode(acct),
		Model:      model,
		Paused:     paused,
		State:      reason,
		WindowEnds: st.WindowResetsAt,
		Confirmed:  st.WindowConfirmed,
		NextCheck:  st.NextCheck,
		NextPing:   st.NextPing,
	}
	if perr == nil {
		entry.Login = describeLogin(p, acct)
	}
	if st.PingKnown {
		ok := st.PingOK
		entry.LastPing = st.LastPing
		entry.LastPingOK = &ok
		entry.LastPingReply = st.PingDetail
	}
	if !noProbe {
		switch {
		case errors.Is(pr.err, provider.ErrAuthExpired):
			entry.TokenExpired = true
			entry.UsageError = provider.ExpiredDetail(pr.err)
		case pr.err != nil:
			entry.UsageError = pr.err.Error()
		case pr.usage != nil:
			for w := range pr.usage.All() {
				entry.Windows = append(entry.Windows, w)
			}
			if perr == nil && st.Pending == nil {
				entry.Decision = window.Decide(pr.usage.Session, time.Now(), p.Params()).String()
			}
		}
	}
	return entry
}

func (a *app) printStatus(acct *account.Account, pr probeResult, noProbe bool) {
	p, perr := provider.Get(acct.Provider)
	model := acct.Model
	name := acct.Provider
	if perr == nil {
		model, name = provider.Model(p, acct), p.DisplayName()
	}
	st := a.loadState(acct)
	fmt.Fprintf(a.stdout, "%s  (%s, %s, model %s)\n", acct.ID(), name, mode(acct), model)
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	switch {
	case noProbe:
	case errors.Is(pr.err, provider.ErrAuthExpired):
		fmt.Fprintf(tw, "  usage\t%s\n", provider.ExpiredDetail(pr.err))
	case pr.err != nil:
		fmt.Fprintf(tw, "  usage\tFAILED: %v\n", pr.err)
	default:
		for w := range pr.usage.All() {
			used := "-"
			if w.HasUsed {
				used = fmt.Sprintf("%.1f%% used", w.UsedPercent)
			}
			extra := ""
			if w.Name == pr.usage.Session.Name {
				extra = "  <- session window"
			}
			if w.Limited {
				extra += "  LIMITED"
			}
			fmt.Fprintf(tw, "  %s\t%s\tresets %s%s\n", w.Name, used, fmtWhen(w.ResetsAt), extra)
		}
		// While a ping awaits confirmation the raw verdict is misleading.
		if perr == nil && st.Pending == nil {
			d := window.Decide(pr.usage.Session, time.Now(), p.Params())
			fmt.Fprintf(tw, "  now\t%s\n", d)
		}
	}
	reason := st.Reason
	if state.Paused(acct) {
		reason = "paused (aisk resume " + acct.ID() + ")"
	}
	if reason == "" {
		reason = "-"
	}
	confirmed := "unconfirmed"
	if st.WindowConfirmed {
		confirmed = "confirmed"
	}
	fmt.Fprintf(tw, "  state\t%s; window %s, ends %s\n", reason, confirmed, fmtTime(st.WindowResetsAt))
	if st.Pending != nil {
		fmt.Fprintf(tw, "  confirming\tre-check %s\n", fmtWhen(st.Pending.CheckAt))
	}
	fmt.Fprintf(tw, "  next check\t%s\n", fmtWhen(st.NextCheck))
	if !st.NextPing.IsZero() && !st.NextPing.Equal(st.NextCheck) {
		fmt.Fprintf(tw, "  next ping\t%s\n", fmtWhen(st.NextPing))
	}
	if perr == nil {
		fmt.Fprintf(tw, "  login\t%s\n", describeLogin(p, acct))
	}
	if st.PingKnown {
		outcome := "ok"
		if !st.PingOK {
			outcome = "FAILED"
		}
		detail := st.PingDetail
		if st.PingCostUSD != nil {
			detail += fmt.Sprintf(" ($%.6f api-equivalent)", *st.PingCostUSD)
		}
		fmt.Fprintf(tw, "  last ping\t%s %s: %s\n", fmtTime(st.LastPing), outcome, detail)
	} else {
		fmt.Fprintf(tw, "  last ping\tnever\n")
	}
	if st.ProbeKnown && !st.ProbeOK {
		fmt.Fprintf(tw, "  last error\t%s (%d failures)\n", st.ProbeError, st.ProbeFailures)
	}
	tw.Flush()
}

func describeLogin(p provider.Provider, acct *account.Account) string {
	info, err := p.LoginInfo(acct)
	if err != nil {
		return "unreadable: " + err.Error()
	}
	parts := []string{}
	if info.Plan != "" {
		parts = append(parts, "plan "+info.Plan)
	}
	if !info.LoginExpiresAt.IsZero() {
		parts = append(parts, "expires "+fmtWhen(info.LoginExpiresAt))
	} else if info.Note != "" {
		parts = append(parts, info.Note)
	}
	if !info.SubscriptionUntil.IsZero() {
		parts = append(parts, "subscription paid through "+info.SubscriptionUntil.UTC().Format("2006-01-02"))
	}
	return strings.Join(parts, "; ")
}

func loginCheck(p provider.Provider, acct *account.Account) provider.Check {
	info, err := p.LoginInfo(acct)
	if err != nil {
		return provider.Check{Name: "login expiry", Detail: err.Error()}
	}
	if info.LoginExpiresAt.IsZero() {
		return provider.Check{Name: "login expiry", OK: true, Detail: info.Note}
	}
	left := time.Until(info.LoginExpiresAt)
	detail := "expires " + fmtWhen(info.LoginExpiresAt)
	if left < provider.LoginWarnBefore {
		detail += "; log in again soon"
	}
	return provider.Check{Name: "login expiry", OK: left >= provider.LoginWarnBefore, Detail: detail}
}

func (a *app) ping(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ping", flag.ContinueOnError)
	force := fs.Bool("force", false, "ping even while a window is running")
	dryRun := fs.Bool("dry-run", false, "check usage and report whether a ping would run, without pinging")
	ids, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return usagef("ping needs exactly one account")
	}
	acct, err := account.Get(ids[0])
	if err != nil {
		return err
	}
	p, err := provider.Get(acct.Provider)
	if err != nil {
		return err
	}
	if *dryRun {
		return a.dryRunPing(ctx, acct, p, *force)
	}
	eng := engine.New(engine.Options{
		MaxPingsPerWindow: a.cfg.Engine.MaxPingsPerWindow,
		ActiveHours:       a.cfg.Engine.ActiveHours,
		Logger:            newLogger(a.cfg, a.stderr, true),
	})
	res, err := eng.Step(ctx, acct, p, *force)
	if err != nil {
		return err
	}
	engine.Notify(paths.StateDir(), "wake "+acct.ID())
	fmt.Fprintln(a.stdout)
	a.printStatus(acct, probeResult{}, true)
	if res.Pinged && res.PingErr != nil {
		return fmt.Errorf("ping failed: %w", res.PingErr)
	}
	return nil
}

func (a *app) dryRunPing(ctx context.Context, acct *account.Account, p provider.Provider, force bool) error {
	now := time.Now()
	if state.Paused(acct) && !force {
		fmt.Fprintf(a.stdout, "%s: would skip (paused; use --force to override)\n", acct.ID())
		return nil
	}
	u, _, err := provider.ProbeFresh(ctx, p, acct)
	if err != nil {
		if errors.Is(err, provider.ErrAuthExpired) {
			fmt.Fprintf(a.stdout, "%s: %s\n", acct.ID(), provider.ExpiredDetail(err))
			return nil
		}
		return err
	}
	dec := window.Decide(u.Session, now, p.Params())
	if !dec.Due && !force {
		fmt.Fprintf(a.stdout, "%s: would sleep (%s; next check %s)\n", acct.ID(), dec, fmtWhen(dec.NextAt))
		return nil
	}
	if !force {
		pol := a.cfg.Engine.ActiveHours
		if acct.ActiveHours != nil {
			pol = *acct.ActiveHours
		}
		if pol.Enabled() {
			if allowed, nextAt, perr := pol.NextAllowed(now); perr == nil && !allowed {
				fmt.Fprintf(a.stdout, "%s: would skip (outside active hours; next allowed %s)\n", acct.ID(), fmtWhen(nextAt))
				return nil
			}
		}
	}
	fmt.Fprintf(a.stdout, "%s: would ping with model %s (reason: %s)\n", acct.ID(), provider.Model(p, acct), dec.Reason)
	return nil
}

func (a *app) pause(args []string, on bool) error {
	if len(args) != 1 {
		return usagef("pause/resume need exactly one account")
	}
	acct, err := account.Get(args[0])
	if err != nil {
		return err
	}
	if err := os.MkdirAll(acct.StateDir(), 0o700); err != nil {
		return err
	}
	if on {
		if err := os.WriteFile(state.PausedFile(acct), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
			return err
		}
		engine.Notify(paths.StateDir(), "wake "+acct.ID())
		fmt.Fprintf(a.stdout, "%s paused\n", acct.ID())
		return nil
	}
	if err := os.Remove(state.PausedFile(acct)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	engine.Notify(paths.StateDir(), "wake "+acct.ID())
	fmt.Fprintf(a.stdout, "%s resumed\n", acct.ID())
	return nil
}

func (a *app) remove(args []string) error {
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	purge := fs.Bool("purge", false, "also delete the managed login, secrets and state")
	ids, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return usagef("remove needs exactly one account")
	}
	acct, err := account.Get(ids[0])
	if err != nil {
		return err
	}
	// Wait for any running check/ping cycle to finish before removing or purging.
	if lock, lerr := state.LockAccount(acct); lerr == nil {
		defer lock.Unlock()
	}
	if err := account.Remove(acct, *purge); err != nil {
		return err
	}
	if *purge {
		if p, err := provider.Get(acct.Provider); err == nil {
			if m, ok := p.(provider.LoginMover); ok {
				if err := m.DropLogin(acct); err != nil {
					fmt.Fprintf(a.stderr, "aisk: %s: %v\n", acct.ID(), err)
				}
			}
		}
		fmt.Fprintf(a.stdout, "%s removed; its managed login, secrets and state were deleted\n", acct.ID())
	} else {
		fmt.Fprintf(a.stdout, "%s removed (login and state kept in %s; use --purge to delete)\n", acct.ID(), acct.Dir())
	}
	engine.Notify(paths.StateDir(), "scan")
	return nil
}

// rename moves an account to a new name within its provider, keeping its
// login, secrets, state and pause flag.
func (a *app) rename(args []string) error {
	if len(args) != 2 {
		return usagef("rename needs an account and a new name (aisk rename claude:old new)")
	}
	acct, err := account.Get(args[0])
	if err != nil {
		return err
	}
	newName := args[1]
	if p, n, ok := strings.Cut(newName, ":"); ok {
		if p != acct.Provider {
			return fmt.Errorf("rename keeps the provider: %s cannot become %s", acct.ID(), newName)
		}
		newName = n
	}
	p, err := provider.Get(acct.Provider)
	if err != nil {
		return err
	}

	// Wait for a running check or ping to finish; the lock moves with the
	// state directory.
	lock, err := state.LockAccount(acct)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	// Check the new name before copying anything, so a leftover login
	// under that name is never overwritten.
	target, err := account.MoveTarget(acct, newName)
	if err != nil {
		return err
	}
	mover, _ := p.(provider.LoginMover)
	copied := false
	if mover != nil {
		if copied, err = mover.CopyLogin(acct, target); err != nil {
			return fmt.Errorf("moving the login: %w", err)
		}
	}
	moved, err := account.Move(acct, newName)
	if err != nil {
		if copied {
			mover.DropLogin(target)
		}
		return err
	}
	if copied {
		if err := mover.DropLogin(acct); err != nil {
			fmt.Fprintf(a.stderr, "aisk: removing the old login of %s: %v\n", acct.ID(), err)
		}
	}
	engine.Notify(paths.StateDir(), "scan")
	fmt.Fprintf(a.stdout, "%s renamed to %s\n", acct.ID(), moved.ID())
	return nil
}

type doctorAccountJSON struct {
	ID     string           `json:"id"`
	Mode   string           `json:"mode"`
	OK     bool             `json:"ok"`
	Checks []provider.Check `json:"checks"`
}

func (a *app) doctor(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	ids, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	accts, err := a.resolve(ids)
	if err != nil {
		return err
	}
	report := make([]doctorAccountJSON, len(accts))
	var wg sync.WaitGroup
	for i, acct := range accts {
		wg.Add(1)
		go func(i int, acct *account.Account) {
			defer wg.Done()
			var checks []provider.Check
			p, err := provider.Get(acct.Provider)
			if err != nil {
				checks = []provider.Check{{Name: "provider", Detail: err.Error()}}
			} else {
				checks = append(p.Doctor(ctx, acct), loginCheck(p, acct))
			}
			acctOK := true
			for _, c := range checks {
				if !c.OK {
					acctOK = false
				}
			}
			report[i] = doctorAccountJSON{ID: acct.ID(), Mode: mode(acct), OK: acctOK, Checks: checks}
		}(i, acct)
	}
	wg.Wait()

	failed := false
	for _, r := range report {
		if !r.OK {
			failed = true
		}
	}
	if *asJSON {
		if err := a.writeJSON(report); err != nil {
			return err
		}
	} else {
		for i, r := range report {
			if i > 0 {
				fmt.Fprintln(a.stdout)
			}
			fmt.Fprintf(a.stdout, "%s (%s)\n", r.ID, r.Mode)
			for _, c := range r.Checks {
				printCheck(a, c)
			}
		}
	}
	if failed {
		return errors.New("some checks failed")
	}
	return nil
}

// httpSettings resolves the HTTP server settings of `aisk run` from flags and
// config. ok is false when the server stays off (plain `aisk run`).
type httpSettings struct {
	addr, host string
	live       bool
	legacy     bool // enabled by the deprecated [metrics] listen
}

func (a *app) parseRun(args []string) (httpSettings, bool, error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfg := a.cfg.HTTP
	enable := fs.Bool("http", false, "serve health, status and metrics over HTTP")
	var port int
	fs.IntVar(&port, "p", cfg.Port, "HTTP port (implies --http)")
	fs.IntVar(&port, "port", cfg.Port, "HTTP port (implies --http)")
	host := fs.String("host", cfg.Host, "HTTP bind address (implies --http)")
	live := fs.Bool("live-usage", cfg.LiveUsage, "serve /usage, read live from the providers per request (implies --http)")
	pos, err := a.parse(fs, args)
	if err != nil {
		return httpSettings{}, false, err
	}
	if len(pos) > 0 {
		return httpSettings{}, false, usagef("run takes no positional arguments")
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if port <= 0 || port > 65535 {
		return httpSettings{}, false, usagef("run: port must be 1-65535")
	}
	hs := httpSettings{addr: net.JoinHostPort(*host, strconv.Itoa(port)), host: *host, live: *live}
	switch {
	case set["http"] && !*enable: // --http=false overrides [http] enabled
		return hs, false, nil
	case *enable || set["p"] || set["port"] || set["host"] || set["live-usage"] || cfg.Enabled:
		return hs, true, nil
	case a.cfg.Metrics.Listen != "":
		h, _, _ := net.SplitHostPort(a.cfg.Metrics.Listen)
		return httpSettings{addr: a.cfg.Metrics.Listen, host: h, live: *live, legacy: true}, true, nil
	}
	return hs, false, nil
}

func (a *app) daemon(ctx context.Context, args []string) error {
	hs, serveHTTP, err := a.parseRun(args)
	if err != nil {
		return err
	}
	log := newLogger(a.cfg, a.stderr, false)
	layout := paths.Resolve()
	lock, err := engine.DaemonLock(layout.StateDir)
	if err != nil {
		return fmt.Errorf("another aisk daemon is running for %s: %w", layout.StateDir, err)
	}
	defer lock.Unlock()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	// Coalesce textfile updates onto a dedicated background writer so HTTP
	// /usage responses and Step cycles never block on textfile disk I/O.
	textfileDirty := make(chan struct{}, 1)
	triggerTextfile := func() {
		if a.cfg.Metrics.Textfile == "" {
			return
		}
		select {
		case textfileDirty <- struct{}{}:
		default:
		}
	}

	var eng *engine.Engine
	reader := live.NewReader(runCtx, live.Options{
		Timeout: a.cfg.HTTP.ProbeTimeout.Duration,
		Observe: func(id string, r live.Result) {
			if r.Refreshed {
				log.Info("access token was expired; renewed it", "account", id, "via", "live read")
			}
			if r.Err == nil {
				eng.ObserveUsage(id, r.Usage, r.At)
			}
		},
	})
	eng = engine.New(engine.Options{
		MaxPingsPerWindow: a.cfg.Engine.MaxPingsPerWindow,
		MaxJitter:         a.cfg.Engine.Jitter.Duration,
		ActiveHours:       a.cfg.Engine.ActiveHours,
		Logger:            log,
		OnUpdate:          triggerTextfile,
		OnForget: func(id string) {
			reader.Evict(id)
			triggerTextfile()
		},
	})
	httpAddr := ""
	if serveHTTP {
		httpAddr = hs.addr
	}
	log.Info("aisk starting", "version", version, "data", layout.DataDir, "state", layout.StateDir,
		"http", httpAddr, "live_usage", serveHTTP && hs.live, "metrics_textfile", a.cfg.Metrics.Textfile,
		"alert_accounts", len(a.cfg.Alerts.Accounts))

	var wg sync.WaitGroup
	errCh := make(chan error, 1)

	var alerts *alert.Monitor
	if len(a.cfg.Alerts.Accounts) > 0 {
		alerts = alert.NewMonitor(alert.Options{
			Rules:    a.cfg.Alerts.Accounts,
			Interval: a.cfg.Alerts.Interval.Duration,
			Reader:   reader,
			Send:     alert.Webhook(a.cfg.Alerts.WebhookURL),
			Logger:   log,
		})
	}

	if serveHTTP {
		if hs.legacy {
			log.Warn("[metrics] listen is deprecated; use `aisk run --http -p PORT` or [http] enabled = true")
		}
		loopback := httpapi.IsLoopback(hs.host)
		if hs.live && !loopback && a.cfg.HTTP.AuthToken == "" {
			log.Warn("live usage is served on a non-loopback address without authentication; every request to /usage queries the providers with your logins",
				"addr", hs.addr)
		}
		// Bind before starting: a configured server that cannot listen is
		// a startup error, not a silent log line.
		ln, err := net.Listen("tcp", hs.addr)
		if err != nil {
			return fmt.Errorf("http: %w", err)
		}
		httpOpts := httpapi.Options{
			Engine:       eng,
			Alerts:       alerts,
			Version:      version,
			MinInterval:  a.cfg.HTTP.MinInterval.Duration,
			AuthToken:    a.cfg.HTTP.AuthToken,
			LoopbackOnly: loopback && a.cfg.HTTP.AuthToken == "",
		}
		if hs.live {
			httpOpts.Live = reader
		}
		srv := httpapi.New(httpOpts)
		log.Info("http listening", "addr", ln.Addr().String(), "live_usage", hs.live)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := httpapi.Serve(runCtx, ln, srv.Handler()); err != nil {
				log.Error("http server failed", "addr", hs.addr, "err", err)
				select {
				case errCh <- fmt.Errorf("http server: %w", err):
				default:
				}
				cancelRun()
			}
		}()
	}

	if alerts != nil {
		wg.Go(func() { alerts.Run(runCtx) })
	}

	// Instant CLI wakeup socket + SIGHUP rescan trigger.
	wg.Add(1)
	go func() {
		defer wg.Done()
		eng.ServeControl(runCtx, layout.StateDir)
	}()

	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	defer signal.Stop(hupCh)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-hupCh:
				log.Info("received SIGHUP; rescanning accounts")
				eng.TriggerScan()
			}
		}
	}()

	// Periodic login lifetime refresh & coalesced Prometheus textfile writer.
	wg.Add(1)
	go func() {
		defer wg.Done()
		lastWritten := ""
		writeTextfile := func() {
			path := a.cfg.Metrics.Textfile
			if path == "" {
				return
			}
			rendered := metrics.Render(eng, alerts, version)
			if rendered == lastWritten {
				return
			}
			if err := metrics.WriteTextfile(path, rendered); err != nil {
				log.Error("metrics textfile write failed", "path", path, "err", err)
				return
			}
			lastWritten = rendered
		}
		t := time.NewTicker(a.cfg.Metrics.Interval.Duration)
		defer t.Stop()
		for {
			select {
			case <-runCtx.Done():
				writeTextfile()
				return
			case <-textfileDirty:
				writeTextfile()
			case <-t.C:
				eng.RefreshLogins()
				writeTextfile()
			}
		}
	}()

	runErr := eng.Run(runCtx)
	cancelRun()
	wg.Wait()
	select {
	case srvErr := <-errCh:
		if runErr == nil {
			runErr = srvErr
		}
	default:
	}
	log.Info("aisk stopped")
	return runErr
}
