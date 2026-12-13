package codex

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
)

func jwt(exp time.Time) string {
	payload := fmt.Sprintf(`{"exp":%d,"https://api.openai.com/auth":{"chatgpt_plan_type":"plus"}}`, exp.Unix())
	return "x." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".y"
}

func newAccount(t *testing.T, exp time.Time) *account.Account {
	t.Helper()
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "codex", Name: "test"}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	auth := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"account_id":"acct"}}`, jwt(exp))
	os.WriteFile(filepath.Join(a.HomeDir(), "auth.json"), []byte(auth), 0o600)
	return a
}

func TestProbe(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer x.") || r.Header.Get("ChatGPT-Account-Id") != "acct" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"plan_type":"plus","rate_limit":{"allowed":true,"limit_reached":false,
"primary_window":{"used_percent":3,"limit_window_seconds":18000,"reset_after_seconds":17994,"reset_at":1796529284},
"secondary_window":{"used_percent":25,"limit_window_seconds":604800,"reset_at":1796943968}},"rate_limit_reached_type":null}`))
	}))
	defer srv.Close()
	t.Setenv("AISK_CODEX_USAGE_URL", srv.URL)
	u, err := adapter{}.Probe(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if u.Session.UsedPercent != 3 || u.Session.ResetsAt.Unix() != 1796529284 || u.Session.Limited {
		t.Fatalf("session %+v", u.Session)
	}
	if len(u.Others) != 1 || u.Others[0].UsedPercent != 25 {
		t.Fatalf("others %+v", u.Others)
	}
}

func TestProbeLimitReached(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"rate_limit":{"limit_reached":true,"primary_window":{"used_percent":80,"reset_at":1796529284}},"rate_limit_reached_type":null}`))
	}))
	defer srv.Close()
	t.Setenv("AISK_CODEX_USAGE_URL", srv.URL)
	u, err := adapter{}.Probe(context.Background(), a)
	if err != nil || !u.Session.Limited {
		t.Fatalf("limit not applied: %+v %v", u, err)
	}
}

func TestProbeExpired(t *testing.T) {
	a := newAccount(t, time.Now().Add(-time.Hour))
	if _, err := (adapter{}).Probe(context.Background(), a); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("got %v", err)
	}
}

func TestProbeAPIKeyOnly(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	os.WriteFile(filepath.Join(a.HomeDir(), "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-x","tokens":null}`), 0o600)
	if _, err := (adapter{}).Probe(context.Background(), a); !errors.Is(err, provider.ErrNotLoggedIn) {
		t.Fatalf("got %v", err)
	}
}

func TestPing(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "codex")
	script := `#!/bin/sh
if [ "$1" = debug ]; then cat ` + catalogFile(t) + `; exit 0; fi
echo "$CODEX_HOME $*" > ` + log + `
echo '{"type":"thread.started","thread_id":"t"}'
echo '{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"hi"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":1}}'
`
	os.WriteFile(bin, []byte(script), 0o755)
	a.CLI = bin
	res, err := adapter{}.Ping(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reply != "hi" {
		t.Fatalf("reply %q", res.Reply)
	}
	raw, _ := os.ReadFile(log)
	got := string(raw)
	if !strings.HasPrefix(got, a.HomeDir()+" exec --ephemeral") || !strings.Contains(got, "--model gpt-6-luna") {
		t.Fatalf("args %q", got)
	}
}

func TestPingFailure(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	bin := filepath.Join(t.TempDir(), "codex")
	os.WriteFile(bin, []byte(`#!/bin/sh
if [ "$1" = debug ]; then cat `+catalogFile(t)+`; exit 0; fi
echo '{"type":"turn.failed","error":{"message":"usage limit reached"}}'
exit 1
`), 0o755)
	a.CLI = bin
	if _, err := (adapter{}).Ping(context.Background(), a); err == nil || !strings.Contains(err.Error(), "usage limit reached") {
		t.Fatalf("got %v", err)
	}
}

const sampleCatalog = `{"models":[
{"slug":"gpt-6.2-sol","visibility":"list","upgrade":null},
{"slug":"gpt-6-luna","visibility":"list","upgrade":null},
{"slug":"gpt-5.6-luna","visibility":"list","upgrade":null},
{"slug":"gpt-6.10-luna","visibility":"hide","upgrade":null},
{"slug":"gpt-6.5-luna","visibility":"list","upgrade":{"model":"gpt-6-luna"}},
{"slug":"gpt-6-luna-mini","visibility":"list","upgrade":null}]}`

func catalogFile(t *testing.T) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "catalog.json")
	os.WriteFile(f, []byte(sampleCatalog), 0o644)
	return f
}

func TestResolveModel(t *testing.T) {
	a := newAccount(t, time.Now().Add(time.Hour))
	cli := filepath.Join(t.TempDir(), "codex")
	os.WriteFile(cli, []byte("#!/bin/sh\ncat "+catalogFile(t)+"\n"), 0o755)
	cases := map[string]string{
		"luna":          "gpt-6-luna", // newest listed, non-retiring; hidden 6.10 and retiring 6.5 skipped
		"sol":           "gpt-6.2-sol",
		"gpt-5.6-luna":  "gpt-5.6-luna", // full names pass through
		"gpt-6.1-terra": "gpt-6.1-terra",
	}
	for in, want := range cases {
		got, err := resolveModel(context.Background(), a, cli, in, false)
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := resolveModel(context.Background(), a, cli, "astra", false); err == nil {
		t.Error("astra: expected an error for an unknown family")
	}
}

func TestVersionOrdering(t *testing.T) {
	if provider.CompareVersion([]int{6, 1}, []int{6}) <= 0 ||
		provider.CompareVersion([]int{5, 6}, []int{6}) >= 0 ||
		provider.CompareVersion([]int{6, 10}, []int{6, 2}) <= 0 {
		t.Fatal("version ordering wrong")
	}
}

func TestLoginInfo(t *testing.T) {
	a := newAccount(t, time.Date(2026, 12, 15, 22, 53, 0, 0, time.UTC))
	id := "x." + base64.RawURLEncoding.EncodeToString([]byte(
		`{"exp":1,"https://api.openai.com/auth":{"chatgpt_subscription_active_until":"2026-12-10T21:34:27+00:00"}}`)) + ".y"
	auth := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":%q,"account_id":"acct"}}`,
		jwt(time.Date(2026, 12, 15, 22, 53, 0, 0, time.UTC)), id)
	os.WriteFile(filepath.Join(a.HomeDir(), "auth.json"), []byte(auth), 0o600)
	info, err := adapter{}.LoginInfo(a)
	if err != nil {
		t.Fatal(err)
	}
	if info.Plan != "plus" || !info.LoginExpiresAt.IsZero() || info.Note == "" ||
		info.TokenExpiresAt.Day() != 15 || info.SubscriptionUntil.Day() != 10 {
		t.Fatalf("info %+v", info)
	}
}
