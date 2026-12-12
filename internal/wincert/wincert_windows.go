//go:build windows

// Package wincert reads CA certificates from the Windows certificate stores
// (REQ-UX-009), read-only: hyperbutler never changes a store.
package wincert

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/dockerenv"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// maxPerStore bounds the certificates enumerated in one store, so a store with an
// absurd number of entries cannot keep the engine busy.
const maxPerStore = 20000

// store is one system store: a location flag and a store name.
type store struct {
	loc  uint32
	name string
	what string // for messages
	// registry opens only the store's registry part (CERT_STORE_PROV_SYSTEM_REGISTRY)
	// instead of the logical store with its physical stores (LocalMachine\Root without
	// AuthRoot, Windows' on-demand cache of public roots).
	registry bool
}

// The trusted roots. CurrentUser\Root is the logical store the user's own programs
// trust; it includes the machine's roots, but LocalMachine and its Group Policy and
// Enterprise (Active Directory) roots are read as well in case it does not. Duplicates
// are dropped by the CertSet. Intermediate stores (CA) are not read: a certificate there
// is a cache entry, not a trust decision.
var rootStores = []store{
	{windows.CERT_SYSTEM_STORE_CURRENT_USER, "Root", `CurrentUser\Root`, false},
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "Root", `LocalMachine\Root`, false},
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_GROUP_POLICY, "Root", `LocalMachine Group Policy\Root`, false},
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_ENTERPRISE, "Root", `LocalMachine Enterprise\Root`, false},
}

// The "Untrusted Certificates" stores: a certificate there is never imported.
var disallowedStores = []store{
	{windows.CERT_SYSTEM_STORE_CURRENT_USER, "Disallowed", `CurrentUser\Disallowed`, false},
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "Disallowed", `LocalMachine\Disallowed`, false},
}

// The stores a guest policy document's roots come from (ADR 0013, phase 2): the ones IT
// controls, as registry stores. AuthRoot is left out: any process on the machine fills
// it by validating a chain, so it would change the document on its own, and the guest's
// stock bundle has the public roots anyway. CurrentUser is the user's, not IT's.
var policyRootStores = []store{
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "Root", `LocalMachine\Root (registry)`, true},
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_GROUP_POLICY, "Root", `LocalMachine Group Policy\Root`, true},
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_ENTERPRISE, "Root", `LocalMachine Enterprise\Root`, true},
}

var policyDisallowedStores = []store{
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "Disallowed", `LocalMachine\Disallowed (registry)`, true},
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_GROUP_POLICY, "Disallowed", `LocalMachine Group Policy\Disallowed`, true},
	{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_ENTERPRISE, "Disallowed", `LocalMachine Enterprise\Disallowed`, true},
}

// PolicyRoots reads the certificates a guest policy document's roots are made from
// (policy.Roots), read-only and as they are: policy.GuestDoc sorts them, removes the
// disallowed ones and leaves out the oversized ones (enumStore passes those truncated
// to one byte over dockerenv.MaxCertDER, which is policy.MaxRootDER). Any error fails:
// a document built from a partial read would hash differently on the other side.
func PolicyRoots() (policy.Roots, error) {
	var r policy.Roots
	for _, s := range policyRootStores {
		if err := enum(s, func(der []byte) { r.Trusted = append(r.Trusted, der) }); err != nil {
			return policy.Roots{}, err
		}
	}
	for _, s := range policyDisallowedStores {
		if err := enum(s, func(der []byte) { r.Disallowed = append(r.Disallowed, der) }); err != nil {
			return policy.Roots{}, err
		}
	}
	return r, nil
}

// LoadDisallowed records the certificates of the "Untrusted Certificates" stores in
// set.Disallowed, so set.Add drops them, whatever their source: call it before adding
// any. A certificate matches by its hash (thumbprint), as in Windows: the whole
// certificate, not its key or subject. A store that does not exist is skipped; the
// first other error is returned after every store was tried.
func LoadDisallowed(set *dockerenv.CertSet) error {
	if set.Disallowed == nil {
		set.Disallowed = make(map[[32]byte]bool)
	}
	var firstErr error
	for _, s := range disallowedStores {
		err := enum(s, func(der []byte) { set.Disallowed[sha256Sum(der)] = true })
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ImportRoots adds the trusted root certificates of the Windows stores to set (only CA
// certificates within their validity period, and not disallowed: call LoadDisallowed
// first; see dockerenv.CertSet.Add). A store that does not exist is skipped; the first
// other error is returned after every store was tried.
func ImportRoots(set *dockerenv.CertSet) error {
	var firstErr error
	for _, s := range rootStores {
		err := enum(s, func(der []byte) { set.Add(der, true) })
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// LocalMachineRoots returns the DER of every certificate in LocalMachine\Root, read-only,
// as they are (no checks): bench/corp-proxy picks one to look for in the guest.
func LocalMachineRoots() ([][]byte, error) {
	var out [][]byte
	err := enum(rootStores[1], func(der []byte) { out = append(out, der) })
	return out, err
}

// enum calls fn with a copy of the DER of every X.509 certificate in s (see enumStore).
func enum(s store, fn func(der []byte)) error {
	name, err := windows.UTF16PtrFromString(s.name)
	if err != nil {
		return err
	}
	prov := uintptr(windows.CERT_STORE_PROV_SYSTEM)
	if s.registry {
		prov = windows.CERT_STORE_PROV_SYSTEM_REGISTRY
	}
	h, err := windows.CertOpenStore(prov, 0, 0,
		s.loc|windows.CERT_STORE_READONLY_FLAG|windows.CERT_STORE_OPEN_EXISTING_FLAG, uintptr(unsafe.Pointer(name)))
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil
		}
		return fmt.Errorf("open the %s certificate store: %w", s.what, err)
	}
	defer func() { _ = windows.CertCloseStore(h, 0) }()
	return enumStore(h, s.what, maxPerStore, fn)
}

// enumStore calls fn with a copy of the DER of every X.509 certificate in the open
// store h, at most limit of them. Certificates larger than dockerenv.MaxCertDER are
// passed truncated to one byte too many, which CertSet counts as invalid, without
// copying them.
func enumStore(h windows.Handle, what string, limit int, fn func(der []byte)) error {
	var c *windows.CertContext
	var err error
	for n := 0; ; n++ {
		c, err = windows.CertEnumCertificatesInStore(h, c) // frees the previous context
		if err != nil {
			if errors.Is(err, syscall.Errno(windows.CRYPT_E_NOT_FOUND)) {
				return nil
			}
			return fmt.Errorf("read the %s certificate store: %w", what, err)
		}
		if n == limit {
			_ = windows.CertFreeCertificateContext(c)
			return fmt.Errorf("the %s certificate store has more than %d certificates; the rest were not read", what, limit)
		}
		if c.EncodingType&windows.X509_ASN_ENCODING == 0 || c.EncodedCert == nil || c.Length == 0 {
			continue
		}
		l := min(int(c.Length), dockerenv.MaxCertDER+1)
		der := make([]byte, l)
		copy(der, unsafe.Slice(c.EncodedCert, l))
		fn(der)
	}
}
