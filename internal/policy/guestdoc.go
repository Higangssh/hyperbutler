package policy

// The guest policy document (ADR 0013, "Phase 2 wire interface"): the mandatory values
// the guest enforces, in one canonical byte form that the broker and the engine each
// build from their own reads. The broker puts the document's SHA-256 on the kernel
// command line; the engine sends the bytes; the guest accepts only bytes with that hash.
// Both sides must therefore produce the same bytes from the same machine state, so the
// encoder is fixed (a golden test pins its output) and the decoder accepts only what the
// encoder writes.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// GuestDocHeader starts every document: the format version. A change to the format is
// a new header, never a reinterpretation of this one.
const GuestDocHeader = "hyperbutler-guest-policy-v1\n"

// MaxGuestDoc bounds an encoded document. Above it the broker refuses to start the VM
// rather than leave roots out (the engine refuses the same document).
const MaxGuestDoc = 1 << 20

// MaxRootDER bounds one certificate: a larger store entry is left out before hashing, as
// the Windows store reader truncates entries above this size.
const MaxRootDER = 16 << 10

// CmdlineKey is the kernel command line argument that carries the document's hash, as
// CmdlineKey=<64 lowercase hex digits>.
const CmdlineKey = "hyperbutler.policy"

// Errors of the document and command line functions.
var (
	ErrGuestDocTooLarge  = errors.New("policy: the guest policy document is over its limits")
	ErrGuestDocMalformed = errors.New("policy: malformed guest policy document")
	ErrHashMalformed     = errors.New("policy: malformed " + CmdlineKey + " on the kernel command line")
)

// GuestDoc is the content of a guest policy document. A nil pointer is a value the
// policy does not set; a pointer to an empty list is a list set to nothing (for mirrors
// and insecure registries, "none allowed").
type GuestDoc struct {
	Allow    *[]string   `json:"allow,omitempty"`
	Mirrors  *[]string   `json:"mirrors,omitempty"`
	Insecure *[]string   `json:"insecure,omitempty"`
	Proxy    *GuestProxy `json:"proxy,omitempty"`
	// BlockImageLoad is the BlockImageLoad policy; false is written as absent.
	BlockImageLoad bool `json:"blockImageLoad,omitempty"`
	// Roots are the DER of the CA certificates IT controls (the machine's registry Root,
	// .GroupPolicy and .Enterprise stores, minus Disallowed), sorted bytewise without
	// duplicates. They are present only with an allow-list (which locks the guest's CA
	// bundle to the stock roots plus these) and without a mandatory ImportWindowsCA=0.
	Roots [][]byte `json:"roots,omitempty"`
}

// GuestProxy is the mandatory proxy values.
type GuestProxy struct {
	HTTP    *string `json:"http,omitempty"`
	HTTPS   *string `json:"https,omitempty"`
	NoProxy *string `json:"noProxy,omitempty"`
}

// Roots is what a document's roots are made from: the certificates of the stores IT
// controls, and those of the Disallowed stores, each as DER in any order.
type Roots struct {
	Trusted, Disallowed [][]byte
}

// NeedsRoots reports whether the document p gives the guest carries roots, so a reader
// needs the certificate stores (and the broker reads them only then).
func (p *Policy) NeedsRoots() bool {
	if p == nil {
		return false
	}
	m := p.Mandatory
	return m.RegistryAllowList.Set && !(m.ImportWindowsCA.Set && !m.ImportWindowsCA.V)
}

// GuestDoc returns the document for p's mandatory values, or nil when they set nothing
// the guest enforces. roots is called only when p.NeedsRoots(). A policy with a
// mandatory value that did not parse has no document: GuestDoc fails, as the engine
// refuses to start.
func (p *Policy) GuestDoc(roots func() (Roots, error)) (*GuestDoc, error) {
	if b := p.Blocking(); len(b) > 0 {
		return nil, fmt.Errorf("policy: %w", b[0])
	}
	if p == nil {
		return nil, nil
	}
	m := p.Mandatory
	d := &GuestDoc{BlockImageLoad: m.BlockImageLoad.Set && m.BlockImageLoad.V}
	list := func(l List) *[]string {
		if !l.Set {
			return nil
		}
		v := append([]string{}, l.V...)
		return &v
	}
	str := func(s Str) *string {
		if !s.Set {
			return nil
		}
		v := s.V
		return &v
	}
	d.Allow, d.Mirrors, d.Insecure = list(m.RegistryAllowList), list(m.RegistryMirrors), list(m.InsecureRegistries)
	if m.ProxyHTTP.Set || m.ProxyHTTPS.Set || m.ProxyNoProxy.Set {
		d.Proxy = &GuestProxy{HTTP: str(m.ProxyHTTP), HTTPS: str(m.ProxyHTTPS), NoProxy: str(m.ProxyNoProxy)}
	}
	if p.NeedsRoots() {
		rs, err := roots()
		if err != nil {
			return nil, fmt.Errorf("policy: the certificate stores: %w", err)
		}
		d.Roots = canonicalRoots(rs)
	}
	if d.empty() {
		return nil, nil
	}
	return d, nil
}

