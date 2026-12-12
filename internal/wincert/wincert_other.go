//go:build !windows

// Package wincert reads CA certificates from the Windows certificate stores
// (REQ-UX-009). Elsewhere there are none.
package wincert

import (
	"errors"

	"github.com/Higangssh/hyperbutler/internal/dockerenv"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// PolicyRoots is unsupported off Windows.
func PolicyRoots() (policy.Roots, error) {
	return policy.Roots{}, errors.New("the Windows certificate store is only available on Windows")
}

// LoadDisallowed does nothing off Windows: there is no Untrusted Certificates store.
func LoadDisallowed(*dockerenv.CertSet) error { return nil }

// LocalMachineRoots is unsupported off Windows.
func LocalMachineRoots() ([][]byte, error) {
	return nil, errors.New("the Windows certificate store is only available on Windows")
}

// ImportRoots is unsupported off Windows.
func ImportRoots(*dockerenv.CertSet) error {
	return errors.New("the Windows certificate store is only available on Windows")
}
