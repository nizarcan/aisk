package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/engine"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/state"
	"github.com/nizarcan/aisk/internal/window"
)

type fakeProv struct {
	probes atomic.Int32
	gate   chan struct{} // when set, Probe blocks until it is closed
	err    map[string]error
	login  *provider.LoginInfo
}

func (f *fakeProv) ID() string                                                { return "fake" }
func (f *fakeProv) DisplayName() string                                       { return "Fake" }
func (f *fakeProv) DefaultModel() string                                      { return "m" }
func (f *fakeProv) AdoptHint() string                                         { return "" }
func (f *fakeProv) Params() window.Params                                     { return window.Params{Length: 5 * time.Hour} }
func (f *fakeProv) ConfirmAt(p time.Time) time.Time                           { return p }
func (f *fakeProv) Doctor(context.Context, *account.Account) []provider.Check { return nil }
func (f *fakeProv) Login(context.Context, *account.Account, provider.LoginOptions) error {
	return nil
}
func (f *fakeProv) Ping(context.Context, *account.Account) (*provider.PingResult, error) {
	return nil, errors.New("no")
}
func (f *fakeProv) LoginInfo(*account.Account) (*provider.LoginInfo, error) {
	if f.login == nil {
		return &provider.LoginInfo{}, nil
	}
	return f.login, nil
}
func (f *fakeProv) Probe(ctx context.Context, a *account.Account) (*window.Usage, error) {
	f.probes.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	if err := f.err[a.ID()]; err != nil {
		return nil, err
	}
	return &window.Usage{
		Session: window.Window{Name: "five_hour", UsedPercent: 61, HasUsed: true, ResetsAt: time.Unix(1796515200, 0)},
		Others:  []window.Window{{Name: "weekly", UsedPercent: 38.5, HasUsed: true}},
	}, nil
}

type fixture struct {
	srv  *Server
	eng  *engine.Engine
	prov *fakeProv
	// override, when set, is served instead of prov.
	override provider.Provider
	logs     syncBuffer
	clock    *time.Time
	mu       sync.Mutex
}

func newFixture(t *testing.T, live bool, minInterval time.Duration, ids ...string) *fixture {
	t.Helper()
	t.Setenv("AISK_HOME", t.TempDir())
	clock := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	fx := &fixture{prov: &fakeProv{err: map[string]error{}}, clock: &clock}
	now := func() time.Time { fx.mu.Lock(); defer fx.mu.Unlock(); return *fx.clock }
	fx.eng = engine.New(engine.Options{Now: now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	var accts []*account.Account
	for _, id := range ids {
		pv, name, _ := account.ParseID(id)
		a := &account.Account{Provider: pv, Name: name}
		accts = append(accts, a)
	}
	fx.srv = New(context.Background(), Options{
		Engine: fx.eng, Version: "test", Logger: slog.New(slog.NewTextHandler(&fx.logs, nil)), LiveUsage: live, MinInterval: minInterval, ProbeTimeout: time.Second, Now: now,
		Accounts: func() ([]*account.Account, error) { return accts, nil },
		Provider: func(string) (provider.Provider, error) {
			if fx.override != nil {
				return fx.override, nil
			}
			return fx.prov, nil
		},
	})
	return fx
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func (fx *fixture) advance(d time.Duration) {
	fx.mu.Lock()
	*fx.clock = fx.clock.Add(d)
	fx.mu.Unlock()
}

func (fx *fixture) get(t *testing.T, path string, out any) int {
	t.Helper()
	rec := httptest.NewRecorder()
	fx.srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v\n%s", path, err, rec.Body.String())
		}
	}
	return rec.Code
}

func TestLiveReadsCoalesceAndRespectMinInterval(t *testing.T) {
	fx := newFixture(t, true, 10*time.Second, "fake:a")
	fx.prov.gate = make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int, 5)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = fx.get(t, "/usage/fake:a", nil)
		}()
	}
	// Let every request join the read before releasing it.
	for deadline := time.Now().Add(2 * time.Second); fx.prov.probes.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(fx.prov.gate)
	wg.Wait()
	if n := fx.prov.probes.Load(); n != 1 {
		t.Fatalf("concurrent requests made %d probes, want 1", n)
	}
	for _, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("codes %v", codes)
		}
	}

	var got liveAccount
	fx.get(t, "/usage/fake:a", &got)
	if !got.Cached || fx.prov.probes.Load() != 1 {
		t.Fatalf("within min_interval: cached=%v probes=%d", got.Cached, fx.prov.probes.Load())
	}
	fx.advance(11 * time.Second)
	fx.get(t, "/usage/fake:a", &got)
	if got.Cached || fx.prov.probes.Load() != 2 {
		t.Fatalf("after min_interval: cached=%v probes=%d", got.Cached, fx.prov.probes.Load())
	}
	if len(got.Windows) != 2 || !got.Windows[0].Session || *got.Windows[1].UsedPercent != 38.5 {
		t.Fatalf("windows %+v", got.Windows)
	}
}