func (d *GuestDoc) empty() bool {
	return d.Allow == nil && d.Mirrors == nil && d.Insecure == nil && d.Proxy == nil && !d.BlockImageLoad && d.Roots == nil
}

// canonicalRoots sorts and deduplicates the trusted certificates, leaving out empty
// ones, ones over MaxRootDER and ones whose DER is also in Disallowed. The result is nil
// for no certificates, so an allow-list over empty stores writes no roots field.
func canonicalRoots(rs Roots) [][]byte {
	bad := make(map[[sha256.Size]byte]bool, len(rs.Disallowed))
	for _, d := range rs.Disallowed {
		bad[sha256.Sum256(d)] = true
	}
	var out [][]byte
	for _, r := range rs.Trusted {
		if len(r) > 0 && len(r) <= MaxRootDER && !bad[sha256.Sum256(r)] {
			out = append(out, append([]byte(nil), r...))
		}
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i], out[j]) < 0 })
	n := 0
	for i, r := range out {
		if i > 0 && bytes.Equal(r, out[n-1]) {
			continue
		}
		out[n] = r
		n++
	}
	if n == 0 {
		return nil
	}
	return out[:n]
}

// Encode returns the document's bytes, written by hand so they depend on nothing but
// this function: fields in a fixed order, no whitespace, and strings escaped only for
// '"' and backslash (every value is printable ASCII; Encode refuses anything else). It fails
// with ErrGuestDocTooLarge over MaxGuestDoc.
func (d *GuestDoc) Encode() ([]byte, error) {
	b := []byte(GuestDocHeader)
	b = append(b, '{')
	n := 0
	field := func(name string) {
		if n > 0 {
			b = append(b, ',')
		}
		n++
		b = appendString(b, name)
		b = append(b, ':')
	}
	var bad bool
	str := func(v string) {
		for i := 0; i < len(v); i++ {
			if v[i] < 0x20 || v[i] > 0x7e {
				bad = true
			}
		}
		b = appendString(b, v)
	}
	list := func(name string, l *[]string) {
		if l == nil {
			return
		}
		field(name)
		b = append(b, '[')
		for i, v := range *l {
			if i > 0 {
				b = append(b, ',')
			}
			str(v)
		}
		b = append(b, ']')
	}
	list("allow", d.Allow)
	list("mirrors", d.Mirrors)
	list("insecure", d.Insecure)
	if pr := d.Proxy; pr != nil {
		field("proxy")
		b = append(b, '{')
		m := 0
		for _, x := range []struct {
			name string
			v    *string
		}{{"http", pr.HTTP}, {"https", pr.HTTPS}, {"noProxy", pr.NoProxy}} {
			if x.v == nil {
				continue
			}
			if m > 0 {
				b = append(b, ',')
			}
			m++
			b = appendString(b, x.name)
			b = append(b, ':')
			str(*x.v)
		}
		b = append(b, '}')
	}
	if d.BlockImageLoad {
		field("blockImageLoad")
		b = append(b, "true"...)
	}
	if len(d.Roots) > 0 {
		field("roots")
		b = append(b, '[')
		for i, r := range d.Roots {
			if i > 0 {
				b = append(b, ',')
			}
			b = append(b, '"')
			b = base64.StdEncoding.AppendEncode(b, r)
			b = append(b, '"')
			if len(b) > MaxGuestDoc {
				break
			}
		}
		b = append(b, ']')
	}
	b = append(b, '}')
	if bad {
		return nil, fmt.Errorf("%w: a value that is not printable ASCII", ErrGuestDocMalformed)
	}
	if len(b) > MaxGuestDoc {
		return nil, fmt.Errorf("%w: over %d bytes", ErrGuestDocTooLarge, MaxGuestDoc)
	}
	return b, nil
}

// appendString appends s as a JSON string, escaping only '"' and backslash. The callers
// check that s is printable ASCII, for which that is all JSON needs.
func appendString(b []byte, s string) []byte {
	b = append(b, '"')
	for i := 0; i < len(s); i++ {
		if c := s[i]; c == '"' || c == '\\' {
			b = append(b, '\\')
		}
		b = append(b, s[i])
	}
	return append(b, '"')
}

// DecodeGuestDoc parses a document. It accepts only the bytes Encode writes: the header,
// one JSON object with known fields in the encoder's form, values the policy reader
// would have produced, and roots in canonical order.
func DecodeGuestDoc(b []byte) (*GuestDoc, error) {
	if len(b) > MaxGuestDoc {
		return nil, ErrGuestDocTooLarge
	}
	body, ok := bytes.CutPrefix(b, []byte(GuestDocHeader))
	if !ok {
		return nil, fmt.Errorf("%w: no %q header", ErrGuestDocMalformed, strings.TrimSpace(GuestDocHeader))
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var d GuestDoc
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGuestDocMalformed, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: data after the object", ErrGuestDocMalformed)
	}
	if d.empty() {
		return nil, fmt.Errorf("%w: an empty document", ErrGuestDocMalformed)
	}
	if err := d.check(); err != nil {
		return nil, err
	}
	again, err := d.Encode()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(again, b) {
		return nil, fmt.Errorf("%w: not in canonical form", ErrGuestDocMalformed)
	}
	return &d, nil
}

