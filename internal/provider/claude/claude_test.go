package claude

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
)

// fakeKeychain is an in-memory Keychain (service -> secret) that records
// the account each call used.
type fakeKeychain struct {
	items map[string]string
	accts []string
}

func (f *fakeKeychain) Read(service, acct string) ([]byte, error) {
	f.accts = append(f.accts, acct)
	if s, ok := f.items[service]; ok {
		return []byte(s), nil
	}
	return nil, errNoKeychainItem
}

func (f *fakeKeychain) Write(service, acct string, secret []byte) error {
	f.accts = append(f.accts, acct)
	f.items[service] = string(secret)
	return nil
}

func (f *fakeKeychain) Delete(service, acct string) error {
	f.accts = append(f.accts, acct)
	if _, ok := f.items[service]; !ok {
		return errNoKeychainItem
	}
	delete(f.items, service)
	return nil
}

// stubKeychain replaces the Keychain with the given items for the test.
func stubKeychain(t *testing.T, items map[string]string) *fakeKeychain {
	t.Helper()
	if items == nil {
		items = map[string]string{}
	}
	f := &fakeKeychain{items: items}
	old := kc
	kc = f
	t.Cleanup(func() { kc = old })
	return f
}

func newAccount(t *testing.T, expires time.Time) *account.Account {
	t.Helper()
	t.Setenv("AISK_HOME", t.TempDir())
	stubKeychain(t, nil)
	a := &account.Account{Provider: "claude", Name: "test"}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	creds := `{"claudeAiOauth":{"accessToken":"tok","expiresAt":` + strconv.FormatInt(expires.UnixMilli(), 10) + `,"subscriptionType":"pro"}}`
	if err := os.WriteFile(filepath.Join(a.HomeDir(), ".credentials.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	return a
}

const sample = `{"five_hour":{"utilization":35.0,"utilization_precise":34.8,"resets_at":"2026-12-05T14:00:00.366608+00:00","locked_reason":null},
"seven_day":{"utilization":7.0,"resets_at":"2026-12-11T15:00:00.366636+00:00"},"seven_day_opus":null}`

func TestProbe(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("anthropic-beta") == "" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(sample))
	}))
	defer srv.Close()
	t.Setenv("AISK_CLAUDE_USAGE_URL", srv.URL)

	u, err := adapter{}.Probe(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if u.Session.UsedPercent != 34.8 || u.Session.ResetsAt.UTC().Hour() != 14 || u.Session.Limited {
		t.Fatalf("session %+v", u.Session)
	}
	if len(u.Others) != 1 || u.Others[0].Name != "seven_day" {
		t.Fatalf("others %+v", u.Others)
	}
}

func TestProbeExpiredToken(t *testing.T) {
	a := newAccount(t, time.Now().Add(-time.Minute))
	_, err := adapter{}.Probe(context.Background(), a)
	if !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("got %v", err)
	}
}

func TestProbe401IsAuthExpired(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer srv.Close()
	t.Setenv("AISK_CLAUDE_USAGE_URL", srv.URL)
	if _, err := (adapter{}).Probe(context.Background(), a); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("got %v", err)
	}
}

func TestPingWithFakeCLI(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	bin := filepath.Join(t.TempDir(), "claude")
	// The fake checks it got the account's config dir and print mode, and
	// creates the per-project directory the real CLI leaves behind.
	script := `#!/bin/sh
[ -n "$CLAUDE_CONFIG_DIR" ] || { echo "no config dir" >&2; exit 3; }
[ "$1" = "-p" ] || exit 4
mkdir -p "$CLAUDE_CONFIG_DIR/projects/x"
key=$(pwd | sed 's/[^A-Za-z0-9]/-/g')
mkdir -p "$CLAUDE_CONFIG_DIR/projects/$key/memory"
echo '{"result":"Hi","is_error":false,"total_cost_usd":0.0001}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a.CLI = bin
	res, err := adapter{}.Ping(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reply != "Hi" || res.CostUSD == nil || *res.CostUSD != 0.0001 {
		t.Fatalf("result %+v", res)
	}
	entries, _ := os.ReadDir(filepath.Join(a.HomeDir(), "projects"))
	if len(entries) != 1 || entries[0].Name() != "x" {
		t.Fatalf("project dir for the workdir was not removed: %v", entries)
	}
}

func TestPingError(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	bin := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(bin, []byte("#!/bin/sh\necho '{\"result\":\"Invalid API key\",\"is_error\":true}'\nexit 1\n"), 0o755)
	a.CLI = bin
	if _, err := (adapter{}).Ping(context.Background(), a); err == nil {
		t.Fatal("expected an error")
	}
}

// fakeAuthCLI writes a claude CLI that counts its runs in a file and, when
// renew is set, rewrites the credentials like Claude Code does on start-up.
func fakeAuthCLI(t *testing.T, a *account.Account, renew bool) (count func() int) {
	t.Helper()
	dir := t.TempDir()
	bin, runs := filepath.Join(dir, "claude"), filepath.Join(dir, "runs")
	creds := `{"claudeAiOauth":{"accessToken":"new","expiresAt":` + strconv.FormatInt(time.Now().Add(8*time.Hour).UnixMilli(), 10) + `}}`
	script := `#!/bin/sh
echo x >> '` + runs + `'
[ "$1 $2 $3" = "auth status --text" ] || exit 4 # --json does not renew
[ -z "$CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC" ] || exit 5
`
	if renew {
		script += `printf '%s' '` + creds + `' > "$CLAUDE_CONFIG_DIR/.credentials.json"` + "\n"
	}
	script += `echo '{"loggedIn":true}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a.CLI = bin
	return func() int {
		raw, _ := os.ReadFile(runs)
		return len(raw) / 2
	}
}

