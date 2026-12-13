package engine

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/state"
	"github.com/nizarcan/aisk/internal/window"
)

// fake simulates a provider whose window is anchored by pings.
type fake struct {
	t       *testing.T
	clock   *time.Time
	resets  time.Time // current anchored window end; zero = none
	used    float64
	anchors bool // whether a ping anchors a window
	probeFn func() (*window.Usage, error)
	pingErr error
	pings   int
	probes  int
}

func (f *fake) ID() string           { return "fake" }
func (f *fake) DisplayName() string  { return "Fake" }
func (f *fake) DefaultModel() string { return "m" }
func (f *fake) Params() window.Params {
	return window.Params{Length: 5 * time.Hour, Grace: time.Minute, Slack: 5 * time.Minute}
}
func (f *fake) ConfirmAt(p time.Time) time.Time { return p.Add(15 * time.Minute) }
func (f *fake) Login(context.Context, *account.Account, provider.LoginOptions) error {
	return nil
}
func (f *fake) Doctor(context.Context, *account.Account) []provider.Check { return nil }
func (f *fake) LoginInfo(*account.Account) (*provider.LoginInfo, error) {
	return &provider.LoginInfo{}, nil
}

func (f *fake) Probe(context.Context, *account.Account) (*window.Usage, error) {
	f.probes++
	if f.probeFn != nil {
		return f.probeFn()
	}
	now := *f.clock
	if f.resets.IsZero() || !now.Before(f.resets) {
		// Unanchored: the endpoint projects a full window from now.
		return &window.Usage{Session: window.Window{ResetsAt: now.Add(5 * time.Hour), HasUsed: true}}, nil
	}
	return &window.Usage{Session: window.Window{ResetsAt: f.resets, UsedPercent: f.used, HasUsed: true}}, nil
}

func (f *fake) Ping(context.Context, *account.Account) (*provider.PingResult, error) {
	f.pings++
	if f.pingErr != nil {
		return nil, f.pingErr
	}
	now := *f.clock
	if f.anchors && (f.resets.IsZero() || !now.Before(f.resets)) {
		f.resets = now.Add(5 * time.Hour)
		f.used = 0
	}
	return &provider.PingResult{Reply: "Hi"}, nil
}

func setup(t *testing.T) (*Engine, *account.Account, *time.Time) {
	t.Helper()
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "fake", Name: "test", CreatedAt: time.Now()}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 12, 5, 14, 0, 30, 0, time.UTC)
	e := New(Options{Now: func() time.Time { return clock }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	return e, a, &clock
}

func step(t *testing.T, e *Engine, a *account.Account, f provider.Provider, clock *time.Time) (time.Duration, *state.State) {
	t.Helper()
	res, err := e.Step(context.Background(), a, f, false)
	if err != nil {
		t.Fatal(err)
	}
	return res.Wait, res.State
}

func TestUnanchoredPingThenConfirm(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock, anchors: true}

	d, st := step(t, e, a, f, clock)
	if f.pings != 1 || st.Pending == nil || st.WindowConfirmed {
		t.Fatalf("first step: pings=%d pending=%v confirmed=%v", f.pings, st.Pending, st.WindowConfirmed)
	}
	if d != 15*time.Minute {
		t.Fatalf("should re-check at the confirmation time, got %s", d)
	}

	// Halfway to the confirmation time nothing happens.
	*clock = clock.Add(5 * time.Minute)
	_, st = step(t, e, a, f, clock)
	if f.pings != 1 || st.Reason != "confirming" {
		t.Fatalf("mid-confirm: pings=%d reason=%s", f.pings, st.Reason)
	}

	*clock = clock.Add(10 * time.Minute)
	d, st = step(t, e, a, f, clock)
	if f.pings != 1 || !st.WindowConfirmed || st.Pending != nil {
		t.Fatalf("confirm: pings=%d confirmed=%v pending=%v", f.pings, st.WindowConfirmed, st.Pending)
	}
	want := f.resets.Add(time.Minute).Sub(*clock)
	if d != want {
		t.Fatalf("sleep %s, want %s", d, want)
	}

	// Still unused an hour later: the confirmed window is trusted.
	*clock = clock.Add(time.Hour)
	_, st = step(t, e, a, f, clock)
	if f.pings != 1 || st.Reason != string(window.ReasonActive) {
		t.Fatalf("trusted window re-pinged: pings=%d reason=%s", f.pings, st.Reason)
	}

	// At the boundary it pings again.
	*clock = f.resets.Add(time.Minute)
	step(t, e, a, f, clock)
	if f.pings != 2 {
		t.Fatalf("no ping at the boundary: pings=%d", f.pings)
	}
}

