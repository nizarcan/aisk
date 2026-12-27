package alert

import (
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
	"testing/synctest"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/live"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/window"
)

type fakeProv struct {
	mu     sync.Mutex
	usage  *window.Usage
	err    error
	probes int
}

func (f *fakeProv) ID() string                                                { return "fake" }
func (f *fakeProv) DisplayName() string                                       { return "Fake" }
func (f *fakeProv) DefaultModel() string                                      { return "m" }
func (f *fakeProv) Params() window.Params                                     { return window.Params{Length: 5 * time.Hour} }
func (f *fakeProv) ConfirmAt(p time.Time) time.Time                           { return p }
func (f *fakeProv) Doctor(context.Context, *account.Account) []provider.Check { return nil }
func (f *fakeProv) Login(context.Context, *account.Account, provider.LoginOptions) error {
	return nil
}
func (f *fakeProv) LoginInfo(*account.Account) (*provider.LoginInfo, error) {
	return &provider.LoginInfo{}, nil
}
func (f *fakeProv) Ping(context.Context, *account.Account) (*provider.PingResult, error) {
	return &provider.PingResult{}, nil
}
func (f *fakeProv) Probe(context.Context, *account.Account) (*window.Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes++
	if f.err != nil {
		return nil, f.err
	}
	return f.usage, nil
}

func (f *fakeProv) set(usage *window.Usage, err error) {
	f.mu.Lock()
	f.usage, f.err = usage, err
	f.mu.Unlock()
}

func (f *fakeProv) probeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probes
}

type testMonitor struct {
	t          *testing.T
	acct       *account.Account
	prov       *fakeProv
	now        time.Time
	mu         sync.Mutex
	attempts   []string
	accountFn  func(string) (*account.Account, error)
	providerFn func(string) (provider.Provider, error)
	sendFn     func(context.Context, string) error
}

func testWindow(name string, used float64, resets time.Time) window.Window {
	return window.Window{Name: name, UsedPercent: used, HasUsed: true, ResetsAt: resets}
}

func testUsage(windows ...window.Window) *window.Usage {
	u := &window.Usage{}
	for i, w := range windows {
		if i == 0 {
			u.Session = w
		} else {
			u.Others = append(u.Others, w)
		}
	}
	return u
}

func newTestMonitor(t *testing.T, usage *window.Usage) *testMonitor {
	t.Helper()
	t.Setenv("AISK_HOME", t.TempDir())
	return &testMonitor{
		t:    t,
		acct: &account.Account{Provider: "fake", Name: "a"},
		prov: &fakeProv{usage: usage},
		now:  time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC),
	}
}

func (tm *testMonitor) watcher(rule Rule) *watcher {
	accountFn := tm.accountFn
	if accountFn == nil {
		accountFn = func(string) (*account.Account, error) { return tm.acct, nil }
	}
	providerFn := tm.providerFn
	if providerFn == nil {
		providerFn = func(string) (provider.Provider, error) { return tm.prov, nil }
	}
	m := NewMonitor(Options{
		Rules:    map[string]Rules{"fake:a": {rule}},
		Interval: time.Minute,
		Reader:   live.NewReader(context.Background(), live.Options{Timeout: time.Second}),
		Send: func(ctx context.Context, text string) error {
			tm.mu.Lock()
			tm.attempts = append(tm.attempts, text)
			tm.mu.Unlock()
			if tm.sendFn != nil {
				return tm.sendFn(ctx, text)
			}
			return nil
		},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:      func() time.Time { return tm.now },
		Account:  accountFn,
		Provider: providerFn,
	})
	return &watcher{Monitor: m, id: "fake:a", rules: Rules{rule}}
}

func (tm *testMonitor) sent() []string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return append([]string(nil), tm.attempts...)
}

func TestCheckSendsOnce(t *testing.T) {
	start := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	win := testWindow("weekly", 85, start.Add(5*time.Hour))
	tm := newTestMonitor(t, testUsage(win))
	tm.now = start
	rule := Rule{Windows: []string{"weekly"}, Thresholds: []int{80, 95}}
	w := tm.watcher(rule)
	for i := range 3 {
		if err := w.check(context.Background()); err != nil {
			t.Fatalf("check %d: %v", i, err)
		}
		tm.now = tm.now.Add(10 * time.Minute)
	}
	sent := tm.sent()
	want := message("fake:a", win, nil, start)
	if len(sent) != 1 || sent[0] != want {
		t.Fatalf("sent %q, want [%q]", sent, want)
	}
}

func TestCheckRestartDoesNotResend(t *testing.T) {
	start := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	win := testWindow("weekly", 85, start.Add(5*time.Hour))
	tm := newTestMonitor(t, testUsage(win))
	tm.now = start
	rule := Rule{Windows: []string{"weekly"}, Thresholds: []int{80, 95}}
	if err := tm.watcher(rule).check(context.Background()); err != nil {
		t.Fatalf("first check: %v", err)
	}
	if got := len(tm.sent()); got != 1 {
		t.Fatalf("sent=%d, want 1", got)
	}
	tm.now = tm.now.Add(time.Hour)
	if err := tm.watcher(rule).check(context.Background()); err != nil {
		t.Fatalf("restart check: %v", err)
	}
	if got := len(tm.sent()); got != 1 {
		t.Fatalf("fresh watcher resent: sent=%d, want 1", got)
	}
}

