// Package policy reads the machine's managed policy (ADR 0013, REQ-POL-001): values IT
// sets with Group Policy or Intune under HKLM\SOFTWARE\Policies\hyperbutler (mandatory)
// and its Recommended subkey (defaults the user's own setting overrides).
//
// This file is the parser, independent of Windows: a Source is one registry key. Each
// value is checked here; one that does not parse is recorded in Policy.Errors and is not
// used. A mandatory value with an error stops the engine (Policy.Blocking), so IT's typo
// is loud instead of silently weaker (ADR 0013, "A value that does not parse").
//
// Phase 1 of ADR 0013: the policy is applied by hyperbutler.exe and is advisory. The
// guest-side enforcement of phase 2 reads the same canonical form.
package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/Higangssh/hyperbutler/internal/dockerenv"
)

// Where the policy lives, under HKEY_LOCAL_MACHINE. Only HKLM is read: see ADR 0013.
const (
	KeyPath         = `SOFTWARE\Policies\hyperbutler`
	RecommendedPath = KeyPath + `\Recommended`
)

// Value names. A list is two things, as the ADMX writes it: a REG_DWORD of the name in
// the policy key, 1 when the policy is enabled and 0 when it is disabled, and a subkey of
// the same name whose values, named 1, 2, 3..., are the entries in order (the list
// element with an empty valuePrefix). Group Policy leaves an empty subkey behind when a
// list is disabled, so the DWORD, not the subkey, says whether the list is set.
const (
	NameRegistryAllowList  = "RegistryAllowList"
	NameRegistryMirrors    = "RegistryMirrors"
	NameInsecureRegistries = "InsecureRegistries"
	NameProxyHTTP          = "ProxyHttp"
	NameProxyHTTPS         = "ProxyHttps"
	NameProxyNoProxy       = "ProxyNoProxy"
	NameImportWindowsCA    = "ImportWindowsCA"
	NameBlockImageLoad     = "BlockImageLoad"
	NameDisableSandbox     = "DisableSandbox"
	NameDisableUpdateCheck = "DisableUpdateCheck"
)

// Limits. Real policies are far smaller; the bounds keep the delivered daemon.json and
// the error text small.
const (
	MaxListEntries = 64
	MaxEntryLen    = 512
	maxListValue   = 1 << 16 // a value name above this is refused (not a list index)
)

// Source is one registry key. Each method reports whether the value exists and, when it
// exists with another type, an error.
type Source interface {
	String(name string) (v string, ok bool, err error)
	DWORD(name string) (v uint32, ok bool, err error)
	// List reads the subkey name: its values, in the numeric order of their names.
	// ok is false when the subkey does not exist (no entries). Names that are not
	// positive integers and values that are not strings are errors.
	List(name string) (v []string, ok bool, err error)
}

// Str, Bool and List are one policy value: Set is false when the policy does not
// configure it ("Not Configured" writes nothing).
type (
	Str struct {
		Set bool
		V   string
	}
	Bool struct {
		Set bool
		V   bool
	}
	List struct {
		Set bool
		V   []string
	}
)

// Values are the values of one key.
type Values struct {
	RegistryAllowList  List
	RegistryMirrors    List
	InsecureRegistries List
	ProxyHTTP          Str
	ProxyHTTPS         Str
	ProxyNoProxy       Str
	ImportWindowsCA    Bool
	BlockImageLoad     Bool
	DisableSandbox     Bool
	DisableUpdateCheck Bool
}

// KeyError is a value that did not parse.
type KeyError struct {
	Name        string
	Recommended bool
	Err         string
}

func (e KeyError) Error() string {
	where := KeyPath
	if e.Recommended {
		where = RecommendedPath
	}
	return fmt.Sprintf(`policy HKLM\%s\%s: %s`, where, e.Name, e.Err)
}

// Policy is the machine's policy. The zero value is no policy.
type Policy struct {
	Mandatory   Values
	Recommended Values // only the keys a user setting can hold (see recommendedNames)
	Errors      []KeyError
}