func TestPingThatNeverAnchorsIsBudgeted(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock, anchors: false}
	for i := 0; i < 10; i++ {
		d, _ := step(t, e, a, f, clock)
		*clock = clock.Add(d)
	}
	if f.pings != 3 {
		t.Fatalf("pings=%d, want the budget of 3", f.pings)
	}
	st, _ := state.Load(a)
	if st.Reason != "ping budget exhausted" {
		t.Fatalf("reason=%s", st.Reason)
	}
}

func TestUsageAfterPingConfirmsImmediately(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock, anchors: true}
	f.probeFn = func() (*window.Usage, error) {
		if f.pings == 0 {
			return &window.Usage{Session: window.Window{}}, nil
		}
		return &window.Usage{Session: window.Window{ResetsAt: f.resets, UsedPercent: 0.2, HasUsed: true}}, nil
	}
	_, st := step(t, e, a, f, clock)
	if f.pings != 1 || !st.WindowConfirmed || st.Pending != nil {
		t.Fatalf("pings=%d confirmed=%v pending=%v", f.pings, st.WindowConfirmed, st.Pending)
	}
}

func TestActiveWindowNoPing(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock, resets: clock.Add(2 * time.Hour), used: 40}
	d, st := step(t, e, a, f, clock)
	if f.pings != 0 || !st.WindowConfirmed || d != 2*time.Hour+time.Minute {
		t.Fatalf("pings=%d confirmed=%v d=%s", f.pings, st.WindowConfirmed, d)
	}
}

func TestAuthExpired(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock, anchors: true}
	f.probeFn = func() (*window.Usage, error) { return nil, provider.ErrAuthExpired }

	// Known window still running: wait for it.
	st := &state.State{WindowResetsAt: clock.Add(time.Hour), WindowConfirmed: true}
	if err := state.Save(a, st); err != nil {
		t.Fatal(err)
	}
	d, got := step(t, e, a, f, clock)
	if f.pings != 0 || d != time.Hour+time.Minute || !got.ProbeOK {
		t.Fatalf("pings=%d d=%s probeOK=%v", f.pings, d, got.ProbeOK)
	}

	// Past the boundary: ping (the CLI refreshes the token).
	*clock = clock.Add(time.Hour + 2*time.Minute)
	step(t, e, a, f, clock)
	if f.pings != 1 {
		t.Fatalf("expected a ping after the boundary, pings=%d", f.pings)
	}
}

// refreshing is a fake whose CLI can renew an expired token without a ping.
type refreshing struct {
	*fake
	expired   bool
	renews    bool
	refreshes int
}

func (r *refreshing) Probe(ctx context.Context, a *account.Account) (*window.Usage, error) {
	if r.expired {
		r.probes++
		return nil, provider.ErrAuthExpired
	}
	return r.fake.Probe(ctx, a)
}

func (r *refreshing) RefreshToken(context.Context, *account.Account) error {
	r.refreshes++
	if !r.renews {
		return errors.New("still expired")
	}
	r.expired = false
	return nil
}

func TestAuthExpiredRenewsWithoutPing(t *testing.T) {
	e, a, clock := setup(t)
	f := &refreshing{fake: &fake{t: t, clock: clock, resets: clock.Add(2 * time.Hour), used: 40}, expired: true, renews: true}
	d, st := step(t, e, a, f, clock)
	if f.refreshes != 1 || f.pings != 0 || st.AuthNeedRefresh || st.Usage == nil || d != 2*time.Hour+time.Minute {
		t.Fatalf("refreshes=%d pings=%d needRefresh=%v usage=%v d=%s", f.refreshes, f.pings, st.AuthNeedRefresh, st.Usage, d)
	}
}