func TestCheckCorruptSentFileTreatedAsEmpty(t *testing.T) {
	start := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	win := testWindow("weekly", 85, start.Add(5*time.Hour))
	tm := newTestMonitor(t, testUsage(win))
	tm.now = start
	if err := os.MkdirAll(tm.acct.StateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tm.acct.StateDir(), "alerts.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	rule := Rule{Windows: []string{"weekly"}, Thresholds: []int{80, 95}}
	if err := tm.watcher(rule).check(context.Background()); err != nil {
		t.Fatalf("check with corrupt file: %v", err)
	}
	if got := len(tm.sent()); got != 1 {
		t.Fatalf("sent=%d, want 1", got)
	}
}

func TestCheckFailedDeliveryRetries(t *testing.T) {
	start := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	win := testWindow("weekly", 85, start.Add(5*time.Hour))
	tm := newTestMonitor(t, testUsage(win))
	tm.now = start
	sendErr := errors.New("webhook down")
	calls := 0
	tm.sendFn = func(context.Context, string) error {
		calls++
		if calls == 1 {
			return sendErr
		}
		return nil
	}
	rule := Rule{Windows: []string{"weekly"}, Thresholds: []int{80, 95}}
	w := tm.watcher(rule)
	if err := w.check(context.Background()); !errors.Is(err, sendErr) {
		t.Fatalf("first check err=%v, want %v", err, sendErr)
	}
	if got := len(tm.sent()); got != 1 {
		t.Fatalf("attempts=%d, want 1", got)
	}
	if _, err := os.Stat(filepath.Join(tm.acct.StateDir(), "alerts.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed delivery was marked sent: stat err=%v", err)
	}
	if err := w.check(context.Background()); err != nil {
		t.Fatalf("retry check: %v", err)
	}
	if got := len(tm.sent()); got != 2 {
		t.Fatalf("attempts=%d, want 2", got)
	}
	if err := w.check(context.Background()); err != nil {
		t.Fatalf("third check: %v", err)
	}
	if got := len(tm.sent()); got != 2 {
		t.Fatalf("already sent alert retried: attempts=%d, want 2", got)
	}
}

func TestCheckOnlyConfiguredWindowsAlert(t *testing.T) {
	start := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	five := testWindow("five_hour", 99, start.Add(time.Hour))
	weekly := testWindow("weekly", 90, start.Add(5*time.Hour))
	monthly := testWindow("monthly", 99, start.Add(24*time.Hour))
	tm := newTestMonitor(t, testUsage(five, weekly, monthly))
	tm.now = start
	rule := Rule{Windows: []string{"weekly"}, Thresholds: []int{80, 95}}
	if err := tm.watcher(rule).check(context.Background()); err != nil {
		t.Fatalf("check: %v", err)
	}
	sent := tm.sent()
	want := message("fake:a", weekly, nil, start)
	if len(sent) != 1 || sent[0] != want {
		t.Fatalf("sent %q, want [%q]", sent, want)
	}
	saved := loadSent(tm.acct)
	m, ok := saved["weekly"]
	if len(saved) != 1 || !ok || m.Level != 80 {
		t.Fatalf("saved marks %+v", saved)
	}
}

func TestCheckMissingWindowStillAlertsOthers(t *testing.T) {
	start := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	five := testWindow("five_hour", 10, start.Add(time.Hour))
	weekly := testWindow("weekly", 90, start.Add(5*time.Hour))
	tm := newTestMonitor(t, testUsage(five, weekly))
	tm.now = start
	rule := Rule{Windows: []string{"monthly", "weekly"}, Thresholds: []int{80, 95}}
	err := tm.watcher(rule).check(context.Background())
	if err == nil || !strings.Contains(err.Error(), `reports no window "monthly"`) {
		t.Fatalf("check err=%v", err)
	}
	sent := tm.sent()
	want := message("fake:a", weekly, nil, start)
	if len(sent) != 1 || sent[0] != want {
		t.Fatalf("sent %q, want [%q]", sent, want)
	}
}

func TestCheckUnregisteredAccountIsError(t *testing.T) {
	start := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	win := testWindow("weekly", 85, start.Add(5*time.Hour))
	tm := newTestMonitor(t, testUsage(win))
	tm.now = start
	tm.accountFn = account.Get
	rule := Rule{Windows: []string{"weekly"}, Thresholds: []int{80, 95}}
	err := tm.watcher(rule).check(context.Background())
	if !errors.Is(err, account.ErrNotFound) {
		t.Fatalf("check err=%v, want %v", err, account.ErrNotFound)
	}
	if len(tm.sent()) != 0 || tm.prov.probeCount() != 0 {
		t.Fatalf("unknown account sent=%d probes=%d", len(tm.sent()), tm.prov.probeCount())
	}
}

func TestCheckFailedReadIsError(t *testing.T) {
	start := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	tm := newTestMonitor(t, nil)
	tm.now = start
	probeErr := errors.New("usage HTTP 500")
	tm.prov.set(nil, probeErr)
	rule := Rule{Windows: []string{"weekly"}, Thresholds: []int{80, 95}}
	err := tm.watcher(rule).check(context.Background())
	if !errors.Is(err, probeErr) || !strings.Contains(err.Error(), "reading usage") {
		t.Fatalf("check err=%v", err)
	}
	if len(tm.sent()) != 0 {
		t.Fatalf("sent=%v", tm.sent())
	}
}

func TestRunSetsHealthThenStopsOnCancel(t *testing.T) {
	start := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	win := testWindow("weekly", 10, start.Add(5*time.Hour))
	tm := newTestMonitor(t, testUsage(win))
	tm.now = start
	rule := Rule{Windows: []string{"weekly"}, Thresholds: []int{80, 95}}
	m := tm.watcher(rule).Monitor
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		h := m.Health()
		if h["fake:a"] {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("health never became true: %v", h)
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestRunBackoff(t *testing.T) {
	down := errors.New("down")
	cases := []struct {
		name     string
		interval time.Duration
		outcomes []error
		wantGaps []time.Duration
	}{
		{
			name:     "interval doubling cap and reset",
			interval: time.Minute,
			outcomes: []error{down, down, down, down, down, nil, down, down},
			wantGaps: []time.Duration{
				2 * time.Minute,
				4 * time.Minute,
				8 * time.Minute,
				10 * time.Minute,
				10 * time.Minute,
				time.Minute,
				2 * time.Minute,
			},
		},
		{
			name:     "never below interval",
			interval: 15 * time.Minute,
			outcomes: []error{down, down, nil, down, down},
			wantGaps: []time.Duration{
				15 * time.Minute,
				15 * time.Minute,
				15 * time.Minute,
				15 * time.Minute,
			},
		},
		{
			name:     "success keeps interval",
			interval: 30 * time.Second,
			outcomes: []error{nil, nil, nil},
			wantGaps: []time.Duration{30 * time.Second, 30 * time.Second},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AISK_HOME", t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				times := make(chan time.Time, len(tc.outcomes))
				var calls atomic.Int32
				rule := Rule{Windows: []string{"weekly"}, Thresholds: []int{80, 95}}
				m := NewMonitor(Options{
					Rules:    map[string]Rules{"fake:a": {rule}},
					Interval: tc.interval,
					Reader:   live.NewReader(context.Background(), live.Options{Timeout: time.Second}),
					Send:     func(context.Context, string) error { return nil },
					Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
					Now:      time.Now,
					Account: func(string) (*account.Account, error) {
						return &account.Account{Provider: "fake", Name: "a"}, nil
					},
					Provider: func(string) (provider.Provider, error) {
						n := int(calls.Add(1)) - 1
						if n >= len(tc.outcomes) {
							return nil, errors.New("unexpected extra check")
						}
						times <- time.Now()
						if err := tc.outcomes[n]; err != nil {
							return nil, err
						}
						usage := testUsage(testWindow("weekly", 10, time.Now().Add(time.Hour)))
						return &fakeProv{usage: usage}, nil
					},
				})
				w := &watcher{Monitor: m, id: "fake:a", rules: Rules{rule}, sent: map[string]mark{}}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() {
					defer close(done)
					w.run(ctx)
				}()
				got := make([]time.Time, len(tc.outcomes))
				for i := range got {
					got[i] = <-times
				}
				cancel()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("run did not return after cancel")
				}
				for i, want := range tc.wantGaps {
					if d := got[i+1].Sub(got[i]); d != want {
						t.Errorf("gap %d = %v, want %v", i, d, want)
					}
				}
			})
		})
	}
}

type limitedProv struct{ *fakeProv }

func (limitedProv) ReadInterval() time.Duration { return 5 * time.Minute }

func TestReadIntervalSpacesReads(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		prov := &fakeProv{usage: testUsage(testWindow("weekly", 10, time.Now().Add(24*time.Hour)))}
		m := NewMonitor(Options{
			Rules:    map[string]Rules{"fake:a": {{Windows: []string{"weekly"}, Thresholds: []int{80}}}},
			Interval: time.Minute,
			Reader:   live.NewReader(context.Background(), live.Options{}),
			Send:     func(context.Context, string) error { return nil },
			Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
			Account: func(string) (*account.Account, error) {
				return &account.Account{Provider: "fake", Name: "a"}, nil
			},
			Provider: func(string) (provider.Provider, error) { return limitedProv{prov}, nil },
		})
		ctx, cancel := context.WithTimeout(context.Background(), 59*time.Minute+30*time.Second)
		defer cancel()
		m.Run(ctx)
		if got := prov.probeCount(); got != 12 {
			t.Fatalf("read %d times in an hour, want 12", got)
		}
		if !m.Health()["fake:a"] {
			t.Fatal("a reused reading must count as healthy")
		}
	})
}
