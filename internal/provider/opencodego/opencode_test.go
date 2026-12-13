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
	"time"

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
	a.Model = "opencode-go/test-model"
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
	a.Model = "opencode-go/test-model"
	if _, err := (adapter{}).Ping(context.Background(), a); err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("got %v", err)
	}
	raw, _ := os.ReadFile(log)
	if !strings.Contains(string(raw), "session delete") || strings.Contains(string(raw), "--standalone") {
		t.Fatalf("calls %q", raw)
	}
}

const catalogJSON = `{"opencode":{"models":{}},"opencode-go":{"models":{
"hy4-flash":{"status":null,"release_date":"2026-11-30","cost":{"input":0.07,"output":0.281}},
"gpt-6-luna":{"release_date":"2026-09-22","cost":{"input":0.1,"output":0.5}},
"deepseek-v4.1-flash":{"release_date":"2026-10-17","cost":{"input":0.15,"output":0.6}},
"muse-spark-1.3-contributor":{"cost":{"input":0.01,"output":0.02}},
"beam-free":{"cost":{"input":0,"output":0}},
"old-cheap":{"status":"deprecated","cost":{"input":0.01,"output":0.01}},
"not-installed":{"cost":{"input":0.02,"output":0.02}},
"kimi-k3":{"cost":{"input":3,"output":15}}}}}`

const modelsOutput = `opencode/whatever
opencode-go/hy4-flash
opencode-go/gpt-6-luna
opencode-go/deepseek-v4.1-flash
opencode-go/muse-spark-1.3-contributor
opencode-go/beam-free
opencode-go/old-cheap
opencode-go/kimi-k3
`

func serveCatalog(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(catalogJSON)) }))
	t.Cleanup(srv.Close)
	t.Setenv("AISK_MODELS_DEV_URL", srv.URL)
}

// fakeCLI answers `models`, refuses the models listed in refuse, and
// replies for any other model; every call is logged.
func fakeCLI(t *testing.T, refuse string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls")
	os.WriteFile(filepath.Join(dir, "models.txt"), []byte(modelsOutput), 0o644)
	bin = filepath.Join(dir, "opencode")
	script := `#!/bin/sh
echo "$*" >> ` + log + `
case "$*" in
  *" models"|models) cat ` + filepath.Join(dir, "models.txt") + `; exit 0 ;;
  *"session delete"*) exit 0 ;;
esac
for m in ` + refuse + `; do
  case "$*" in *"-m $m "*) echo '{"type":"error","error":{"type":"provider.invalid-request","message":"refused"}}'; exit 0 ;; esac
done
echo '{"type":"text","part":{"type":"text","text":"Hi!"}}'
`
	os.WriteFile(bin, []byte(script), 0o755)
	return bin, log
}

func TestRankCheapest(t *testing.T) {
	a := newAccount(t, true)
	serveCatalog(t)
	bin, _ := fakeCLI(t, "")
	a.CLI = bin
	got, err := candidates(context.Background(), a, bin, CheapestAlias, false)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range got {
		ids = append(ids, c.ID)
	}
	want := "opencode-go/hy4-flash opencode-go/gpt-6-luna opencode-go/deepseek-v4.1-flash"
	if strings.Join(ids, " ") != want {
		t.Fatalf("got %v, want %s (free, contributor, deprecated and uninstalled models skipped)", ids, want)
	}
	raw, err := os.ReadFile(catalogCache())
	if err != nil {
		t.Fatalf("catalog not cached: %v", err)
	}
	// Cache must store only the compact opencode-go section, not other providers.
	if strings.Contains(string(raw), `"opencode":{`) {
		t.Fatalf("cache should only persist the opencode-go section, got %s", raw)
	}
}

func TestPingFallsThroughRefusedModel(t *testing.T) {
	a := newAccount(t, true)
	serveCatalog(t)
	bin, log := fakeCLI(t, "opencode-go/hy4-flash")
	a.CLI = bin
	res, err := adapter{}.Ping(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "opencode-go/gpt-6-luna" {
		t.Fatalf("used %q, want the next cheapest", res.Model)
	}
	raw, _ := os.ReadFile(log)
	if strings.Count(string(raw), "session delete") != 2 {
		t.Fatalf("each attempt's session must be deleted: %q", raw)
	}
}

func TestCatalogOfflineUsesStaleCache(t *testing.T) {
	a := newAccount(t, true)
	serveCatalog(t)
	bin, _ := fakeCLI(t, "")
	if _, err := candidates(context.Background(), a, bin, CheapestAlias, false); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(catalogCache(), old, old)
	t.Setenv("AISK_MODELS_DEV_URL", "http://127.0.0.1:1/unreachable")
	got, err := candidates(context.Background(), a, bin, CheapestAlias, false)
	if err != nil || got[0].ID != "opencode-go/hy4-flash" {
		t.Fatalf("stale cache not used: %v %v", got, err)
	}
}

func TestPingAccumulatesMultiStepCost(t *testing.T) {
	a := newAccount(t, true)
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencode")
	script := `#!/bin/sh
case "$*" in *"session delete"*) exit 0 ;; esac
echo '{"type":"text","part":{"type":"text","text":"Hi"}}'
echo '{"type":"step_finish","part":{"type":"step-finish","cost":0.001}}'
echo '{"type":"step_finish","part":{"type":"step-finish","cost":0.002}}'
`
	os.WriteFile(bin, []byte(script), 0o755)
	a.CLI = bin
	a.Model = "opencode-go/test-model"
	res, err := adapter{}.Ping(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if res.CostUSD == nil || *res.CostUSD < 0.0029 || *res.CostUSD > 0.0031 {
		t.Fatalf("expected accumulated cost ~0.003, got %v", res.CostUSD)
	}
}

func TestPingShortCircuitsAuthError(t *testing.T) {
	a := newAccount(t, true)
	serveCatalog(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	os.WriteFile(filepath.Join(dir, "models.txt"), []byte(modelsOutput), 0o644)
	bin := filepath.Join(dir, "opencode")
	script := `#!/bin/sh
echo "$*" >> ` + log + `
case "$*" in
  *" models"|models) cat ` + filepath.Join(dir, "models.txt") + `; exit 0 ;;
  *"session delete"*) exit 0 ;;
esac
echo '{"type":"error","error":"Unauthorized: invalid API key"}'
exit 1
`
	os.WriteFile(bin, []byte(script), 0o755)
	a.CLI = bin
	if _, err := (adapter{}).Ping(context.Background(), a); err == nil {
		t.Fatal("expected error")
	}
	raw, _ := os.ReadFile(log)
	// Must only attempt 1 model (not all 3) on an auth error.
	if n := strings.Count(string(raw), "run --session"); n != 1 {
		t.Fatalf("expected 1 run attempt on auth error, got %d:\n%s", n, raw)
	}
}
