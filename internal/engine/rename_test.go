package engine

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/nizarcan/aisk/internal/account"
)

// A worker still holding a renamed account must not probe, ping, or
// recreate the old state directory.
func TestStepLeavesRenamedAccountAlone(t *testing.T) {
	e, a, clock := setup(t)
	f := &fake{t: t, clock: clock, anchors: true}
	step(t, e, a, f, clock)
	probes, pings := f.probes, f.pings

	if _, err := account.Move(a, "renamed"); err != nil {
		t.Fatal(err)
	}
	_, _, err := e.Step(context.Background(), a, f, false)
	if !errors.Is(err, account.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	if f.probes != probes || f.pings != pings {
		t.Fatalf("acted on a renamed account: probes %d->%d pings %d->%d", probes, f.probes, pings, f.pings)
	}
	if _, err := os.Stat(a.StateDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old state dir recreated: %v", err)
	}
}
