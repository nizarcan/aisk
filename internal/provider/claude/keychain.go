package claude

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

// keychainRead returns the secret of a generic-password item, or
// errNoKeychainItem. It is nil where there is no Keychain; tests replace it.
var keychainRead = defaultKeychainRead()

func defaultKeychainRead() func(service, acct string) ([]byte, error) {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return func(service, acct string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		args := []string{"find-generic-password", "-s", service, "-w"}
		if acct != "" {
			args = append(args, "-a", acct)
		}
		out, err := exec.CommandContext(ctx, "/usr/bin/security", args...).Output()
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 44 { // errSecItemNotFound
			return nil, errNoKeychainItem
		}
		if err != nil {
			return nil, err
		}
		return []byte(strings.TrimSpace(string(out))), nil
	}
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