func TestAuthExpiredRenewalFails(t *testing.T) {
	e, a, clock := setup(t)
	f := &refreshing{fake: &fake{t: t, clock: clock, anchors: true}, expired: true}
	if err := state.Save(a, &state.State{WindowResetsAt: clock.Add(time.Hour), WindowConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	d, st := step(t, e, a, f, clock)
	if f.refreshes != 1 || f.pings != 0 || !st.ProbeOK || !st.AuthNeedRefresh || d != time.Hour+time.Minute ||
		!strings.Contains(st.ProbeError, "still expired") {
		t.Fatalf("refreshes=%d pings=%d st=%+v d=%s", f.refreshes, f.pings, st, d)
	}
}

func TestProbeFailureBacksOff(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock}
	f.probeFn = func() (*window.Usage, error) { return nil, errors.New("boom") }
	var ds []time.Duration
	for i := 0; i < 6; i++ {
		d, st := step(t, e, a, f, clock)
		if st.ProbeOK {
			t.Fatal("probe should be failing")
		}
		ds = append(ds, d)
	}
	if f.pings != 0 {
		t.Fatal("must not ping while the usage check fails")
	}
	want := []time.Duration{2, 4, 8, 16, 30, 30}
	for i, w := range want {
		if ds[i] != w*time.Minute {
			t.Fatalf("backoff %v, want %v minutes", ds, want)
		}
	}
}

func TestPingFailure(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock, pingErr: errors.New("not logged in")}
	d, st := step(t, e, a, f, clock)
	if st.PingOK || !st.PingKnown || d != 5*time.Minute {
		t.Fatalf("pingOK=%v d=%s", st.PingOK, d)
	}
}

func TestPaused(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock}
	os.MkdirAll(a.StateDir(), 0o700)
	os.WriteFile(state.PausedFile(a), nil, 0o600)
	d, st := step(t, e, a, f, clock)
	if f.probes != 0 || st.Reason != "paused" || d != pausedRetry {
		t.Fatalf("probes=%d reason=%s d=%s", f.probes, st.Reason, d)
	}
}

func TestWindowShowsUpLateAfterPing(t *testing.T) {
	e, a, clock := setup(t)
	e.opts.PostPingDelay = time.Millisecond
	f := &fake{t: t, clock: clock, anchors: true}
	visibleAfter := 0
	f.probeFn = func() (*window.Usage, error) {
		if f.pings > 0 {
			visibleAfter++
		}
		if f.pings == 0 || visibleAfter < 3 {
			return &window.Usage{Session: window.Window{}}, nil
		}
		return &window.Usage{Session: window.Window{ResetsAt: f.resets, HasUsed: true}}, nil
	}
	_, st := step(t, e, a, f, clock)
	if f.pings != 1 || st.Pending == nil || st.Pending.ResetsAt.IsZero() {
		t.Fatalf("re-probing should find the late window: pings=%d pending=%+v", f.pings, st.Pending)
	}
}

func TestLateWindowIsNotPingedAgain(t *testing.T) {
	e, a, clock := setup(t)
	e.opts.PostPingDelay = time.Millisecond
	f := &fake{t: t, clock: clock, anchors: true}
	f.probeFn = func() (*window.Usage, error) {
		// The endpoint shows nothing until five minutes after the ping.
		if f.pings == 0 || clock.Sub(f.resets.Add(-5*time.Hour)) < 5*time.Minute {
			return &window.Usage{Session: window.Window{}}, nil
		}
		return &window.Usage{Session: window.Window{ResetsAt: f.resets, HasUsed: true}}, nil
	}
	d, st := step(t, e, a, f, clock)
	if f.pings != 1 || st.Reason != "no window after ping" || st.Pending == nil {
		t.Fatalf("first: pings=%d reason=%s pending=%v", f.pings, st.Reason, st.Pending)
	}
	*clock = clock.Add(d)
	_, st = step(t, e, a, f, clock)
	if f.pings != 1 || st.Reason != "confirming" {
		t.Fatalf("late window was pinged again: pings=%d reason=%s", f.pings, st.Reason)
	}
	*clock = clock.Add(15 * time.Minute)
	_, st = step(t, e, a, f, clock)
	if f.pings != 1 || !st.WindowConfirmed {
		t.Fatalf("late window not confirmed: pings=%d confirmed=%v", f.pings, st.WindowConfirmed)
	}
}

