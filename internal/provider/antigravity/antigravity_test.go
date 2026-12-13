package antigravity

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
)

const sampleUsageJSON = `{
  "conversation_id": "",
  "status": "SUCCESS",
  "command": {
    "name": "usage",
    "data": {
      "groups": [
        {
          "name": "Gemini Models",
          "buckets": [
            {"id": "gemini-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0.9978, "reset_time": "2026-12-20T09:16:04Z"},
            {"id": "gemini-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 0.9914, "reset_time": "2026-12-13T14:16:04Z"}
          ]
        },
        {
          "name": "Claude and GPT models",
          "buckets": [
            {"id": "3p-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 1},
            {"id": "3p-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 0.5, "reset_time": "2026-12-13T15:00:00Z"}
          ]
        }
      ]
    }
  }
}`

const sampleModelsOutput = `Fetching available models...
gemini-4-neon-high	Gemini 4 Neon (High)
gemini-4-neon-low	Gemini 4 Neon (Low)
gemini-4-hydrogen-high	Gemini 4 Hydrogen (High)
gemini-4-hydrogen-medium	Gemini 4 Hydrogen (Medium)
gemini-4-hydrogen-low	Gemini 4 Hydrogen (Low)
gemini-5-hydrogen-medium	Gemini 5 Hydrogen (Medium)
gemini-5-hydrogen-low	Gemini 5 Hydrogen (Low)
claude-sonnet-5-5-low	Claude Sonnet 5.5 (Low)
`

func newAccount(t *testing.T) *account.Account {
	t.Helper()
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "antigravity", Name: "test"}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(a.HomeDir(), ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tok := `{"token":{"access_token":"tok","refresh_token":"ref","expiry":"2026-12-13T10:10:17Z"},"auth_method":"consumer","unified":true,"tier_display_name":"Google AI Ultra"}`
	if err := os.WriteFile(filepath.Join(dir, "antigravity-oauth-token-unified"), []byte(tok), 0o600); err != nil {
		t.Fatal(err)
	}
	return a
}

