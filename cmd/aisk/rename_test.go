package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/nizarcan/aisk/internal/account"
)

func TestRenameCommand(t *testing.T) {
	t.Setenv("AISK_HOME", t.TempDir())
	// codex keeps its login in files only, so no Keychain is involved.
	a := &account.Account{Provider: "codex", Name: "old", CreatedAt: time.Now()}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	app := &app{stdout: &out, stderr: &errOut}

	for _, args := range [][]string{
		{"codex:old"},
		{"codex:old", "claude:new"}, // provider change
		{"codex:missing", "new"},
		{"codex:old", "Bad"},
	} {
		if err := app.rename(args); err == nil {
			t.Errorf("%v: expected an error", args)
		}
	}
	if err := app.rename([]string{"codex:old", "codex:new"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "codex:old renamed to codex:new") {
		t.Fatalf("output %q", out.String())
	}
	if _, err := account.Get("codex:new"); err != nil {
		t.Fatal(err)
	}
	if err := app.rename([]string{"codex:new", "newer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := account.Get("codex:newer"); err != nil {
		t.Fatal(err)
	}
}
