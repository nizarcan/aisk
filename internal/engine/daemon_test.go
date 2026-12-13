package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/state"
	"github.com/nizarcan/aisk/internal/window"
)

func TestStepCanceledDoesNotCorruptState(t *testing.T) {
	e, a, clock := setup(t)
	ctx, cancel := context.WithCancel(context.Background())

	// Seed a clean healthy state.
	initial := &state.State{ProbeKnown: true, ProbeOK: true, PingKnown: true, PingOK: true}
	if err := state.Save(a, initial); err != nil {
		t.Fatal(err)
	}

	// Cancel during Probe.
	f := &fake{t: t, clock: clock}
	f.probeFn = func() (*window.Usage, error) {
		cancel()
		return nil, context.Canceled
	}
	if _, err := e.Step(ctx, a, f, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	st, err := state.Load(a)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ProbeOK || st.ProbeFailures != 0 || st.ProbeError != "" {
		t.Fatalf("canceled probe corrupted state: %+v", st)
	}

	// Cancel during Ping.
	ctx2, cancel2 := context.WithCancel(context.Background())
	f2 := &fake{t: t, clock: clock}
	f2.probeFn = func() (*window.Usage, error) {
		return &window.Usage{Session: window.Window{}}, nil
	}
	// Trigger cancel inside Ping via a custom provider wrapper.
	cp := &cancelPingFake{fake: f2, cancel: cancel2}
	if _, err := e.Step(ctx2, a, cp, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on ping, got %v", err)
	}
	st, err = state.Load(a)
	if err != nil {
		t.Fatal(err)
	}
	if !st.PingOK || st.PingFailures != 0 || st.PingsInBudget != 0 {
		t.Fatalf("canceled ping corrupted state: %+v", st)
	}
}

type cancelPingFake struct {
	*fake
	cancel context.CancelFunc
}

func (c *cancelPingFake) Ping(ctx context.Context, _ *account.Account) (*provider.PingResult, error) {
	c.cancel()
	return nil, context.Canceled
}

func TestBudgetExhaustedLoggedOnce(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "fake", Name: "budget", CreatedAt: time.Now()}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	clock := time.Date(2026, 12, 5, 14, 0, 30, 0, time.UTC)
	e := New(Options{
		Now:    func() time.Time { return clock },
		Logger: slog.New(slog.NewTextHandler(&logBuf, nil)),
	})
	f := &fake{t: t, clock: &clock, anchors: false}
	for range 8 {
		d, _ := step(t, e, a, f, &clock)
		clock = clock.Add(d)
	}
	count := strings.Count(logBuf.String(), "ping budget exhausted")
	if count != 1 {
		t.Fatalf("expected budget exhausted error logged once, got %d times:\n%s", count, logBuf.String())
	}
}

type blockingLoginProv struct {
	fake
	inLogin chan struct{}
	release chan struct{}
}

func (b *blockingLoginProv) ID() string { return "blocking-login-test" }
func (b *blockingLoginProv) LoginInfo(*account.Account) (*provider.LoginInfo, error) {
	select {
	case b.inLogin <- struct{}{}:
	default:
	}
	<-b.release
	return &provider.LoginInfo{Plan: "pro"}, nil
}

func TestRefreshLoginsDoesNotBlockSnapshots(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	bp := &blockingLoginProv{
		inLogin: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	reg := provider.NewRegistry()
	reg.Register(bp)

	a := &account.Account{Provider: bp.ID(), Name: "slow"}
	e := New(Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Provider: reg.Get})
	// Seed snapshot without calling blocking LoginInfo directly.
	e.mu.Lock()
	e.snaps[a.ID()] = Snapshot{Account: a}
	e.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		e.RefreshLogins()
	}()

	<-bp.inLogin
	// Snapshots() must complete immediately even while LoginInfo is blocked.
	snapDone := make(chan struct{})
	go func() {
		defer close(snapDone)
		_, _ = e.Snapshots()
	}()
	select {
	case <-snapDone:
	case <-time.After(500 * time.Millisecond):
		close(bp.release)
		t.Fatal("Snapshots blocked while RefreshLogins was running LoginInfo")
	}
	close(bp.release)
	<-done

	sn, ok := e.Snapshot(a.ID())
	if !ok || sn.Login == nil || sn.Login.Plan != "pro" {
		t.Fatalf("expected refreshed login info, got %+v", sn)
	}
}

type daemonTestProv struct {
	id     string
	probes atomic.Int32
	gate   chan struct{}
	mu     sync.Mutex
}

