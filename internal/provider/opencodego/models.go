package opencodego

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/fsutil"
	"github.com/nizarcan/aisk/internal/paths"
	"github.com/nizarcan/aisk/internal/provider"
)

// CheapestAlias resolves to the cheapest usable OpenCode Go model on every
// ping, so a cheaper model (or a retired one) needs no config change.
const CheapestAlias = "cheapest"

const (
	defaultCatalogURL = "https://models.dev/api.json"
	catalogTTL        = 24 * time.Hour
	modelsCacheTTL    = 6 * time.Hour
	catalogMaxBytes   = 64 << 20
	// A ping is a ~6.7k-token system prompt plus a one-word reply.
	pingInputTokens  = 7000
	pingOutputTokens = 20
	// maxCandidates bounds how many models one ping tries.
	maxCandidates = 3
	// fallbackModel is used only if neither the catalog nor a cached copy
	// can be read.
	fallbackModel = "opencode-go/deepseek-v4.1-flash"
)

var (
	catalogMu      sync.Mutex
	catalogMemPath string
	catalogMemMod  time.Time
	catalogMem     map[string]catalogModel
	catalogHTTP    = &http.Client{Timeout: time.Minute}

	availMu    sync.Mutex
	availCache = map[string]cachedAvail{}
)

type cachedAvail struct {
	models map[string]bool
	at     time.Time
}

// excluded matches free and data-training ("contributor") models: the
// latter are refused by workspaces that do not allow training on requests,
// and a free request may not count as window-starting usage.
var excluded = regexp.MustCompile(`(?i)(^|-)(free|contributor)($|-)`)

// Candidate is one priced model.
type Candidate struct {
	ID            string  // "opencode-go/<model>"
	Input, Output float64 // USD per 1M tokens
	Released      string
}

// PingCost estimates one ping in USD.
func (c Candidate) PingCost() float64 {
	return (c.Input*pingInputTokens + c.Output*pingOutputTokens) / 1e6
}

type catalogModel struct {
	Status      string `json:"status"`
	ReleaseDate string `json:"release_date"`
	Cost        *struct {
		Input  float64 `json:"input"`
		Output float64 `json:"output"`
	} `json:"cost"`
}

type catalogProvider struct {
	Models map[string]catalogModel `json:"models"`
}

func catalogURL() string {
	if u := os.Getenv("AISK_MODELS_DEV_URL"); u != "" {
		return u
	}
	return defaultCatalogURL
}

func catalogCache() string { return filepath.Join(paths.StateDir(), "cache", "models.dev.json") }

// parseCatalogSection extracts the opencode-go models from either the compact
// cached section ({"models":{...}}) or a full models.dev payload
// ({"opencode-go":{"models":{...}}}).
func parseCatalogSection(raw []byte) (map[string]catalogModel, error) {
	var p catalogProvider
	if err := json.Unmarshal(raw, &p); err == nil && len(p.Models) > 0 {
		return p.Models, nil
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, fmt.Errorf("models.dev catalog: %w", err)
	}
	if err := json.Unmarshal(all["opencode-go"], &p); err != nil || len(p.Models) == 0 {
		return nil, errors.New("models.dev catalog has no opencode-go models")
	}
	return p.Models, nil
}

// loadCatalog returns the opencode-go section of models.dev, refreshing the
// compact local cache once a day and falling back to a stale copy when offline.
func loadCatalog(ctx context.Context) (map[string]catalogModel, error) {
	catalogMu.Lock()
	defer catalogMu.Unlock()

	cache := catalogCache()
	fi, statErr := os.Stat(cache)
	if statErr != nil || time.Since(fi.ModTime()) > catalogTTL {
		if err := fetchCatalog(ctx, cache); err != nil && statErr != nil {
			return nil, fmt.Errorf("models.dev catalog: %w", err)
		}
		if fi2, err := os.Stat(cache); err == nil {
			fi = fi2
		}
	}
	if fi != nil && catalogMem != nil && catalogMemPath == cache && fi.ModTime().Equal(catalogMemMod) {
		return catalogMem, nil
	}
	raw, err := os.ReadFile(cache)
	if err != nil {
		return nil, err
	}
	models, err := parseCatalogSection(raw)
	if err != nil {
		return nil, err
	}
	if fi != nil {
		catalogMemPath, catalogMemMod, catalogMem = cache, fi.ModTime(), models
	}
	return models, nil
}