// Read parses the mandatory key m and the recommended key r; either may be nil (the
// key does not exist).
func Read(m, r Source) *Policy {
	p := &Policy{}
	if m != nil {
		p.Mandatory = readValues(m, false, &p.Errors)
	}
	if r != nil {
		p.Recommended = readValues(r, true, &p.Errors)
	}
	return p
}

// recommended reports whether a recommended value of name is read. The others have no
// user setting a default could stand for (a registry allow-list the user may override
// is no policy at all).
func recommended(name string) bool {
	switch name {
	case NameProxyHTTP, NameProxyHTTPS, NameProxyNoProxy, NameImportWindowsCA, NameDisableUpdateCheck:
		return true
	}
	return false
}

func readValues(src Source, rec bool, errs *[]KeyError) Values {
	var v Values
	fail := func(name string, err error) {
		*errs = append(*errs, KeyError{Name: name, Recommended: rec, Err: err.Error()})
	}
	list := func(name string, dst *List, check func(string) (string, error), allowEmpty bool) {
		if rec && !recommended(name) {
			return
		}
		on, ok, err := src.DWORD(name)
		switch {
		case err != nil:
			fail(name, fmt.Errorf("the switch: %w", err))
			return
		case !ok || on == 0:
			return // not configured, or disabled
		case on > 1:
			fail(name, fmt.Errorf("the switch is %d; want 0 or 1", on))
			return
		}
		vals, _, err := src.List(name)
		if err == nil {
			vals, err = checkList(vals, check, allowEmpty)
		}
		if err != nil {
			fail(name, err)
			return
		}
		*dst = List{Set: true, V: vals}
	}
	str := func(name string, dst *Str, check func(string) (string, error)) {
		if rec && !recommended(name) {
			return
		}
		s, ok, err := src.String(name)
		if !ok && err == nil {
			return
		}
		if err == nil {
			s, err = check(s)
		}
		if err != nil {
			fail(name, err)
			return
		}
		*dst = Str{Set: true, V: s}
	}
	boolean := func(name string, dst *Bool) {
		if rec && !recommended(name) {
			return
		}
		n, ok, err := src.DWORD(name)
		if !ok && err == nil {
			return
		}
		if err == nil && n > 1 {
			err = fmt.Errorf("want 0 or 1, not %d", n)
		}
		if err != nil {
			fail(name, err)
			return
		}
		*dst = Bool{Set: true, V: n == 1}
	}
	list(NameRegistryAllowList, &v.RegistryAllowList, CheckRegistryHost, false)
	list(NameRegistryMirrors, &v.RegistryMirrors, CheckMirror, true)
	list(NameInsecureRegistries, &v.InsecureRegistries, CheckInsecureRegistry, true)
	str(NameProxyHTTP, &v.ProxyHTTP, checkProxy)
	str(NameProxyHTTPS, &v.ProxyHTTPS, checkProxy)
	str(NameProxyNoProxy, &v.ProxyNoProxy, checkNoProxy)
	boolean(NameImportWindowsCA, &v.ImportWindowsCA)
	boolean(NameBlockImageLoad, &v.BlockImageLoad)
	boolean(NameDisableSandbox, &v.DisableSandbox)
	boolean(NameDisableUpdateCheck, &v.DisableUpdateCheck)
	return v
}

func checkList(vals []string, check func(string) (string, error), allowEmpty bool) ([]string, error) {
	if len(vals) > MaxListEntries {
		return nil, fmt.Errorf("%d entries; the limit is %d", len(vals), MaxListEntries)
	}
	if len(vals) == 0 && !allowEmpty {
		return nil, errors.New("enabled with no entries, which would allow nothing; list at least one, or set the policy to Not Configured")
	}
	out := make([]string, 0, len(vals))
	seen := map[string]bool{}
	for i, s := range vals {
		c, err := check(s)
		if err != nil {
			return nil, fmt.Errorf("entry %d: %w", i+1, err)
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out, nil
}

func checkEntry(s string) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", errors.New("empty")
	case len(s) > MaxEntryLen:
		return "", fmt.Errorf("longer than %d bytes", MaxEntryLen)
	}
	for _, r := range s {
		if r < 0x21 || r > 0x7e {
			return "", fmt.Errorf("%q has a character other than printable ASCII", s)
		}
	}
	return s, nil
}

