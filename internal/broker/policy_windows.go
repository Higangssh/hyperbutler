package broker

import (
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/wincert"
)

// MachinePolicy is the machine's managed policy as the broker reads it (ADR 0013,
// phase 2): HKLM\SOFTWARE\Policies\hyperbutler and the certificate stores IT controls,
// both world-readable, read as the broker's own account at every start.
type MachinePolicy struct{}

// Load reads the policy key.
func (MachinePolicy) Load() *policy.Policy { return policy.Load() }

// Roots reads the certificate stores a guest policy document's roots come from.
func (MachinePolicy) Roots() (policy.Roots, error) { return wincert.PolicyRoots() }