func (d *daemonTestProv) ID() string           { return d.id }
func (d *daemonTestProv) DisplayName() string  { return "DaemonTest" }
func (d *daemonTestProv) DefaultModel() string { return "m" }
func (d *daemonTestProv) Params() window.Params {
	return window.Params{Length: 5 * time.Hour, Grace: time.Minute}
}
func (d *daemonTestProv) ConfirmAt(p time.Time) time.Time { return p.Add(15 * time.Minute) }
func (d *daemonTestProv) Login(context.Context, *account.Account, provider.LoginOptions) error {
	return nil
}
func (d *daemonTestProv) Doctor(context.Context, *account.Account) []provider.Check { return nil }
func (d *daemonTestProv) LoginInfo(*account.Account) (*provider.LoginInfo, error) {
	return &provider.LoginInfo{Plan: "test"}, nil
}
func (d *daemonTestProv) Probe(ctx context.Context, _ *account.Account) (*window.Usage, error) {
	d.probes.Add(1)
	d.mu.Lock()
	g := d.gate
	d.mu.Unlock()
	if g != nil {
		select {
		case <-g:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &window.Usage{
		Session: window.Window{Name: "five_hour", ResetsAt: time.Now().Add(2 * time.Hour), UsedPercent: 10, HasUsed: true},
	}, nil
}
func (d *daemonTestProv) Ping(context.Context, *account.Account) (*provider.PingResult, error) {
	return &provider.PingResult{Reply: "hi"}, nil
}

func TestDaemonRunHotReloadRemoveAndCorruptIsolation(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	prov := &daemonTestProv{id: "daemontest"}
	reg := provider.NewRegistry()
	reg.Register(prov)

	// Create one valid account and one corrupt account.
	good := &account.Account{Provider: prov.id, Name: "good", CreatedAt: time.Now().UTC()}
	if err := good.Save(); err != nil {
		t.Fatal(err)
	}
	corrupt := &account.Account{Provider: prov.id, Name: "corrupt", CreatedAt: time.Now().UTC()}
	if err := corrupt.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corrupt.Dir(), "account.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}

	var forgot sync.Map
	e := New(Options{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Provider:       reg.Get,
		RescanInterval: 20 * time.Millisecond,
		PollSlice:      20 * time.Millisecond,
		OnForget:       func(id string) { forgot.Store(id, true) },
	})

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- e.Run(ctx) }()

	// Wait until the good account is probed despite the corrupt sibling.
	waitFor(t, 2*time.Second, func() bool {
		sn, ok := e.Snapshot(good.ID())
		return ok && sn.State.ProbeKnown && sn.State.ProbeOK
	}, "good account probed")

	// ScanStatus should report the corrupt account error.
	if sc := e.Scan(); sc.Error == "" {
		t.Fatal("expected ScanStatus error for corrupt account")
	}

	// Remove the good account; verify worker stops, snapshot is forgotten, and
	// purged state directory is not recreated.
	if err := account.Remove(good, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool {
		_, ok := e.Snapshot(good.ID())
		_, f := forgot.Load(good.ID())
		return !ok && f
	}, "good account forgotten")

	if _, err := os.Stat(good.StateDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("purged state dir recreated: %v", err)
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on cancel")
	}
}

func TestControlSocketInstantWakeup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AISK_HOME", home)
	stateDir := filepath.Join(home, "state")

	prov := &daemonTestProv{id: "waketest"}
	reg := provider.NewRegistry()
	reg.Register(prov)

	// Very long polling intervals: only control socket wakeups can make this
	// test pass quickly.
	e := New(Options{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Provider:       reg.Get,
		RescanInterval: time.Hour,
		PollSlice:      time.Hour,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.ServeControl(ctx, stateDir)
	waitFor(t, 2*time.Second, func() bool {
		_, err := os.Stat(ControlSocket(stateDir))
		return err == nil
	}, "control socket created")

	runDone := make(chan error, 1)
	go func() { runDone <- e.Run(ctx) }()

	// Add an account after startup and notify via control socket.
	a := &account.Account{Provider: prov.id, Name: "fast", CreatedAt: time.Now().UTC()}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	Notify(stateDir, "scan")

	waitFor(t, 2*time.Second, func() bool {
		return prov.probes.Load() >= 1
	}, "newly added account scanned immediately")

	// Wake the sleeping worker via "wake <id>" and verify a second probe runs.
	before := prov.probes.Load()
	Notify(stateDir, "wake "+a.ID())
	waitFor(t, 2*time.Second, func() bool {
		return prov.probes.Load() > before
	}, "sleeping worker woken immediately")

	cancel()
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on cancel")
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}