// CheckRegistryHost checks an allow-list entry: a registry host as it appears in an
// image reference (docker.io, ghcr.io, registry.corp:5000, 10.0.0.5:5000,
// [fd00::1]:5000, localhost:5000), or a wildcard for the subdomains of a domain
// (*.corp.example). It returns the entry in lower case.
func CheckRegistryHost(s string) (string, error) {
	s, err := checkEntry(s)
	if err != nil {
		return "", err
	}
	s = strings.ToLower(s)
	host := s
	if rest, ok := strings.CutPrefix(s, "*."); ok {
		if strings.Contains(rest, ":") || !strings.Contains(rest, ".") {
			return "", fmt.Errorf("%q: a wildcard needs a domain with a dot and no port, such as *.corp.example", s)
		}
		host = rest
	}
	if !validHostPort(host) {
		return "", fmt.Errorf("%q is not a registry host (host or host:port, as in an image name)", s)
	}
	// Docker Hub's names are one registry: RefDomain gives docker.io for all of them, so
	// the entry must say docker.io too. Its subdomains are no other registry.
	if hubAliases[host] {
		return dockerHub, nil
	}
	return s, nil
}

// CheckInsecureRegistry checks an insecure-registries entry: host[:port] or a CIDR, as
// dockerd takes it.
func CheckInsecureRegistry(s string) (string, error) {
	s, err := checkEntry(s)
	if err != nil {
		return "", err
	}
	s = strings.ToLower(s)
	if pfx, err := netip.ParsePrefix(s); err == nil {
		return pfx.Masked().String(), nil
	}
	if !validHostPort(s) {
		return "", fmt.Errorf("%q is not host, host:port or a CIDR", s)
	}
	return s, nil
}

// CheckMirror checks a registry mirror URL: http:// or https://, a host, and no user
// information, query or fragment (dockerd's own rules).
func CheckMirror(s string) (string, error) {
	s, err := checkEntry(s)
	if err != nil {
		return "", err
	}
	// Messages show the URL without a password: they reach doctor, the window and logs.
	shown := dockerenv.Redact(s)
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("%q is not a URL", shown)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", fmt.Errorf("%q: want an http:// or https:// URL", shown)
	case u.User != nil:
		return "", errors.New("credentials do not belong in a mirror URL")
	case u.RawQuery != "" || u.Fragment != "" || u.Opaque != "":
		return "", fmt.Errorf("%q: a mirror URL has no query or fragment", shown)
	case !validHostPort(strings.ToLower(u.Host)):
		return "", fmt.Errorf("%q has no valid host", shown)
	}
	return s, nil
}

func checkProxy(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil // configured empty: no proxy
	}
	if err := dockerenv.ValidateProxyURL(s); err != nil {
		return "", err
	}
	return s, nil
}

func checkNoProxy(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if err := dockerenv.ValidateNoProxy(s); err != nil {
		return "", err
	}
	return dockerenv.NormalizeNoProxy(s), nil
}

// validHostPort reports whether s is host[:port], where host is a DNS name, an IPv4
// address, or a bracketed IPv6 address, and port is 1..65535. s is lower case.
func validHostPort(s string) bool {
	host, port := s, ""
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return false
		}
		a, err := netip.ParseAddr(s[1:end])
		if err != nil || !a.Is6() || a.Zone() != "" {
			return false
		}
		rest := s[end+1:]
		if rest == "" {
			return true
		}
		if !strings.HasPrefix(rest, ":") {
			return false
		}
		return validPort(rest[1:])
	}
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		host, port = s[:i], s[i+1:]
		if !validPort(port) {
			return false
		}
	}
	return validDNSName(host)
}

