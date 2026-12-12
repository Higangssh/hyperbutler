//go:build windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/Higangssh/hyperbutler/internal/guestctl"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/wincert"
)

// How the machine's policy applies to the running VM (State.PolicyMode).
const (
	PolicyEnforced = "enforced"
	PolicyAdvisory = "advisory"
)

// GuestPolicySource returns a Config.GuestPolicy that builds pol's guest policy document
// the way the broker does: the policy's values and, when it needs them, the machine's
// root certificates. A reload reads the machine's policy again; the engine's own checks
// keep the snapshot they started with (the guest enforces the document either way).
func GuestPolicySource(pol *policy.Policy) func(reload bool) ([]byte, error) {
	return func(reload bool) ([]byte, error) {
		p := pol
		if reload {
			p = policy.Load()
			if err := PolicyError(p); err != nil {
				return nil, err
			}
		}
		return guestPolicyBytes(p, wincert.PolicyRoots)
	}
}

// guestPolicyBytes encodes p's guest policy document, nil when it has none.
func guestPolicyBytes(p *policy.Policy, roots func() (policy.Roots, error)) ([]byte, error) {
	doc, err := p.GuestDoc(roots)
	if err != nil {
		return nil, fmt.Errorf("engine: read the machine's root certificates for the policy: %w", err)
	}
	if doc == nil {
		return nil, nil
	}
	b, err := doc.Encode()
	if errors.Is(err, policy.ErrGuestDocTooLarge) {
		return nil, codeErr(CodePolicyUnenforceable, fmt.Errorf("engine: %w", err))
	}
	return b, err
}

// sendPolicy gives the guest the policy document the VM booted with. An error means
// the guest's dockerd will not start: the guest image cannot take a document, or it
// refused this one. A failed send on a dropped connection is not one: the next
// connection sends it again.
func sendPolicy(ctx context.Context, c *guestctl.Client, doc []byte, log *slog.Logger) error {
	r, err := c.Policy(ctx, doc)
	var re *guestctl.RefusedError
	switch {
	case errors.As(err, &re) && re.Code == guestctl.ErrUnsupported:
		return codeErr(CodePolicyGuest, errors.New("the guest image cannot enforce the machine's managed policy, so dockerd was not started; update hyperbutler's guest image"))
	case err != nil:
		log.Debug("policy document not delivered; the next connection sends it again", "err", err)
		return nil
	case r.Code == guestctl.PolicyOK:
		log.Info("the guest installed the managed policy", "bytes", len(doc), "sha256", policy.HashOf(doc).Hex())
		return nil
	}
	return codeErr(CodePolicyGuest, fmt.Errorf("the guest refused the machine's managed policy (%v): %s", r.Code, r.Message))
}
