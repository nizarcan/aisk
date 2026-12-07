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

// stubKeychain replaces the Keychain with the given items (service ->
// secret) for the test, recording the account each lookup used.
func stubKeychain(t *testing.T, items map[string]string) *[]string {
	t.Helper()
	var accts []string
	old := keychainRead
	keychainRead = func(service, acct string) ([]byte, error) {
		accts = append(accts, acct)
		if s, ok := items[service]; ok {
			return []byte(s), nil
		}
		return nil, errNoKeychainItem
	}
	t.Cleanup(func() { keychainRead = old })
	return &accts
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
	accts := stubKeychain(t, map[string]string{
		keychainServiceFor(a): `{"claudeAiOauth":{"accessToken":"kc","subscriptionType":"max"}}`,
	})
	info, err := adapter{}.LoginInfo(a)
	if err != nil {
		t.Fatal(err)
	}
	if info.Plan != "max" {
		t.Fatalf("info %+v", info)
	}
	if len(*accts) != 1 || (*accts)[0] != "someone" {
		t.Fatalf("keychain accounts %v", *accts)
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
	old := keychainRead
	keychainRead = nil // Linux and other systems without a Keychain
	t.Cleanup(func() { keychainRead = old })
	if _, err := readCredentials(a); err != nil {
		t.Fatal(err)
	}
}
