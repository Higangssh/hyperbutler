package policy

import (
	"bytes"
	"strings"
	"testing"
)

// FuzzRead feeds Read a policy key built from the input. Each line is "s NAME VALUE",
// "d NAME NUMBER" or "l NAME ENTRY" (one list entry). Read must not panic, must keep
// every value it accepts within the limits, and must never both use a value and report
// it as an error.
func FuzzRead(f *testing.F) {
	f.Add("l RegistryAllowList docker.io\nl RegistryAllowList *.corp.example\nd BlockImageLoad 1\ns ProxyHttps http://p:3128")
	f.Add("l RegistryAllowList \nd DisableSandbox 7")
	f.Add("l RegistryMirrors https://m.corp/\nl InsecureRegistries 10.0.0.0/8\ns ProxyNoProxy .corp,10.0.0.0/8")
	f.Fuzz(func(t *testing.T, in string) {
		src := fake{strs: map[string]string{}, dwords: map[string]uint32{}, lists: map[string][]string{}}
		for _, line := range strings.Split(in, "\n") {
			kind, rest, _ := strings.Cut(line, " ")
			name, val, _ := strings.Cut(rest, " ")
			switch kind {
			case "s":
				src.strs[name] = val
			case "d":
				var n uint32
				for _, c := range val {
					n = n*10 + uint32(c%10)
				}
				src.dwords[name] = n
			case "l":
				src.lists[name] = append(src.lists[name], val)
			}
		}
		p := Read(src, src)
		errs := map[string]bool{}
		for _, e := range p.Errors {
			if !e.Recommended {
				errs[e.Name] = true
			}
		}
		for _, l := range []struct {
			name string
			v    List
		}{
			{NameRegistryAllowList, p.Mandatory.RegistryAllowList},
			{NameRegistryMirrors, p.Mandatory.RegistryMirrors},
			{NameInsecureRegistries, p.Mandatory.InsecureRegistries},
		} {
			if l.v.Set && errs[l.name] {
				t.Fatalf("%s is both used and an error", l.name)
			}
			if len(l.v.V) > MaxListEntries {
				t.Fatalf("%s has %d entries", l.name, len(l.v.V))
			}
			for _, e := range l.v.V {
				if e == "" || len(e) > MaxEntryLen || strings.ContainsAny(e, " \t\r\n\x00") {
					t.Fatalf("%s accepted %q", l.name, e)
				}
			}
		}
		if p.Mandatory.RegistryAllowList.Set && len(p.Mandatory.RegistryAllowList.V) == 0 {
			t.Fatal("an empty allow list was accepted")
		}
		for _, e := range p.Mandatory.RegistryAllowList.V {
			// An accepted entry must allow its own host (a wildcard: a subdomain of it).
			host := e
			if rest, ok := strings.CutPrefix(e, "*."); ok {
				host = "x." + rest
			}
			if !p.AllowsRegistry(host) {
				t.Fatalf("entry %q does not allow %q", e, host)
			}
		}
	})
}

// FuzzRefDomain checks that RefDomain never panics and that what it returns is what
// AllowsRegistry is asked about: lower case, no "/".
func FuzzRefDomain(f *testing.F) {
	for _, s := range []string{"alpine", "ghcr.io/o/r:t", "localhost:5000/x", "Foo/bar", "[::1]:5000/x", "/x", "a/"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, ref string) {
		d := RefDomain(ref)
		if d != strings.ToLower(d) || strings.Contains(d, "/") {
			t.Fatalf("RefDomain(%q) = %q", ref, d)
		}
		if !(&Policy{}).AllowsRegistry(d) {
			t.Fatal("no policy refused a registry")
		}
	})
}

// FuzzDecodeGuestDoc: the guest's decoder accepts only canonical documents, so whatever
// it accepts re-encodes to exactly the input (one byte form per document, one hash).
func FuzzDecodeGuestDoc(f *testing.F) {
	h := GuestDocHeader
	for _, s := range []string{
		h + `{"blockImageLoad":true}`,
		h + `{"allow":["docker.io","*.corp.example"],"mirrors":[],"insecure":["10.0.0.0/8"],"roots":["AQ==","/w=="]}`,
		h + `{"proxy":{"http":"http://p:3128","noProxy":".corp,10.0.0.0/8"}}`,
		h + `{"mirrors":["https://m.corp/"]}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		d, err := DecodeGuestDoc(in)
		if err != nil {
			return
		}
		out, err := d.Encode()
		if err != nil {
			t.Fatalf("accepted %q but cannot encode it: %v", in, err)
		}
		if !bytes.Equal(out, in) {
			t.Fatalf("accepted a non-canonical document:\n%q\nre-encodes to\n%q", in, out)
		}
	})
}

// FuzzHashFromCmdline: the guest reads the hash from /proc/cmdline. It accepts only one
// well-formed, non-zero key whose hash prints back to the same hex; every other mention
// of the key is an error (fail closed), never a quiet "no policy".
func FuzzHashFromCmdline(f *testing.F) {
	const hx = "00000000000000000000000000000000000000000000000000000000000000a1"
	for _, s := range []string{
		"console=hvc0 quiet",
		"a " + CmdlineKey + "=" + hx + " b",
		CmdlineKey + "=" + hx + "\n",
		CmdlineKey + "=" + hx + " " + CmdlineKey + "=" + hx,
		CmdlineKey,
		CmdlineKey + "=",
		CmdlineKey + "=" + strings.ToUpper(hx),
		CmdlineKey + "x=" + hx,
		"\t" + CmdlineKey + "=" + hx + "\t",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		h, ok, err := HashFromCmdline(in)
		if ok && err != nil {
			t.Fatalf("%q: both a hash and an error", in)
		}
		if ok {
			if h.IsZero() {
				t.Fatalf("%q: accepted a zero hash", in)
			}
			if !strings.Contains(in, CmdlineKey+"="+h.Hex()) {
				t.Fatalf("%q: hash %s is not in the text", in, h.Hex())
			}
		}
		if !ok && err == nil && strings.Contains(in, CmdlineKey) {
			for _, a := range strings.Fields(in) {
				if a == CmdlineKey || strings.HasPrefix(a, CmdlineKey+"=") {
					t.Fatalf("%q: names the key but reads as no policy", in)
				}
			}
		}
	})
}
