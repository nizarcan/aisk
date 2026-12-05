// Package account is the on-disk account registry.
//
// An account is a directory: accounts/<provider>/<name>/account.json holds
// the metadata, home/ the provider CLI's own configuration (managed logins
// only), and secrets/ provider tokens aisk needs itself (mode 0700/0600).
// aisk never copies or writes provider credentials: a managed account gets a
// fresh login inside home/, an adopted account points at a login the CLI
// already maintains elsewhere.
package account

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nizarcan/aisk/internal/paths"
)

// Account is one subscription login of one provider.
type Account struct {
	Provider string `json:"provider"`
	Name     string `json:"name"`
	// Model overrides the provider's default ping model.
	Model string `json:"model,omitempty"`
	// Adopted accounts use a login the provider CLI manages outside aisk.
	Adopted bool `json:"adopted,omitempty"`
	// ConfigDir is the adopted CLI configuration directory; empty means the
	// CLI's own default location.
	ConfigDir string `json:"config_dir,omitempty"`
	// CLI overrides the provider CLI binary for this account.
	CLI       string    `json:"cli,omitempty"`
	CreatedAt time.Time `json:"created_at"`

	dir string
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ErrNotFound reports an unknown account ID.
var ErrNotFound = errors.New("account not found")

// ValidName reports whether name is usable as a provider or account name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// ID is "provider:name", the identifier used by commands and metric labels.
func (a *Account) ID() string { return a.Provider + ":" + a.Name }

// Dir is the account's registry directory.
func (a *Account) Dir() string {
	if a.dir == "" {
		a.dir = filepath.Join(paths.AccountsDir(), a.Provider, a.Name)
	}
	return a.dir
}

// HomeDir is where a managed account's provider CLI keeps its login.
func (a *Account) HomeDir() string { return filepath.Join(a.Dir(), "home") }

// SecretsDir holds tokens aisk itself reads (e.g. usage-endpoint tokens).
func (a *Account) SecretsDir() string { return filepath.Join(a.Dir(), "secrets") }

// StateDir holds runtime state for the account.
func (a *Account) StateDir() string {
	return filepath.Join(paths.StateDir(), a.Provider, a.Name)
}

// WorkDir is the working directory for ping commands.
func (a *Account) WorkDir() string { return filepath.Join(a.StateDir(), "workdir") }

// AdoptedDir returns the expanded adopted configuration directory, or "".
func (a *Account) AdoptedDir() string { return paths.Expand(a.ConfigDir) }

// ParseID splits "provider:name".
func ParseID(id string) (provider, name string, err error) {
	p, n, ok := strings.Cut(id, ":")
	if !ok || !ValidName(p) || !ValidName(n) {
		return "", "", fmt.Errorf("invalid account id %q (want provider:name)", id)
	}
	return p, n, nil
}

// Get loads one account.
func Get(id string) (*Account, error) {
	p, n, err := ParseID(id)
	if err != nil {
		return nil, err
	}
	return load(filepath.Join(paths.AccountsDir(), p, n))
}

func load(dir string) (*Account, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "account.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, dir)
	}
	if err != nil {
		return nil, err
	}
	var a Account
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	a.dir = dir
	if filepath.Base(dir) != a.Name || filepath.Base(filepath.Dir(dir)) != a.Provider {
		return nil, fmt.Errorf("%s: metadata does not match its directory", dir)
	}
	return &a, nil
}

// List returns every registered account, sorted by ID.
func List() ([]*Account, error) {
	matches, err := filepath.Glob(filepath.Join(paths.AccountsDir(), "*", "*", "account.json"))
	if err != nil {
		return nil, err
	}
	var out []*Account
	for _, m := range matches {
		a, err := load(filepath.Dir(m))
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out, nil
}

// EnsureDirs creates the account directories without registering it.
func (a *Account) EnsureDirs() error {
	if !ValidName(a.Provider) || !ValidName(a.Name) {
		return fmt.Errorf("invalid account id %q", a.ID())
	}
	dirs := []string{a.Dir(), a.SecretsDir()}
	if !a.Adopted {
		dirs = append(dirs, a.HomeDir())
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// Save writes the metadata, creating the account directories.
func (a *Account) Save() error {
	if err := a.EnsureDirs(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(a.Dir(), "account.json"), append(raw, '\n'), 0o600)
}

// Remove unregisters the account. With purge, the managed login, secrets,
// and state are deleted too; otherwise only account.json goes away and a
// later `aisk login` with the same id picks the login back up.
func Remove(a *Account, purge bool) error {
	if !purge {
		return os.Remove(filepath.Join(a.Dir(), "account.json"))
	}
	if err := os.RemoveAll(a.Dir()); err != nil {
		return err
	}
	return os.RemoveAll(a.StateDir())
}

// WriteFileAtomic writes via a temporary file and rename.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