func TestProbeFreshRenewsExpiredToken(t *testing.T) {
	a := newAccount(t, time.Now().Add(-time.Hour))
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1") // must not reach the CLI
	runs := fakeAuthCLI(t, a, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer new" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(sample))
	}))
	defer srv.Close()
	t.Setenv("AISK_CLAUDE_USAGE_URL", srv.URL)

	u, refreshed, err := provider.ProbeFresh(context.Background(), adapter{}, a)
	if err != nil || !refreshed || u.Session.UsedPercent != 34.8 {
		t.Fatalf("u=%v refreshed=%v err=%v", u, refreshed, err)
	}
	// Fresh now: no further CLI runs.
	if _, refreshed, err := provider.ProbeFresh(context.Background(), adapter{}, a); err != nil || refreshed || runs() != 1 {
		t.Fatalf("refreshed=%v err=%v runs=%d", refreshed, err, runs())
	}
}

func TestRefreshFailureHoldsOff(t *testing.T) {
	a := newAccount(t, time.Now().Add(-time.Hour))
	runs := fakeAuthCLI(t, a, false)
	_, _, err := provider.ProbeFresh(context.Background(), adapter{}, a)
	var re *provider.RefreshError
	if !errors.As(err, &re) || !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("got %v", err)
	}
	if _, _, err := provider.ProbeFresh(context.Background(), adapter{}, a); !errors.As(err, &re) || runs() != 1 {
		t.Fatalf("second attempt should not run the CLI: err=%v runs=%d", err, runs())
	}
}

func TestRefreshSkipsUnexpiredToken(t *testing.T) {
	// A 401 with a token that has not expired: the CLI would not renew it.
	a := newAccount(t, time.Now().Add(time.Hour))
	runs := fakeAuthCLI(t, a, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer srv.Close()
	t.Setenv("AISK_CLAUDE_USAGE_URL", srv.URL)
	if _, _, err := provider.ProbeFresh(context.Background(), adapter{}, a); !errors.Is(err, provider.ErrAuthExpired) || runs() != 0 {
		t.Fatalf("err=%v runs=%d", err, runs())
	}
}

func TestConfirmAt(t *testing.T) {
	ping := time.Date(2026, 12, 5, 14, 1, 0, 0, time.UTC)
	if got := (adapter{}).ConfirmAt(ping); !got.Equal(time.Date(2026, 12, 5, 15, 5, 0, 0, time.UTC)) {
		t.Fatalf("got %s", got)
	}
}

func TestLoginInfo(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	refresh := time.Date(2027, 1, 2, 17, 3, 7, 0, time.UTC)
	creds := `{"claudeAiOauth":{"accessToken":"tok","expiresAt":1796541547171,"refreshTokenExpiresAt":` +
		strconv.FormatInt(refresh.UnixMilli(), 10) + `,"subscriptionType":"team"}}`
	os.WriteFile(filepath.Join(a.HomeDir(), ".credentials.json"), []byte(creds), 0o600)
	info, err := adapter{}.LoginInfo(a)
	if err != nil {
		t.Fatal(err)
	}
	if info.Plan != "team" || !info.LoginExpiresAt.Equal(refresh) || info.TokenExpiresAt.UnixMilli() != 1796541547171 {
		t.Fatalf("info %+v", info)
	}
}

func TestKeychainServiceName(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "claude", Name: "work"}
	sum := sha256.Sum256([]byte(a.HomeDir()))
	if got, want := keychainServiceFor(a), "Claude Code-credentials-"+hex.EncodeToString(sum[:])[:8]; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// The default ~/.claude login has no CLAUDE_CONFIG_DIR and no suffix.
	adopted := &account.Account{Provider: "claude", Name: "me", Adopted: true}
	if got := keychainServiceFor(adopted); got != "Claude Code-credentials" {
		t.Fatalf("adopted default: got %q", got)
	}
	custom := &account.Account{Provider: "claude", Name: "x", Adopted: true, ConfigDir: "/opt/claude"}
	sum = sha256.Sum256([]byte("/opt/claude"))
	if got, want := keychainServiceFor(custom), "Claude Code-credentials-"+hex.EncodeToString(sum[:])[:8]; got != want {
		t.Fatalf("adopted custom: got %q, want %q", got, want)
	}
}