func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == p
}

func validDNSName(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, r := range l {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// ParseListNames orders the value names of a list subkey: each must be a positive
// integer in decimal without leading zeros. It returns the names sorted by number.
func ParseListNames(names []string) ([]string, error) {
	type ent struct {
		n    int
		name string
	}
	ents := make([]ent, 0, len(names))
	for _, nm := range names {
		if nm == "" || strings.HasPrefix(nm, "**") {
			// The subkey's default value, which ADMX does not write, and Group Policy's
			// markers (**delvals., **del.x), which some tools (Intune's ADMX ingestion,
			// LGPO) leave beside the entries.
			continue
		}
		n, err := strconv.Atoi(nm)
		if err != nil || n < 1 || n > maxListValue || strconv.Itoa(n) != nm {
			return nil, fmt.Errorf("value name %q is not a list index (1, 2, 3...)", nm)
		}
		ents = append(ents, ent{n, nm})
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].n < ents[j].n })
	out := make([]string, len(ents))
	for i, e := range ents {
		out[i] = e.name
	}
	return out, nil
}

// Any reports whether any policy value is configured, or any failed to parse.
func (p *Policy) Any() bool {
	return p != nil && (!p.Mandatory.isZero() || !p.Recommended.isZero() || len(p.Errors) > 0)
}

// Blocking returns the mandatory values that did not parse. The engine does not start
// while there are any: a policy IT meant to apply must not be silently left out.
func (p *Policy) Blocking() []KeyError {
	if p == nil {
		return nil
	}
	var out []KeyError
	for _, e := range p.Errors {
		if !e.Recommended {
			out = append(out, e)
		}
	}
	return out
}

// SetNames lists the names of the values v configures, in a fixed order.
func (v Values) SetNames() []string {
	var out []string
	for _, x := range []struct {
		name string
		set  bool
	}{
		{NameRegistryAllowList, v.RegistryAllowList.Set}, {NameRegistryMirrors, v.RegistryMirrors.Set},
		{NameInsecureRegistries, v.InsecureRegistries.Set}, {NameProxyHTTP, v.ProxyHTTP.Set},
		{NameProxyHTTPS, v.ProxyHTTPS.Set}, {NameProxyNoProxy, v.ProxyNoProxy.Set},
		{NameImportWindowsCA, v.ImportWindowsCA.Set}, {NameBlockImageLoad, v.BlockImageLoad.Set},
		{NameDisableSandbox, v.DisableSandbox.Set}, {NameDisableUpdateCheck, v.DisableUpdateCheck.Set},
	} {
		if x.set {
			out = append(out, x.name)
		}
	}
	return out
}

// IsZero reports whether v configures nothing.
func (v Values) IsZero() bool { return v.isZero() }

// isZero reports whether v configures nothing (Values holds slices, so == does not
// compile).
func (v Values) isZero() bool {
	return !v.RegistryAllowList.Set && !v.RegistryMirrors.Set && !v.InsecureRegistries.Set &&
		!v.ProxyHTTP.Set && !v.ProxyHTTPS.Set && !v.ProxyNoProxy.Set &&
		!v.ImportWindowsCA.Set && !v.BlockImageLoad.Set && !v.DisableSandbox.Set && !v.DisableUpdateCheck.Set
}

// digestVersion starts the digest's input, so a change of the canonical form gives a
// different digest instead of a false match.
const digestVersion = "hyperbutler-policy-v1\n"

// Digest is a SHA-256 of the policy's canonical form, in hex: equal for equal policies,
// "" for no policy. Errors count, so a policy corrected by IT changes it.
func (p *Policy) Digest() string {
	if !p.Any() {
		return ""
	}
	b, err := json.Marshal(struct {
		M, R Values
		E    []KeyError
	}{p.Mandatory, p.Recommended, p.Errors})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte(digestVersion), b...))
	return hex.EncodeToString(sum[:])
}