func TestLiveZeroIntervalAlwaysReads(t *testing.T) {
	fx := newFixture(t, true, 0, "fake:a")
	fx.get(t, "/usage/fake:a", nil)
	fx.get(t, "/usage/fake:a", nil)
	if n := fx.prov.probes.Load(); n != 2 {
		t.Fatalf("probes %d, want 2", n)
	}
}

func TestUsageAllPartialAndFailure(t *testing.T) {
	fx := newFixture(t, true, 0, "fake:a", "fake:b")
	fx.prov.err["fake:b"] = provider.ErrAuthExpired
	// The daemon knows b's last report: it is served as last_known.
	b := &account.Account{Provider: "fake", Name: "b"}
	fx.eng.Record(b, fx.prov, &state.State{Usage: &window.Usage{Session: window.Window{Name: "five_hour"}}, UsageAt: *fx.clock})

	var doc liveDoc
	if code := fx.get(t, "/usage", &doc); code != http.StatusOK {
		t.Fatalf("partial failure: %d", code)
	}
	if len(doc.Accounts) != 2 || !doc.Accounts[0].OK || doc.Accounts[1].OK || !doc.Accounts[1].TokenExpired ||
		doc.Accounts[1].LastKnown == nil {
		t.Fatalf("doc %+v", doc)
	}

	fx.prov.err["fake:a"] = errors.New("boom")
	if code := fx.get(t, "/usage", nil); code != http.StatusBadGateway {
		t.Fatalf("all failed: %d", code)
	}
	if code := fx.get(t, "/usage/fake:nope", nil); code != http.StatusNotFound {
		t.Fatalf("unknown: %d", code)
	}
}

// renewing is a provider whose CLI renews an expired token on request.
type renewing struct {
	*fakeProv
	renewed atomic.Bool
}

func (r *renewing) Probe(ctx context.Context, a *account.Account) (*window.Usage, error) {
	if !r.renewed.Load() {
		r.probes.Add(1)
		return nil, provider.ErrAuthExpired
	}
	return r.fakeProv.Probe(ctx, a)
}

func (r *renewing) RefreshToken(context.Context, *account.Account) error {
	r.renewed.Store(true)
	return nil
}

func TestLiveReadRenewsExpiredToken(t *testing.T) {
	fx := newFixture(t, true, 0, "fake:a")
	fx.override = &renewing{fakeProv: fx.prov}
	var out liveAccount
	if code := fx.get(t, "/usage/fake:a", &out); code != http.StatusOK || !out.OK || out.TokenExpired || len(out.Windows) == 0 {
		t.Fatalf("code=%d out=%+v", code, out)
	}
	if logs := fx.logs.String(); !strings.Contains(logs, "renewed it") || !strings.Contains(logs, "account=fake:a") {
		t.Fatalf("renewal not logged: %q", logs)
	}
}

func TestUsageDisabledByDefault(t *testing.T) {
	fx := newFixture(t, false, 0, "fake:a")
	if code := fx.get(t, "/usage", nil); code != http.StatusNotFound {
		t.Fatalf("code %d", code)
	}
	if fx.prov.probes.Load() != 0 {
		t.Fatal("disabled live usage must not probe")
	}
}

