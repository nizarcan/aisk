package opencodego

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/provider"
)

func newAccount(t *testing.T, adopted bool) *account.Account {
	t.Helper()
	t.Setenv("AISK_HOME", t.TempDir())
	a := &account.Account{Provider: "opencode-go", Name: "test", Adopted: adopted}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestProbe(t *testing.T) {
	a := newAccount(t, true)
	if _, err := (adapter{}).Probe(context.Background(), a); !errors.Is(err, provider.ErrNotLoggedIn) {
		t.Fatalf("missing token: got %v", err)
	}
	os.WriteFile(tokenFile(a), []byte("oc_sk_x\n"), 0o600)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer oc_sk_x" {
			w.WriteHeader(403)
			return
		}
		w.Write([]byte(`{"usage":{"rolling":{"status":"ok","percent":12,"resetsAt":"2026-12-05T20:55:35.000Z"},
"weekly":{"status":"ok","percent":9,"resetsAt":"2026-12-07T00:00:00Z"},"monthly":{"status":"limited","percent":100,"resetsAt":"2026-12-20T19:13:01Z"}}}`))
	}))
	defer srv.Close()
	t.Setenv("AISK_OPENCODE_GO_USAGE_URL", srv.URL)
	u, err := adapter{}.Probe(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if u.Session.UsedPercent != 12 || u.Session.ResetsAt.UTC().Minute() != 55 || u.Session.Limited {
		t.Fatalf("session %+v", u.Session)
	}
	if len(u.Others) != 2 || !u.Others[1].Limited {
		t.Fatalf("others %+v", u.Others)
	}
}

func TestPingManagedIsolatedAndDeletesSession(t *testing.T) {
	a := newAccount(t, false)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "opencode")
	script := `#!/bin/sh
echo "$XDG_DATA_HOME $*" >> ` + log + `
case "$*" in
  *"session delete"*) exit 0 ;;
esac
echo '{"type":"step_start"}'
echo '{"type":"text","part":{"type":"text","text":"Hi!"}}'
echo '{"type":"step_finish","part":{"type":"step-finish","cost":0}}'
`
	os.WriteFile(bin, []byte(script), 0o755)
	a.CLI = bin
	res, err := adapter{}.Ping(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reply != "Hi!" || res.CostUSD == nil {
		t.Fatalf("result %+v", res)
	}
	raw, _ := os.ReadFile(log)
	calls := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(calls) != 2 {
		t.Fatalf("calls %q", calls)
	}
	for _, c := range calls {
		if !strings.HasPrefix(c, filepath.Join(a.HomeDir(), "data")+" --standalone ") {
			t.Fatalf("not isolated: %q", c)
		}
	}
	if !strings.Contains(calls[0], " run --session ses_aisk") || !strings.Contains(calls[0], "--archived") {
		t.Fatalf("run call %q", calls[0])
	}
	if !strings.Contains(calls[1], "session delete ses_aisk") {
		t.Fatalf("delete call %q", calls[1])
	}
}

func TestPingErrorStillDeletes(t *testing.T) {
	a := newAccount(t, true)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "opencode")
	os.WriteFile(bin, []byte("#!/bin/sh\necho \"$*\" >> "+log+"\ncase \"$*\" in *delete*) exit 0;; esac\necho 'model not found' >&2\nexit 1\n"), 0o755)
	a.CLI = bin
	if _, err := (adapter{}).Ping(context.Background(), a); err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("got %v", err)
	}
	raw, _ := os.ReadFile(log)
	if !strings.Contains(string(raw), "session delete") || strings.Contains(string(raw), "--standalone") {
		t.Fatalf("calls %q", raw)
	}
}
