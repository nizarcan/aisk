package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/fsutil"
	"github.com/nizarcan/aisk/internal/live"
	"github.com/nizarcan/aisk/internal/provider"
	"github.com/nizarcan/aisk/internal/window"
)

// maxRetry caps the doubling wait between failing checks.
const maxRetry = 10 * time.Minute

// Options configure a Monitor.
type Options struct {
	// Rules holds the opted-in accounts, keyed by account ID.
	Rules map[string]Rules
	// Interval is how often each of them is checked. Providers with a longer
	// provider.ReadInterval are read only that often.
	Interval time.Duration
	Reader   *live.Reader
	// Send delivers one message.
	Send   func(ctx context.Context, text string) error
	Logger *slog.Logger
	// Now, Account and Provider default to the real clock, account.Get and
	// provider.Get (tests inject fakes).
	Now      func() time.Time
	Account  func(id string) (*account.Account, error)
	Provider func(id string) (provider.Provider, error)
}

// Monitor watches the opted-in accounts and sends their alerts.
type Monitor struct {
	opts Options

	mu     sync.Mutex
	health map[string]bool
}

// NewMonitor builds a monitor with defaults filled in.
func NewMonitor(opts Options) *Monitor {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Account == nil {
		opts.Account = account.Get
	}
	if opts.Provider == nil {
		opts.Provider = provider.Get
	}
	return &Monitor{opts: opts, health: map[string]bool{}}
}

// Health reports, per checked account, whether its last check worked: usage
// read, every configured window found, and due alerts delivered.
func (m *Monitor) Health() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.health)
}

// Run watches every account until ctx ends.
func (m *Monitor) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for id, rules := range m.opts.Rules {
		w := &watcher{Monitor: m, id: id, rules: rules}
		wg.Go(func() { w.run(ctx) })
	}
	wg.Wait()
}

func (m *Monitor) setHealth(id string, ok bool) {
	m.mu.Lock()
	m.health[id] = ok
	m.mu.Unlock()
}

// watcher watches one account.
type watcher struct {
	*Monitor
	id    string
	rules Rules
	// sent is the last alert per window name, loaded by the first check.
	sent map[string]mark
}

func (w *watcher) run(ctx context.Context) {
	log := w.opts.Logger.With("account", w.id)
	wait, lastErr := w.opts.Interval, ""
	for {
		err := w.check(ctx)
		if ctx.Err() != nil {
			return
		}
		w.setHealth(w.id, err == nil)
		if err != nil {
			wait = max(w.opts.Interval, min(2*wait, maxRetry))
			if err.Error() != lastErr {
				log.Warn("usage alert check failed", "err", err)
			}
			lastErr = err.Error()
		} else {
			if lastErr != "" {
				log.Info("usage alert check recovered")
			}
			wait, lastErr = w.opts.Interval, ""
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// check reads the usage once and sends the alerts that are due. An alert that
// cannot be delivered is not marked as sent, so the next check sends it again,
// with fresh numbers, for as long as its window runs.
func (w *watcher) check(ctx context.Context) error {
	a, err := w.opts.Account(w.id)
	if err != nil {
		return err
	}
	p, err := w.opts.Provider(a.Provider)
	if err != nil {
		return err
	}
	if w.sent == nil {
		w.sent = loadSent(a)
	}
	res, _, err := w.opts.Reader.Read(ctx, a, p, provider.ReadInterval(p))
	if err != nil {
		return err
	}
	if res.Err != nil {
		return fmt.Errorf("reading usage: %w", res.Err)
	}

	reported := slices.Collect(res.Usage.All())
	var errs []error
	changed := false
	for _, name := range w.rules.windows() {
		i := slices.IndexFunc(reported, func(win window.Window) bool { return win.Name == name })
		if i < 0 {
			errs = append(errs, fmt.Errorf("%s reports no window %q", w.id, name))
			continue
		}
		win, now, last := reported[i], w.opts.Now(), w.sent[name]
		next, mention, due := w.rules.advance(last, win, now)
		if due {
			if err := w.opts.Send(ctx, message(w.id, win, mention, now)); err != nil {
				errs = append(errs, err)
				continue
			}
			w.opts.Logger.Info("usage alert sent", "account", w.id, "window", name, "used_percent", win.UsedPercent, "threshold", next.Level)
		}
		if next != last {
			w.sent[name] = next
			changed = true
		}
	}
	if changed {
		if err := saveSent(a, w.sent); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sentFile is separate from the engine's state.json, whose changes wake the
// account's keepalive worker.
func sentFile(a *account.Account) string { return filepath.Join(a.StateDir(), "alerts.json") }

// loadSent reads the alerts sent before a restart. An unreadable file counts as
// empty: the worst case is one repeated alert per window.
func loadSent(a *account.Account) map[string]mark {
	sent := map[string]mark{}
	raw, err := os.ReadFile(sentFile(a))
	if err != nil || json.Unmarshal(raw, &sent) != nil || sent == nil {
		return map[string]mark{}
	}
	return sent
}

func saveSent(a *account.Account, sent map[string]mark) error {
	raw, err := json.MarshalIndent(sent, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(a.StateDir(), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(sentFile(a), append(raw, '\n'), 0o600)
}
