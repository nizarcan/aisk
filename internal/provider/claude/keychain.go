package claude

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strings"
	"time"

	"github.com/nizarcan/aisk/internal/account"
)

// On macOS Claude Code keeps the login in the Keychain rather than in
// <config dir>/.credentials.json (the file is only a fallback when the
// Keychain is unavailable). The generic-password item's service is
// "Claude Code-credentials", suffixed with "-" and the first eight hex
// digits of sha256(CLAUDE_CONFIG_DIR) when that variable is set; its
// account is the login user. The secret is the same JSON as the file.

const keychainService = "Claude Code-credentials"

var errNoKeychainItem = errors.New("no Keychain item")

// keychain is the generic-password store; Read and Delete report a missing
// item as errNoKeychainItem.
type keychain interface {
	Read(service, acct string) ([]byte, error)
	Write(service, acct string, secret []byte) error
	Delete(service, acct string) error
}

// kc is nil where there is no Keychain; tests replace it.
var kc = defaultKeychain()

func defaultKeychain() keychain {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return macKeychain{}
}

const securityBin = "/usr/bin/security"

// errSecItemNotFound is security(1)'s exit status for a missing item.
const errSecItemNotFound = 44

type macKeychain struct{}

func securityCmd(args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	return exec.CommandContext(ctx, securityBin, args...), cancel
}

func notFound(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == errSecItemNotFound
}

func (macKeychain) Read(service, acct string) ([]byte, error) {
	args := []string{"find-generic-password", "-s", service, "-w"}
	if acct != "" {
		args = append(args, "-a", acct)
	}
	cmd, cancel := securityCmd(args...)
	defer cancel()
	out, err := cmd.Output()
	if notFound(err) {
		return nil, errNoKeychainItem
	}
	if err != nil {
		return nil, err
	}
	return bytes.TrimSpace(out), nil
}

// securityLineMax stays under the 4096-byte line buffer security -i uses;
// longer lines are cut silently.
const securityLineMax = 4000

// buildSecurityWriteLine builds a `security -i` stdin command that stores
// secret without ever exposing it on the command line (argv / ps).
// It compacts JSON secrets first, prefers hex (-X) when it fits, and falls
// back to single-quoted raw (-w) for larger printable JSON payloads.
func buildSecurityWriteLine(service, acct string, secret []byte) (string, error) {
	if strings.ContainsAny(acct+service, "\"'\\\n\r\x00") {
		return "", fmt.Errorf("Keychain write %q: unsafe characters in service or account name", service)
	}
	payload := bytes.TrimSpace(secret)
	var compact bytes.Buffer
	if json.Compact(&compact, payload) == nil && compact.Len() < len(payload) {
		payload = compact.Bytes()
	}
	h := hex.EncodeToString(payload)
	hexLine := fmt.Sprintf("add-generic-password -U -a \"%s\" -s \"%s\" -X \"%s\"\n", acct, service, h)
	if len(hexLine) < securityLineMax {
		return hexLine, nil
	}
	// Raw single-quoted value halves the size compared to hex encoding.
	if !strings.ContainsAny(string(payload), "'\n\r\x00") {
		rawLine := fmt.Sprintf("add-generic-password -U -a '%s' -s '%s' -w '%s'\n", acct, service, string(payload))
		if len(rawLine) < securityLineMax {
			return rawLine, nil
		}
	}
	return "", fmt.Errorf("Keychain write %q: secret (%d bytes) exceeds safe stdin limit for security -i", service, len(payload))
}

// Write adds or replaces an item, the way Claude Code does. The secret always
// goes over stdin to `security -i` so it never appears in the process list.
// security -i exits 0 even when the command fails, so the item is read back.
func (m macKeychain) Write(service, acct string, secret []byte) error {
	if acct == "" {
		return errors.New("Keychain write: unknown user")
	}
	line, err := buildSecurityWriteLine(service, acct, secret)
	if err != nil {
		return err
	}
	cmd, cancel := securityCmd("-i")
	cmd.Stdin = strings.NewReader(line)
	defer cancel()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("Keychain write %q: %v: %s", service, err, strings.TrimSpace(string(out)))
	}
	got, err := m.Read(service, acct)
	if err != nil {
		return fmt.Errorf("Keychain write %q: reading it back: %v", service, err)
	}
	want := bytes.TrimSpace(secret)
	var compact bytes.Buffer
	if json.Compact(&compact, want) == nil && compact.Len() < len(want) {
		want = compact.Bytes()
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("Keychain write %q: stored value differs", service)
	}
	return nil
}

func (macKeychain) Delete(service, acct string) error {
	args := []string{"delete-generic-password", "-s", service}
	if acct != "" {
		args = append(args, "-a", acct)
	}
	cmd, cancel := securityCmd(args...)
	defer cancel()
	out, err := cmd.CombinedOutput()
	if notFound(err) {
		return errNoKeychainItem
	}
	if err != nil {
		return fmt.Errorf("Keychain delete %q: %v: %s", service, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// keychainServiceFor is the service name Claude Code uses for the account,
// keyed on the CLAUDE_CONFIG_DIR value envFor passes (none for ~/.claude).
func keychainServiceFor(a *account.Account) string {
	for _, kv := range envFor(a) {
		if dir, ok := strings.CutPrefix(kv, "CLAUDE_CONFIG_DIR="); ok {
			sum := sha256.Sum256([]byte(dir))
			return keychainService + "-" + hex.EncodeToString(sum[:])[:8]
		}
	}
	return keychainService
}

func keychainAccount() string {
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

// CopyLogin: a managed account's Keychain item is keyed on its config
// directory, so a rename copies it to the new directory's name. Files in
// the directory move with it and need nothing.
func (adapter) CopyLogin(from, to *account.Account) (bool, error) {
	if kc == nil || from.Adopted {
		return false, nil
	}
	acct := keychainAccount()
	secret, err := kc.Read(keychainServiceFor(from), acct)
	if errors.Is(err, errNoKeychainItem) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := kc.Write(keychainServiceFor(to), acct, secret); err != nil {
		return false, err
	}
	return true, nil
}

// DropLogin deletes a managed account's Keychain item and clears any cached
// refresher state. Adopted logins belong to the user and are never touched.
func (adapter) DropLogin(a *account.Account) error {
	refreshers.Delete(configDir(a))
	if kc == nil || a.Adopted {
		return nil
	}
	err := kc.Delete(keychainServiceFor(a), keychainAccount())
	if errors.Is(err, errNoKeychainItem) {
		return nil
	}
	return err
}
