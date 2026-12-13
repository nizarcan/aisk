package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/window"
)

func TestEnvFilteredStripsAndDeduplicates(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret")
	t.Setenv("KEEP_ME", "yes")
	t.Setenv("OVERRIDE_ME", "old")
	t.Setenv("PATH", "/usr/bin:/usr/bin:/bin")

	env := EnvFiltered("/custom/bin/claude", []string{"ANTHROPIC_API_KEY"}, "OVERRIDE_ME=new", "EXTRA=1")
	m := map[string]string{}
	counts := map[string]int{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
		counts[k]++
	}
	if _, ok := m["ANTHROPIC_API_KEY"]; ok {
		t.Fatal("ANTHROPIC_API_KEY should have been stripped")
	}
	if m["KEEP_ME"] != "yes" || m["OVERRIDE_ME"] != "new" || m["EXTRA"] != "1" {
		t.Fatalf("unexpected env values: %+v", m)
	}
	if counts["OVERRIDE_ME"] != 1 || counts["PATH"] != 1 {
		t.Fatalf("duplicate keys in env: %+v", counts)
	}
	parts := strings.Split(m["PATH"], string(os.PathListSeparator))
	if parts[0] != "/custom/bin" {
		t.Fatalf("cli dir not prepended to PATH: %s", m["PATH"])
	}
	seen := map[string]bool{}
	for _, p := range parts {
		if seen[p] {
			t.Fatalf("duplicate PATH entry %q in %s", p, m["PATH"])
		}
		seen[p] = true
	}
}

func TestRunKillsProcessGroupOnTimeout(t *testing.T) {
	t.Parallel()
	// Spawn a child that forks a background sleeper holding stdout open.
	// Without process-group killing, cmd.Run would wait WaitDelay (5s) and leave
	// the sleeper running.
	start := time.Now()
	_, err := Run(context.Background(), 150*time.Millisecond, t.TempDir(), nil, "sh", "-c", "sleep 30 & wait")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("process group kill took too long (%s); child may have been orphaned", elapsed)
	}
}

func TestRunDetachesControllingTerminal(t *testing.T) {
	t.Parallel()
	// Opening /dev/tty in a Setsid child must fail immediately (ENXIO), never
	// stop on SIGTTIN/SIGTTOU when invoked from an interactive terminal.
	res, err := Run(context.Background(), 5*time.Second, t.TempDir(), nil, "sh", "-c", "exec </dev/tty >/dev/null 2>&1; echo ok")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.ExitCode == 0 {
		t.Fatalf("expected /dev/tty open to fail in detached session, got stdout=%q", res.Stdout)
	}
}

func TestRunRespectsParentCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	_, err := Run(ctx, 10*time.Second, t.TempDir(), nil, "sh", "-c", "sleep 30")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestLimitedBufferCapsMemory(t *testing.T) {
	t.Parallel()
	lb := &limitedBuffer{limit: 10}
	n, err := lb.Write([]byte("0123456789abcdef"))
	if err != nil || n != 16 {
		t.Fatalf("Write returned (%d, %v), want (16, nil)", n, err)
	}
	if lb.String() != "0123456789" {
		t.Fatalf("got %q, want 0123456789", lb.String())
	}
}

func TestParseTime(t *testing.T) {
	t.Parallel()
	if !ParseTime("").IsZero() || !ParseTime("not-a-time").IsZero() {
		t.Fatal("invalid time should return zero")
	}
	for _, s := range []string{
		"2026-12-05T14:00:00Z",
		"2026-12-05T14:00:00.366608+00:00",
		"2026-12-05T14:00:00",
	} {
		got := ParseTime(s)
		if got.IsZero() || got.UTC().Hour() != 14 {
			t.Fatalf("ParseTime(%q) = %v", s, got)
		}
	}
}

