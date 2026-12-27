package live

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/window"
)

type probeResp struct {
	usage *window.Usage
	err   error
}

type fakeProv struct {
	probes  atomic.Int32
	mu      sync.Mutex
	resp    []probeResp
	gate    <-chan struct{}
	started chan<- struct{}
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
	return nil, errors.New("unused")
}
func (f *fakeProv) Probe(ctx context.Context, _ *account.Account) (*window.Usage, error) {
	n := int(f.probes.Add(1)) - 1
	f.mu.Lock()
	var r probeResp
	if len(f.resp) > 0 {
		r = f.resp[min(n, len(f.resp)-1)]
	}
	f.mu.Unlock()
	if f.started != nil {
		select {
		case f.started <- struct{}{}:
		default:
		}
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return r.usage, r.err
}

type readStep struct {
	advance time.Duration
	evict   bool
	cached  bool
	wantErr error
}

func TestReadCacheEvictAndFailures(t *testing.T) {
	usage := &window.Usage{Session: window.Window{Name: "five_hour", UsedPercent: 42, HasUsed: true}}
	probeErr := errors.New("probe failed")
	cases := []struct {
		name       string
		maxAge     time.Duration
		resp       []probeResp
		steps      []readStep
		wantProbes int32
	}{
		{
			name:       "max age zero never reuses",
			maxAge:     0,
			resp:       []probeResp{{usage: usage}},
			steps:      []readStep{{}, {}},
			wantProbes: 2,
		},
		{
			name:       "younger than max age reuses",
			maxAge:     10 * time.Second,
			resp:       []probeResp{{usage: usage}},
			steps:      []readStep{{}, {advance: 5 * time.Second, cached: true}},
			wantProbes: 1,
		},
		{
			name:       "at max age re-reads",
			maxAge:     10 * time.Second,
			resp:       []probeResp{{usage: usage}},
			steps:      []readStep{{}, {advance: 10 * time.Second}},
			wantProbes: 2,
		},
		{
			name:       "failed read is not reused",
			maxAge:     time.Minute,
			resp:       []probeResp{{err: probeErr}, {usage: usage}},
			steps:      []readStep{{wantErr: probeErr}, {}},
			wantProbes: 2,
		},
		{
			name:       "evict forces new read",
			maxAge:     time.Hour,
			resp:       []probeResp{{usage: usage}},
			steps:      []readStep{{}, {evict: true}},
			wantProbes: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &fakeProv{resp: tc.resp}
				rd := NewReader(context.Background(), Options{Timeout: time.Hour})
				a := &account.Account{Provider: "fake", Name: "a"}
				for i, st := range tc.steps {
					if st.advance > 0 {
						time.Sleep(st.advance)
					}
					if st.evict {
						rd.Evict(a.ID())
					}
					res, cached, err := rd.Read(context.Background(), a, p, tc.maxAge)
					if err != nil {
						t.Fatalf("step %d: outer error: %v", i, err)
					}
					if cached != st.cached {
						t.Fatalf("step %d: cached=%v, want %v", i, cached, st.cached)
					}
					if st.wantErr != nil {
						if !errors.Is(res.Err, st.wantErr) {
							t.Fatalf("step %d: err=%v, want %v", i, res.Err, st.wantErr)
						}
						continue
					}
					if res.Err != nil || res.Usage != usage {
						t.Fatalf("step %d: result %+v", i, res)
					}
				}
				if got := p.probes.Load(); got != tc.wantProbes {
					t.Fatalf("probes=%d, want %d", got, tc.wantProbes)
				}
			})
		})
	}
}

func TestReadCoalescesConcurrentCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		usage := &window.Usage{Session: window.Window{Name: "five_hour", UsedPercent: 42, HasUsed: true}}
		gate := make(chan struct{})
		started := make(chan struct{}, 1)
		p := &fakeProv{resp: []probeResp{{usage: usage}}, gate: gate, started: started}
		rd := NewReader(context.Background(), Options{Timeout: time.Hour})
		a := &account.Account{Provider: "fake", Name: "a"}
		const callers = 5
		type outcome struct {
			res    Result
			cached bool
			err    error
		}
		out := make(chan outcome, callers)
		for range callers {
			go func() {
				res, cached, err := rd.Read(context.Background(), a, p, time.Minute)
				out <- outcome{res, cached, err}
			}()
		}
		<-started
		synctest.Wait()
		close(gate)
		for i := range callers {
			o := <-out
			if o.err != nil || o.cached || o.res.Err != nil || o.res.Usage != usage {
				t.Fatalf("caller %d: %+v", i, o)
			}
		}
		if got := p.probes.Load(); got != 1 {
			t.Fatalf("probes=%d, want 1", got)
		}
	})
}

func TestReadCanceledCallerReturnsContextErr(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		usage := &window.Usage{Session: window.Window{Name: "five_hour", UsedPercent: 42, HasUsed: true}}
		gate := make(chan struct{})
		started := make(chan struct{}, 1)
		p := &fakeProv{resp: []probeResp{{usage: usage}}, gate: gate, started: started}
		rd := NewReader(context.Background(), Options{Timeout: time.Hour})
		a := &account.Account{Provider: "fake", Name: "a"}
		type outcome struct {
			res    Result
			cached bool
			err    error
		}
		aCtx, cancelA := context.WithCancel(context.Background())
		aOut := make(chan outcome, 1)
		bOut := make(chan outcome, 1)
		go func() {
			res, cached, err := rd.Read(aCtx, a, p, time.Minute)
			aOut <- outcome{res, cached, err}
		}()
		go func() {
			res, cached, err := rd.Read(context.Background(), a, p, time.Minute)
			bOut <- outcome{res, cached, err}
		}()
		<-started
		synctest.Wait()
		cancelA()
		aRes := <-aOut
		if !errors.Is(aRes.err, context.Canceled) || aRes.cached || aRes.res.Usage != nil {
			t.Fatalf("canceled caller: %+v", aRes)
		}
		close(gate)
		bRes := <-bOut
		if bRes.err != nil || bRes.cached || bRes.res.Err != nil || bRes.res.Usage != usage {
			t.Fatalf("remaining caller: %+v", bRes)
		}
		if got := p.probes.Load(); got != 1 {
			t.Fatalf("probes=%d, want 1", got)
		}
	})
}

func TestReadTimeoutBoundsProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 30 * time.Second
		gate := make(chan struct{})
		p := &fakeProv{gate: gate}
		rd := NewReader(context.Background(), Options{Timeout: timeout})
		a := &account.Account{Provider: "fake", Name: "a"}
		res, cached, err := rd.Read(context.Background(), a, p, time.Minute)
		if err != nil {
			t.Fatalf("outer error: %v", err)
		}
		if cached || !errors.Is(res.Err, context.DeadlineExceeded) {
			t.Fatalf("result %+v cached=%v", res, cached)
		}
		if res.Took != timeout {
			t.Fatalf("took %v, want %v", res.Took, timeout)
		}
		if got := p.probes.Load(); got != 1 {
			t.Fatalf("probes=%d, want 1", got)
		}
	})
}
