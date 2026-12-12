package policy

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func mandatory(f fake) *Policy { return Read(f, nil) }

func noRoots() (Roots, error) { panic("roots read without an allow-list") }

func TestGuestDocNone(t *testing.T) {
	for name, f := range map[string]fake{
		"no policy":        {},
		"features only":    {dwords: map[string]uint32{NameDisableSandbox: 1, NameDisableUpdateCheck: 1, NameImportWindowsCA: 1}},
		"load not blocked": {dwords: map[string]uint32{NameBlockImageLoad: 0}},
	} {
		d, err := mandatory(f).GuestDoc(noRoots)
		if err != nil || d != nil {
			t.Errorf("%s: %+v, %v", name, d, err)
		}
	}
	var nilPolicy *Policy
	if d, err := nilPolicy.GuestDoc(noRoots); d != nil || err != nil {
		t.Errorf("nil policy: %+v, %v", d, err)
	}
	// Recommended values are defaults, not controls.
	r := Read(nil, fake{strs: map[string]string{NameProxyHTTPS: "http://p:3128"}})
	if d, err := r.GuestDoc(noRoots); d != nil || err != nil {
		t.Errorf("recommended proxy: %+v, %v", d, err)
	}
}

func TestGuestDocBlocking(t *testing.T) {
	p := mandatory(fake{lists: map[string][]string{NameRegistryAllowList: {"not a host!"}}})
	if _, err := p.GuestDoc(noRoots); err == nil {
		t.Fatal("a mandatory value that did not parse gave a document")
	}
}

