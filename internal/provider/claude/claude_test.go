package claude

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
)

func newAccount(t *testing.T, expires time.Time) *account.Account {
	t.Helper()
	t.Setenv("AISK_HOME", t.TempDir())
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