func fetchCatalog(ctx context.Context, dest string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, catalogURL(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", provider.GetUserAgent())
	resp, err := catalogHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, catalogMaxBytes))
	if err != nil {
		return err
	}
	// Persist only the opencode-go section (kilobytes instead of megabytes).
	var all map[string]json.RawMessage
	if err := json.Unmarshal(body, &all); err != nil {
		return errors.New("invalid JSON")
	}
	section, ok := all["opencode-go"]
	if !ok || len(section) == 0 {
		return errors.New("catalog has no opencode-go section")
	}
	if _, err := parseCatalogSection(section); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomicNoSync(dest, section, 0o600)
}

func availCacheKey(a *account.Account, cli string) string {
	return a.ID() + "\x00" + a.Dir() + "\x00" + cli
}

func invalidateAvailableModels(a *account.Account, cli string) {
	availMu.Lock()
	delete(availCache, availCacheKey(a, cli))
	availMu.Unlock()
}

// availableModels lists the opencode-go models the account's OpenCode offers.
func availableModels(ctx context.Context, a *account.Account, cli string, useCache bool) (map[string]bool, error) {
	key := availCacheKey(a, cli)
	if useCache {
		availMu.Lock()
		c, ok := availCache[key]
		availMu.Unlock()
		if ok && time.Since(c.at) < modelsCacheTTL {
			return c.models, nil
		}
	}
	res, err := provider.Run(ctx, time.Minute, os.TempDir(), provider.EnvFiltered(cli, dropEnvFor(a), envFor(a)...), cli, cliArgs(a, "models")...)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("opencode models exited %d: %s", res.ExitCode, provider.Tail(provider.Clean(res.Stderr), 200))
	}
	out := map[string]bool{}
	for line := range strings.SplitSeq(provider.Clean(res.Stdout), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "opencode-go/") {
			out[line] = true
		}
	}
	if len(out) == 0 {
		return nil, errors.New("`opencode models` lists no opencode-go models")
	}
	availMu.Lock()
	availCache[key] = cachedAvail{models: out, at: time.Now()}
	availMu.Unlock()
	return out, nil
}

// rank orders usable models by estimated ping cost (then newest first).
func rank(catalog map[string]catalogModel, available map[string]bool) []Candidate {
	var out []Candidate
	for id, m := range catalog {
		full := "opencode-go/" + id
		if !available[full] || excluded.MatchString(id) || m.Status == "deprecated" || m.Cost == nil {
			continue
		}
		if m.Cost.Input <= 0 || m.Cost.Output <= 0 {
			continue
		}
		out = append(out, Candidate{ID: full, Input: m.Cost.Input, Output: m.Cost.Output, Released: m.ReleaseDate})
	}
	slices.SortFunc(out, func(a, b Candidate) int {
		if c := cmp.Compare(a.PingCost(), b.PingCost()); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Released, a.Released); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

// candidates returns the models one ping should try, in order.
func candidates(ctx context.Context, a *account.Account, cli, model string, useCache bool) ([]Candidate, error) {
	if model != CheapestAlias {
		return []Candidate{{ID: model}}, nil
	}
	available, err := availableModels(ctx, a, cli, useCache)
	if err != nil {
		return nil, err
	}
	catalog, err := loadCatalog(ctx)
	if err != nil {
		if available[fallbackModel] {
			return []Candidate{{ID: fallbackModel}}, nil
		}
		return nil, err
	}
	ranked := rank(catalog, available)
	if len(ranked) == 0 {
		return nil, errors.New("no usable priced opencode-go model (all free, contributor, deprecated or unavailable)")
	}
	if len(ranked) > maxCandidates {
		ranked = ranked[:maxCandidates]
	}
	return ranked, nil
}