// TestGuestDocGolden pins the exact bytes. The broker and the engine build the document
// independently and the guest checks the hash: a change here is a new format version.
func TestGuestDocGolden(t *testing.T) {
	p := mandatory(fake{
		lists: map[string][]string{
			NameRegistryAllowList:  {"Index.Docker.io", "*.corp.example", "registry.corp:5000"},
			NameRegistryMirrors:    {},
			NameInsecureRegistries: {"10.1.2.3/8"},
		},
		strs:   map[string]string{NameProxyHTTPS: "http://proxy.corp:3128", NameProxyNoProxy: "  "},
		dwords: map[string]uint32{NameBlockImageLoad: 1, NameDisableSandbox: 1},
	})
	calls := 0
	d, err := p.GuestDoc(func() (Roots, error) {
		calls++
		return Roots{
			Trusted:    [][]byte{{3, 2}, {1}, {}, {3, 2}, {0xff}, {9}, make([]byte, MaxRootDER+1)},
			Disallowed: [][]byte{{9}, {7}},
		}, nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("GuestDoc: %v (roots read %d times)", err, calls)
	}
	b, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	const want = "hyperbutler-guest-policy-v1\n" +
		`{"allow":["docker.io","*.corp.example","registry.corp:5000"],"mirrors":[],"insecure":["10.0.0.0/8"],` +
		`"proxy":{"https":"http://proxy.corp:3128","noProxy":""},"blockImageLoad":true,"roots":["AQ==","AwI=","/w=="]}`
	if string(b) != want {
		t.Fatalf("encoded:\n%s\nwant:\n%s", b, want)
	}
	const wantHash = "bc3ef9ab510c635f2de8a226a17c62a98cbb1c3c1256eb0764e0bacaeeee8005"
	if got := HashOf(b).Hex(); got != wantHash {
		t.Errorf("hash %s, want %s", got, wantHash)
	}
	back, err := DecodeGuestDoc(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if again, _ := back.Encode(); !bytes.Equal(again, b) {
		t.Fatalf("round trip changed the bytes")
	}
}

func TestGuestDocRoots(t *testing.T) {
	allow := fake{lists: map[string][]string{NameRegistryAllowList: {"ghcr.io"}}}
	// ImportWindowsCA=0 keeps the bundle to the stock roots: no store read.
	off := allow
	off.dwords = map[string]uint32{NameImportWindowsCA: 0}
	if d, err := mandatory(off).GuestDoc(noRoots); err != nil || d.Roots != nil || d.Allow == nil {
		t.Fatalf("ImportWindowsCA=0: %+v, %v", d, err)
	}
	if _, err := mandatory(allow).GuestDoc(func() (Roots, error) { return Roots{}, errors.New("denied") }); err == nil {
		t.Fatal("a store error was dropped")
	}
	// An allow-list over empty stores writes no roots field.
	if d, err := mandatory(allow).GuestDoc(func() (Roots, error) { return Roots{}, nil }); err != nil || d.Roots != nil {
		t.Fatalf("empty stores: %+v, %v", d, err)
	}
	// 1 MiB is the one limit, counted on the encoded bytes: about 700 roots of 1.1 KiB.
	many := make([][]byte, 700)
	for i := range many {
		many[i] = append([]byte{byte(i >> 8), byte(i)}, make([]byte, 1100)...)
	}
	d, err := mandatory(allow).GuestDoc(func() (Roots, error) { return Roots{Trusted: many}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Encode(); err != nil {
		t.Fatalf("700 roots: %v", err)
	}
	d.Roots = append(d.Roots, make([][]byte, 100)...)
	for i := 700; i < len(d.Roots); i++ {
		d.Roots[i] = append([]byte{0xff, byte(i)}, make([]byte, 1100)...)
	}
	if _, err := d.Encode(); !errors.Is(err, ErrGuestDocTooLarge) {
		t.Fatalf("800 roots: %v", err)
	}
}

// Values with the two characters the encoder escapes survive a round trip, and a value
// outside printable ASCII is refused rather than escaped some other way.
func TestGuestDocEscaping(t *testing.T) {
	v := `http://u:p"\x@proxy:3128`
	d := &GuestDoc{Proxy: &GuestProxy{HTTP: &v}}
	b, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if want := GuestDocHeader + `{"proxy":{"http":"http://u:p\"\\x@proxy:3128"}}`; string(b) != want {
		t.Fatalf("%s", b)
	}
	ctl := "a\tb"
	if _, err := (&GuestDoc{Proxy: &GuestProxy{HTTP: &ctl}}).Encode(); !errors.Is(err, ErrGuestDocMalformed) {
		t.Fatalf("a tab: %v", err)
	}
}

func TestDecodeGuestDocRefuses(t *testing.T) {
	h := GuestDocHeader
	for name, in := range map[string]string{
		"no header":        `{"blockImageLoad":true}`,
		"old header":       "hyperbutler-guest-policy-v0\n" + `{"blockImageLoad":true}`,
		"empty":            h + `{}`,
		"null field":       h + `{"mirrors":null,"blockImageLoad":true}`,
		"unknown field":    h + `{"blockImageLoad":true,"x":1}`,
		"whitespace":       h + `{"blockImageLoad": true}`,
		"trailing":         h + `{"blockImageLoad":true}` + "\n",
		"two objects":      h + `{"blockImageLoad":true}{}`,
		"false written":    h + `{"blockImageLoad":false,"mirrors":[]}`,
		"field order":      h + `{"insecure":[],"mirrors":[]}`,
		"empty allow":      h + `{"allow":[]}`,
		"upper case":       h + `{"allow":["GHCR.io"]}`,
		"hub alias":        h + `{"allow":["index.docker.io"]}`,
		"repeated entry":   h + `{"allow":["ghcr.io","ghcr.io"]}`,
		"bad mirror":       h + `{"mirrors":["ftp://m"]}`,
		"empty proxy":      h + `{"proxy":{}}`,
		"padded proxy":     h + `{"proxy":{"http":" http://p:1"}}`,
		"roots, no allow":  h + `{"blockImageLoad":true,"roots":["AQ=="]}`,
		"roots unsorted":   h + `{"allow":["ghcr.io"],"roots":["Ag==","AQ=="]}`,
		"roots repeated":   h + `{"allow":["ghcr.io"],"roots":["AQ==","AQ=="]}`,
		"root empty":       h + `{"allow":["ghcr.io"],"roots":[""]}`,
		"roots empty list": h + `{"allow":["ghcr.io"],"roots":[]}`,
		"escaped":          h + `{"allow":["ghcr\u002eio"]}`,
	} {
		if d, err := DecodeGuestDoc([]byte(in)); err == nil {
			t.Errorf("%s: accepted %+v", name, d)
		}
	}
	if _, err := DecodeGuestDoc(bytes.Repeat([]byte{' '}, MaxGuestDoc+1)); !errors.Is(err, ErrGuestDocTooLarge) {
		t.Errorf("oversized: %v", err)
	}
}

func TestHashFromCmdline(t *testing.T) {
	const hx = "00000000000000000000000000000000000000000000000000000000000000a1"
	for _, c := range []struct {
		in      string
		ok, bad bool
	}{
		{"console=hvc0 quiet", false, false},
		{"a " + CmdlineKey + "=" + hx + " b", true, false},
		{CmdlineKey + "=" + hx + "\n", true, false},
		{CmdlineKey + "=" + hx + " " + CmdlineKey + "=" + hx, false, true},
		{CmdlineKey, false, true},
		{CmdlineKey + "=", false, true},
		{CmdlineKey + "=" + strings.ToUpper(hx), false, true},
		{CmdlineKey + "=" + strings.Repeat("0", 64), false, true},
		{CmdlineKey + "=" + hx[:62], false, true},
		{CmdlineKey + "x=" + hx, false, false},
		{strings.Repeat("a", maxCmdline+1), false, true},
	} {
		h, ok, err := HashFromCmdline(c.in)
		if ok != c.ok || (err != nil) != c.bad {
			t.Errorf("%.80q: ok=%v err=%v", c.in, ok, err)
		}
		if ok && h.Hex() != hx {
			t.Errorf("%.80q: hash %s", c.in, h.Hex())
		}
	}
}