func TestHealth(t *testing.T) {
	fx := newFixture(t, false, 0)
	a := &account.Account{Provider: "fake", Name: "a"}
	fx.eng.Beat()
	fx.eng.Record(a, fx.prov, &state.State{ProbeKnown: true, ProbeOK: true, NextCheck: fx.clock.Add(time.Hour)})

	var doc healthDoc
	if code := fx.get(t, "/healthz", &doc); code != http.StatusOK || doc.Status != healthOK {
		t.Fatalf("healthy: %d %+v", code, doc)
	}

	fx.eng.Record(a, fx.prov, &state.State{ProbeKnown: true, ProbeOK: false, ProbeError: "401", ProbeFailures: 2, NextCheck: fx.clock.Add(time.Hour)})
	if code := fx.get(t, "/healthz", &doc); code != http.StatusOK || doc.Status != healthDegraded {
		t.Fatalf("degraded: %d %+v", code, doc)
	}
	if code := fx.get(t, "/healthz?strict=1", nil); code != http.StatusServiceUnavailable {
		t.Fatalf("strict degraded: %d", code)
	}

	// A stale heartbeat means the supervisor loop is stuck.
	fx.advance(10 * time.Minute)
	if code := fx.get(t, "/healthz", &doc); code != http.StatusServiceUnavailable || doc.Status != healthFailing {
		t.Fatalf("stale heartbeat: %d %+v", code, doc)
	}
}

func TestAccountHealthOverdue(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a := &account.Account{Provider: "fake", Name: "a"}
	sn := engine.Snapshot{Account: a, Login: &provider.LoginInfo{}, Started: now.Add(-time.Hour),
		State: state.State{NextCheck: now.Add(-5 * time.Minute)}}
	if l, _ := accountHealth(sn, now); l != healthFailing {
		t.Fatalf("overdue: %s", l)
	}
	sn.BusySince = now.Add(-time.Minute) // a running ping is not overdue
	if l, _ := accountHealth(sn, now); l != healthOK {
		t.Fatalf("busy: %s", l)
	}
	sn.BusySince = now.Add(-time.Hour)
	if l, _ := accountHealth(sn, now); l != healthFailing {
		t.Fatalf("stuck: %s", l)
	}
	sn.BusySince = time.Time{}
	sn.Started = now.Add(-time.Minute) // just started: its first check is coming
	if l, _ := accountHealth(sn, now); l != healthOK {
		t.Fatalf("starting: %s", l)
	}
	sn.State.NextCheck = now.Add(time.Hour)
	sn.Login.LoginExpiresAt = now.Add(24 * time.Hour)
	if l, ps := accountHealth(sn, now); l != healthDegraded || len(ps) != 1 {
		t.Fatalf("login expiring: %s %+v", l, ps)
	}
}

func TestStatusIncludesUsage(t *testing.T) {
	fx := newFixture(t, true, 0, "fake:a")
	a := &account.Account{Provider: "fake", Name: "a"}
	fx.eng.Record(a, fx.prov, &state.State{Reason: "active"})
	fx.get(t, "/usage/fake:a", nil) // a live read refreshes what /status shows

	var doc statusDoc
	if code := fx.get(t, "/status", &doc); code != http.StatusOK {
		t.Fatalf("code %d", code)
	}
	if len(doc.Accounts) != 1 || doc.Accounts[0].Usage == nil || len(doc.Accounts[0].Usage.Windows) != 2 {
		t.Fatalf("doc %+v", doc)
	}
	if doc.Accounts[0].Probe.OK != nil {
		t.Fatal("probe.ok must be null before the engine's first check")
	}
	var one accountStatus
	if code := fx.get(t, "/status/fake:a", &one); code != http.StatusOK || one.ID != "fake:a" {
		t.Fatalf("one: %d %+v", code, one)
	}
	if code := fx.get(t, "/status/fake:zz", nil); code != http.StatusNotFound {
		t.Fatalf("unknown: %d", code)
	}
}