func TestUsageKeptAndLiveReadsWin(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock, anchors: true}
	f.probeFn = func() (*window.Usage, error) {
		return &window.Usage{
			Session: window.Window{Name: "five_hour", ResetsAt: clock.Add(time.Hour), UsedPercent: 20, HasUsed: true},
			Others:  []window.Window{{Name: "weekly", UsedPercent: 40, HasUsed: true}},
		}, nil
	}
	_, st := step(t, e, a, f, clock)
	if st.Usage == nil || len(st.Usage.Others) != 1 || !st.UsageAt.Equal(*clock) {
		t.Fatalf("usage not kept: %+v at %s", st.Usage, st.UsageAt)
	}
	reloaded, _ := state.Load(a)
	if reloaded.Usage == nil || reloaded.Usage.Others[0].Name != "weekly" {
		t.Fatalf("usage not persisted: %+v", reloaded.Usage)
	}

	live := &window.Usage{Session: window.Window{Name: "five_hour", UsedPercent: 75, HasUsed: true}}
	e.ObserveUsage(a.ID(), live, clock.Add(time.Minute))
	// An engine record with an older report must not overwrite the live one.
	e.Record(a, f, st)
	sn, _ := e.Snapshot(a.ID())
	if sn.Usage == nil || sn.Usage.Session.UsedPercent != 75 {
		t.Fatalf("live usage overwritten: %+v", sn.Usage)
	}
	if !sn.BusySince.IsZero() {
		t.Fatal("busy flag left set after Step")
	}
}

func TestActiveHoursPolicySkipsAndResumes(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "fake", Name: "sched", CreatedAt: time.Now()}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	// 03:00 UTC is outside 07:00-22:00 UTC.
	clock := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	e := New(Options{
		Now:         func() time.Time { return clock },
		ActiveHours: window.ActiveHours{From: "07:00", To: "22:00", Timezone: "UTC"},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	f := &fake{t: t, clock: &clock, anchors: true}

	d, st := step(t, e, a, f, &clock)
	if f.pings != 0 || st.Reason != state.ReasonOutsideActiveHours || d != 4*time.Hour {
		t.Fatalf("outside hours: pings=%d reason=%q d=%s", f.pings, st.Reason, d)
	}
	wantNext := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
	if !st.NextPing.Equal(wantNext) {
		t.Fatalf("NextPing = %s, want %s", st.NextPing, wantNext)
	}

	// Manual --force must still ping outside active hours.
	if _, err := e.Step(context.Background(), a, f, true); err != nil {
		t.Fatal(err)
	}
	if f.pings != 1 {
		t.Fatalf("force ping outside hours: pings=%d, want 1", f.pings)
	}

	// Reset and advance into active hours: normal step pings.
	f.resets = time.Time{}
	clock = wantNext
	_, st = step(t, e, a, f, &clock)
	if f.pings != 2 || st.Reason != state.ReasonConfirming {
		t.Fatalf("inside hours: pings=%d reason=%q", f.pings, st.Reason)
	}
}

func TestBoundaryJitterAppliedWithinBounds(t *testing.T) {
	e, a, clock := setup(t)
	e.opts.MaxJitter = 30 * time.Second
	f := &fake{t: t, clock: clock, resets: clock.Add(2 * time.Hour), used: 20}
	d, _ := step(t, e, a, f, clock)
	base := 2*time.Hour + time.Minute
	if d < base || d >= base+30*time.Second {
		t.Fatalf("jittered wait %s outside [%s, %s)", d, base, base+30*time.Second)
	}
}