func TestParseAndCompareVersion(t *testing.T) {
	t.Parallel()
	v1, ok := ParseDottedVersion("6.10")
	if !ok || len(v1) != 2 || v1[0] != 6 || v1[1] != 10 {
		t.Fatalf("got %v %v", v1, ok)
	}
	v2, _ := ParseDottedVersion("6.2")
	v3, _ := ParseDottedVersion("6")
	if CompareVersion(v1, v2) <= 0 || CompareVersion(v2, v3) <= 0 || CompareVersion(v3, v3) != 0 {
		t.Fatal("CompareVersion order wrong")
	}
	if _, ok := ParseDottedVersion(""); ok {
		t.Fatal("empty version accepted")
	}
	if _, ok := ParseDottedVersion("6.-1"); ok {
		t.Fatal("negative version accepted")
	}
}

func TestGetJSON(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "ok" {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte("nope"))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	var out struct{ OK bool }
	if err := GetJSON(context.Background(), srv.URL, map[string]string{"X-Test": "ok"}, &out); err != nil || !out.OK {
		t.Fatalf("GetJSON ok: out=%+v err=%v", out, err)
	}
	err := GetJSON(context.Background(), srv.URL, nil, &out)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusUnauthorized {
		t.Fatalf("expected 401 HTTPError, got %v", err)
	}
}

type stubRefreshProv struct {
	probeErrs  []error
	refreshErr error
	probes     int
	refreshes  int
}

func (s *stubRefreshProv) ID() string                                                  { return "stub" }
func (s *stubRefreshProv) DisplayName() string                                         { return "Stub" }
func (s *stubRefreshProv) DefaultModel() string                                        { return "m" }
func (s *stubRefreshProv) Params() window.Params                                       { return window.Params{} }
func (s *stubRefreshProv) ConfirmAt(p time.Time) time.Time                             { return p }
func (s *stubRefreshProv) Login(context.Context, *account.Account, LoginOptions) error { return nil }
func (s *stubRefreshProv) Ping(context.Context, *account.Account) (*PingResult, error) {
	return nil, nil
}
func (s *stubRefreshProv) Doctor(context.Context, *account.Account) []Check { return nil }
func (s *stubRefreshProv) LoginInfo(*account.Account) (*LoginInfo, error)   { return nil, nil }
func (s *stubRefreshProv) Probe(context.Context, *account.Account) (*window.Usage, error) {
	i := s.probes
	s.probes++
	if i < len(s.probeErrs) && s.probeErrs[i] != nil {
		return nil, s.probeErrs[i]
	}
	return &window.Usage{Session: window.Window{Name: "five_hour"}}, nil
}
func (s *stubRefreshProv) RefreshToken(context.Context, *account.Account) error {
	s.refreshes++
	return s.refreshErr
}

func TestProbeFresh(t *testing.T) {
	t.Parallel()
	a := &account.Account{Provider: "stub", Name: "a"}

	// Expired -> refresh succeeds -> second probe succeeds.
	p := &stubRefreshProv{probeErrs: []error{ErrAuthExpired, nil}}
	u, refreshed, err := ProbeFresh(context.Background(), p, a)
	if err != nil || !refreshed || u == nil || p.refreshes != 1 || p.probes != 2 {
		t.Fatalf("u=%v refreshed=%v err=%v refreshes=%d probes=%d", u, refreshed, err, p.refreshes, p.probes)
	}

	// Expired -> refresh fails -> wraps ErrAuthExpired in *RefreshError.
	p2 := &stubRefreshProv{probeErrs: []error{ErrAuthExpired}, refreshErr: errors.New("boom")}
	_, refreshed, err = ProbeFresh(context.Background(), p2, a)
	var re *RefreshError
	if refreshed || !errors.As(err, &re) || !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected RefreshError wrapping ErrAuthExpired, got refreshed=%v err=%v", refreshed, err)
	}
}

func TestCheckCLI(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "mycli")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '1.2.3'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &account.Account{Provider: "stub", Name: "a", CLI: bin}
	cli, chk, ok := CheckCLI(context.Background(), a, "stub", "mycli", nil)
	if !ok || !chk.OK || cli != bin || !strings.Contains(chk.Detail, "1.2.3") {
		t.Fatalf("CheckCLI: cli=%q chk=%+v ok=%v", cli, chk, ok)
	}
}