// check refuses values the policy reader never produces, so the guest acts only on
// entries the host-side checks accepted.
func (d *GuestDoc) check() error {
	lists := []struct {
		name  string
		l     *[]string
		check func(string) (string, error)
		empty bool
	}{
		{NameRegistryAllowList, d.Allow, CheckRegistryHost, false},
		{NameRegistryMirrors, d.Mirrors, CheckMirror, true},
		{NameInsecureRegistries, d.Insecure, CheckInsecureRegistry, true},
	}
	for _, x := range lists {
		if x.l == nil {
			continue
		}
		if len(*x.l) == 0 && !x.empty || len(*x.l) > MaxListEntries {
			return fmt.Errorf("%w: %s has %d entries", ErrGuestDocMalformed, x.name, len(*x.l))
		}
		seen := make(map[string]bool, len(*x.l))
		for _, e := range *x.l {
			if len(e) > MaxEntryLen {
				return fmt.Errorf("%w: a %s entry is too long", ErrGuestDocMalformed, x.name)
			}
			if seen[e] {
				return fmt.Errorf("%w: %s repeats %q", ErrGuestDocMalformed, x.name, e)
			}
			seen[e] = true
			if n, err := x.check(e); err != nil || n != e {
				return fmt.Errorf("%w: %s entry %q", ErrGuestDocMalformed, x.name, e)
			}
		}
	}
	if pr := d.Proxy; pr != nil {
		if pr.HTTP == nil && pr.HTTPS == nil && pr.NoProxy == nil {
			return fmt.Errorf("%w: an empty proxy", ErrGuestDocMalformed)
		}
		for _, x := range []struct {
			name  string
			v     *string
			check func(string) (string, error)
		}{{NameProxyHTTP, pr.HTTP, checkProxy}, {NameProxyHTTPS, pr.HTTPS, checkProxy}, {NameProxyNoProxy, pr.NoProxy, checkNoProxy}} {
			if x.v == nil {
				continue
			}
			if n, err := x.check(*x.v); err != nil || n != *x.v {
				return fmt.Errorf("%w: %s", ErrGuestDocMalformed, x.name)
			}
		}
	}
	if d.Roots != nil {
		if d.Allow == nil {
			return fmt.Errorf("%w: roots without an allow-list", ErrGuestDocMalformed)
		}
		for i, r := range d.Roots {
			if len(r) == 0 || i > 0 && bytes.Compare(d.Roots[i-1], r) >= 0 {
				return fmt.Errorf("%w: roots are not sorted and unique", ErrGuestDocMalformed)
			}
		}
	}
	return nil
}

// Hash is a document's SHA-256, the value on the kernel command line.
type Hash [sha256.Size]byte

// HashOf returns the hash of the document bytes b.
func HashOf(b []byte) Hash { return sha256.Sum256(b) }

// IsZero reports whether h is the zero (absent) hash.
func (h Hash) IsZero() bool { return h == Hash{} }

// Hex returns h as 64 lowercase hex digits, the form CmdlineKey carries.
func (h Hash) Hex() string { return hex.EncodeToString(h[:]) }

// ParseHash parses 64 lowercase hex digits of a non-zero hash.
func ParseHash(s string) (Hash, error) {
	var h Hash
	if len(s) != 2*len(h) {
		return Hash{}, ErrHashMalformed
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return Hash{}, ErrHashMalformed
		}
	}
	if _, err := hex.Decode(h[:], []byte(s)); err != nil || h.IsZero() {
		return Hash{}, ErrHashMalformed
	}
	return h, nil
}

// maxCmdline bounds the command line HashFromCmdline looks at.
const maxCmdline = 64 << 10

// HashFromCmdline returns the policy hash of a kernel command line (the text of
// /proc/cmdline). ok is false without CmdlineKey: the VM enforces no policy. A second
// copy of the key, or a malformed value, is ErrHashMalformed: refused, not chosen.
func HashFromCmdline(cmdline string) (h Hash, ok bool, err error) {
	if len(cmdline) > maxCmdline {
		return Hash{}, false, ErrHashMalformed
	}
	const prefix = CmdlineKey + "="
	var val string
	for _, arg := range strings.Fields(cmdline) {
		if arg != CmdlineKey && !strings.HasPrefix(arg, prefix) {
			continue
		}
		if ok {
			return Hash{}, false, ErrHashMalformed
		}
		ok, val = true, strings.TrimPrefix(arg, prefix)
		if arg == CmdlineKey {
			val = ""
		}
	}
	if !ok {
		return Hash{}, false, nil
	}
	h, err = ParseHash(val)
	if err != nil {
		return Hash{}, false, err
	}
	return h, true, nil
}