func TestCredentialsFromKeychain(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	t.Setenv("USER", "someone")
	a := &account.Account{Provider: "claude", Name: "work"}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	// No .credentials.json: the Keychain alone must be enough.
	f := stubKeychain(t, map[string]string{
		keychainServiceFor(a): `{"claudeAiOauth":{"accessToken":"kc","subscriptionType":"max"}}`,
	})
	info, err := adapter{}.LoginInfo(a)
	if err != nil {
		t.Fatal(err)
	}
	if info.Plan != "max" {
		t.Fatalf("info %+v", info)
	}
	if len(f.accts) != 1 || f.accts[0] != "someone" {
		t.Fatalf("keychain accounts %v", f.accts)
	}
}

func TestCopyAndDropLogin(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	from := &account.Account{Provider: "claude", Name: "old"}
	to := &account.Account{Provider: "claude", Name: "new"}
	secret := `{"claudeAiOauth":{"accessToken":"kc"}}`
	f := stubKeychain(t, map[string]string{keychainServiceFor(from): secret})

	copied, err := adapter{}.CopyLogin(from, to)
	if err != nil || !copied {
		t.Fatalf("copied=%v err=%v", copied, err)
	}
	if f.items[keychainServiceFor(to)] != secret {
		t.Fatalf("new item %q", f.items[keychainServiceFor(to)])
	}
	if err := (adapter{}).DropLogin(from); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.items[keychainServiceFor(from)]; ok {
		t.Fatal("old item kept")
	}
	// Dropping a missing item is fine; nothing to copy is not an error.
	if err := (adapter{}).DropLogin(from); err != nil {
		t.Fatal(err)
	}
	if copied, err := (adapter{}).CopyLogin(from, to); err != nil || copied {
		t.Fatalf("copied=%v err=%v", copied, err)
	}
}

func TestAdoptedLoginIsNeverMoved(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	from := &account.Account{Provider: "claude", Name: "old", Adopted: true}
	to := &account.Account{Provider: "claude", Name: "new", Adopted: true}
	f := stubKeychain(t, map[string]string{keychainService: "x"})
	if copied, err := (adapter{}).CopyLogin(from, to); err != nil || copied {
		t.Fatalf("copied=%v err=%v", copied, err)
	}
	if err := (adapter{}).DropLogin(from); err != nil {
		t.Fatal(err)
	}
	if f.items[keychainService] != "x" || len(f.accts) != 0 {
		t.Fatalf("adopted Keychain item touched: %v %v", f.items, f.accts)
	}
}

func TestCredentialsMissingEverywhere(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "claude", Name: "work"}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	stubKeychain(t, nil)
	_, err := readCredentials(a)
	if !errors.Is(err, provider.ErrNotLoggedIn) {
		t.Fatalf("got %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, keychainServiceFor(a)) || !strings.Contains(msg, ".credentials.json") {
		t.Fatalf("error should name both sources: %v", err)
	}
}

func TestCredentialsFallBackToFileWithoutKeychain(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	old := kc
	kc = nil // Linux and other systems without a Keychain
	t.Cleanup(func() { kc = old })
	if _, err := readCredentials(a); err != nil {
		t.Fatal(err)
	}
}

func TestBuildSecurityWriteLineNeverLeaksToArgv(t *testing.T) {
	// Small secret uses hex (-X).
	line, err := buildSecurityWriteLine("Claude Code-credentials-12345678", "alice", []byte(`{"claudeAiOauth":{"accessToken":"tok"}}`))
	if err != nil || !strings.Contains(line, "-X ") {
		t.Fatalf("small secret: line=%q err=%v", line, err)
	}
	// Large JSON (>2000 bytes so hex exceeds 4000) falls back to single-quoted -w over stdin.
	big := `{"claudeAiOauth":{"accessToken":"` + strings.Repeat("a", 2500) + `"}}`
	line, err = buildSecurityWriteLine("Claude Code-credentials-12345678", "alice", []byte(big))
	if err != nil || !strings.Contains(line, "-w '") || len(line) >= securityLineMax {
		t.Fatalf("large secret: len=%d err=%v", len(line), err)
	}
	// Oversized secret (>4000 bytes) fails safely instead of leaking on argv.
	huge := `{"claudeAiOauth":{"accessToken":"` + strings.Repeat("a", 5000) + `"}}`
	if _, err := buildSecurityWriteLine("Claude Code-credentials-12345678", "alice", []byte(huge)); err == nil {
		t.Fatal("expected error for oversized secret")
	}
}