func fakeCLI(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestProbeGeminiDefault(t *testing.T) {
	a := newAccount(t)
	a.CLI = fakeCLI(t, `cat <<'EOF'
`+sampleUsageJSON+`
EOF
`)
	u, err := adapter{}.Probe(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if u.Session.Name != "gemini-5h" || u.Session.UsedPercent != 0.86 || !u.Session.HasUsed || u.Session.Limited {
		t.Fatalf("session %+v", u.Session)
	}
	if u.Session.ResetsAt.UTC().Format(time.RFC3339) != "2026-12-13T14:16:04Z" {
		t.Fatalf("resets_at %v", u.Session.ResetsAt)
	}
	if len(u.Others) != 3 {
		t.Fatalf("others len %d: %+v", len(u.Others), u.Others)
	}
}

func TestProbeThirdPartyModelTracks3pSession(t *testing.T) {
	a := newAccount(t)
	a.Model = "claude-sonnet-5-5-low"
	a.CLI = fakeCLI(t, `cat <<'EOF'
`+sampleUsageJSON+`
EOF
`)
	u, err := adapter{}.Probe(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if u.Session.Name != "3p-5h" || u.Session.UsedPercent != 50 {
		t.Fatalf("expected 3p-5h session at 50%%, got %+v", u.Session)
	}
}

func TestProbeLimitReached(t *testing.T) {
	a := newAccount(t)
	a.CLI = fakeCLI(t, `echo '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2026-12-13T14:16:04Z"}]}]}}}'`)
	u, err := adapter{}.Probe(context.Background(), a)
	if err != nil || !u.Session.Limited || u.Session.UsedPercent != 100 {
		t.Fatalf("expected limited session, got %+v %v", u, err)
	}
}

func TestProbeNotSignedIn(t *testing.T) {
	a := newAccount(t)
	a.CLI = fakeCLI(t, `echo "Error: Please sign in to view account usage." >&2; exit 1`)
	if _, err := (adapter{}).Probe(context.Background(), a); !errors.Is(err, provider.ErrNotLoggedIn) {
		t.Fatalf("expected ErrNotLoggedIn, got %v", err)
	}
}

func TestProbeNoFiveHourBucket(t *testing.T) {
	a := newAccount(t)
	a.CLI = fakeCLI(t, `echo '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":1}]}]}}}'`)
	if _, err := (adapter{}).Probe(context.Background(), a); err == nil || !strings.Contains(err.Error(), "gemini-5h") {
		t.Fatalf("expected missing 5h window error, got %v", err)
	}
}

func TestPingAndCleanup(t *testing.T) {
	a := newAccount(t)
	dir := t.TempDir()
	pingLog := filepath.Join(dir, "ping.log")
	cleanLog := filepath.Join(dir, "clean.log")
	a.CLI = fakeCLI(t, `
case "$1" in
  models)
    cat <<'EOF'
`+sampleModelsOutput+`
EOF
    ;;
  conversations)
    echo "$HOME|$AGY_CLI_FORCE_FILE_TOKEN_STORAGE|$*" > `+cleanLog+`
    ;;
  *)
    echo "$HOME|$AGY_CLI_FORCE_FILE_TOKEN_STORAGE|$*" > `+pingLog+`
    printf '%s\n' '{"conversation_id":"conv-123","status":"SUCCESS","response":"hi\n"}'
    ;;
esac
`)
	res, err := adapter{}.Ping(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reply != "hi" || res.Model != "gemini-5-hydrogen-low" {
		t.Fatalf("unexpected ping result: %+v", res)
	}
	gotPing, _ := os.ReadFile(pingLog)
	if !strings.HasPrefix(string(gotPing), a.HomeDir()+"|1|-p ") || !strings.Contains(string(gotPing), "--model gemini-5-hydrogen-low") {
		t.Fatalf("ping invocation: %q", string(gotPing))
	}
	gotClean, _ := os.ReadFile(cleanLog)
	if !strings.Contains(string(gotClean), "conversations clean --yes conv-123") {
		t.Fatalf("cleanup invocation: %q", string(gotClean))
	}
}

func TestPingFailureStillCleansUp(t *testing.T) {
	a := newAccount(t)
	cleanLog := filepath.Join(t.TempDir(), "clean.log")
	a.Model = "gemini-4-hydrogen-low"
	a.CLI = fakeCLI(t, `
if [ "$1" = conversations ]; then
  echo "$*" > `+cleanLog+`
  exit 0
fi
echo '{"conversation_id":"conv-err","status":"ERROR","error":"quota exceeded"}'
exit 1
`)
	if _, err := (adapter{}).Ping(context.Background(), a); err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("expected error, got %v", err)
	}
	gotClean, _ := os.ReadFile(cleanLog)
	if !strings.Contains(string(gotClean), "conversations clean --yes conv-err") {
		t.Fatalf("expected cleanup on error, got %q", string(gotClean))
	}
}

func TestLoginInfo(t *testing.T) {
	a := newAccount(t)
	info, err := adapter{}.LoginInfo(a)
	if err != nil {
		t.Fatal(err)
	}
	if info.Plan != "Google AI Ultra" {
		t.Fatalf("plan %q", info.Plan)
	}
	if info.TokenExpiresAt.UTC().Format(time.RFC3339) != "2026-12-13T10:10:17Z" {
		t.Fatalf("token expiry %v", info.TokenExpiresAt)
	}
	if !info.LoginExpiresAt.IsZero() {
		t.Fatalf("expected zero LoginExpiresAt, got %v", info.LoginExpiresAt)
	}
}

func TestLoginInfoAdoptedKeyringFallback(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "antigravity", Name: "adopted", Adopted: true, ConfigDir: t.TempDir()}
	info, err := adapter{}.LoginInfo(a)
	if err != nil {
		t.Fatalf("adopted keyring fallback should not error, got %v", err)
	}
	if !strings.Contains(info.Note, "keyring") {
		t.Fatalf("unexpected note %q", info.Note)
	}
}

func TestLoginInfoManagedMissing(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "antigravity", Name: "empty"}
	if _, err := (adapter{}).LoginInfo(a); !errors.Is(err, provider.ErrNotLoggedIn) {
		t.Fatalf("expected ErrNotLoggedIn, got %v", err)
	}
}

func TestResolveModelOrder(t *testing.T) {
	a := newAccount(t)
	a.CLI = fakeCLI(t, `cat <<'EOF'
`+sampleModelsOutput+`
EOF
`)
	got, err := resolveModel(context.Background(), a, a.CLI, "hydrogen", false)
	if err != nil || got != "gemini-5-hydrogen-low" {
		t.Fatalf("hydrogen -> %q (%v)", got, err)
	}
	got, err = resolveModel(context.Background(), a, a.CLI, "neon", false)
	if err != nil || got != "gemini-4-neon-low" {
		t.Fatalf("neon -> %q (%v)", got, err)
	}
	got, err = resolveModel(context.Background(), a, a.CLI, "gemini-4-carbon-high", false)
	if err != nil || got != "gemini-4-carbon-high" {
		t.Fatalf("explicit -> %q (%v)", got, err)
	}
}

func TestProbeHandlesBannerAndANSI(t *testing.T) {
	a := newAccount(t)
	a.CLI = fakeCLI(t, `printf '\033[32mFetching usage...\033[0m\n'
cat <<'EOF'
`+sampleUsageJSON+`
EOF
`)
	u, err := adapter{}.Probe(context.Background(), a)
	if err != nil || u.Session.Name != "gemini-5h" {
		t.Fatalf("expected banner/ANSI to be stripped, got u=%+v err=%v", u, err)
	}
}
