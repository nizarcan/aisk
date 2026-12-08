package provider

import (
	"context"
	"errors"

	"github.com/nizarcan/aisk/internal/account"
	"github.com/nizarcan/aisk/internal/window"
)

// Refresher is implemented by providers whose CLI can renew an expired
// access token without a ping (no model call, no quota). aisk still never
// writes credentials itself: the CLI does.
type Refresher interface {
	// RefreshToken makes the provider CLI renew the account's access token.
	// It returns nil when the token is usable afterwards (including when
	// another caller already renewed it).
	RefreshToken(ctx context.Context, a *account.Account) error
}

// RefreshError is an expired access token whose renewal failed. It matches
// ErrAuthExpired, so callers keep treating it as routine (the next ping
// renews the token).
type RefreshError struct{ Err error }

func (e *RefreshError) Error() string {
	return "access token expired; renewing it failed: " + e.Err.Error()
}

func (e *RefreshError) Unwrap() []error { return []error{ErrAuthExpired, e.Err} }

// ProbeFresh is Probe that, on an expired access token, has the provider
// CLI renew it (when the provider supports that) and reads again. refreshed
// reports a renewal; a failed renewal is a *RefreshError.
func ProbeFresh(ctx context.Context, p Provider, a *account.Account) (u *window.Usage, refreshed bool, err error) {
	u, err = p.Probe(ctx, a)
	r, ok := p.(Refresher)
	if !ok || !errors.Is(err, ErrAuthExpired) {
		return u, false, err
	}
	if rerr := r.RefreshToken(ctx, a); rerr != nil {
		return nil, false, &RefreshError{Err: rerr}
	}
	u, err = p.Probe(ctx, a)
	return u, err == nil, err
}

// ExpiredDetail describes an ErrAuthExpired for status output.
func ExpiredDetail(err error) string {
	var re *RefreshError
	if errors.As(err, &re) {
		return re.Error() + "; the next ping renews it"
	}
	return "access token expired; the next ping renews it"
}
