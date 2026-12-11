package policy

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// fake is a Source backed by maps. A value of the wrong type is in typeErr.
type fake struct {
	strs    map[string]string
	dwords  map[string]uint32
	lists   map[string][]string
	typeErr map[string]bool
}

func (f fake) String(n string) (string, bool, error) {
	if f.typeErr[n] {
		return "", true, errors.New("want a string")
	}
	v, ok := f.strs[n]
	return v, ok, nil
}

// DWORD returns 1 for a list in lists (the ADMX writes the switch with the list) unless
// dwords says otherwise.
func (f fake) DWORD(n string) (uint32, bool, error) {
	if f.typeErr[n] && f.lists[n] == nil {
		return 0, true, errors.New("want a number")
	}
	if v, ok := f.dwords[n]; ok {
		return v, ok, nil
	}
	if _, ok := f.lists[n]; ok {
		return 1, true, nil
	}
	return 0, false, nil
}

func (f fake) List(n string) ([]string, bool, error) {
	if f.typeErr[n] {
		return nil, true, errors.New("bad entry")
	}
	v, ok := f.lists[n]
	return v, ok, nil
}

func TestReadNothing(t *testing.T) {
	p := Read(nil, nil)
	if p.Any() || len(p.Blocking()) != 0 {
		t.Fatalf("no keys: %+v", p)
	}
	if p := Read(fake{}, fake{}); p.Any() {
		t.Fatalf("empty keys: %+v", p)
	}
}

func TestReadValues(t *testing.T) {
	m := fake{
		strs: map[string]string{
			NameProxyHTTPS:   " http://proxy.corp:3128 ",
			NameProxyNoProxy: ".corp.example, 10.0.0.0/8",
		},
		dwords: map[string]uint32{NameBlockImageLoad: 1, NameDisableSandbox: 0, NameDisableUpdateCheck: 1},
		lists: map[string][]string{
			NameRegistryAllowList:  {"Docker.io", "ghcr.io", "*.corp.example", "registry.corp:5000", "docker.io"},
			NameRegistryMirrors:    {"https://mirror.corp/"},
			NameInsecureRegistries: {},
		},
	}
	r := fake{
		strs:   map[string]string{NameProxyHTTP: "http://proxy.corp:3128"},
		dwords: map[string]uint32{NameImportWindowsCA: 1, NameBlockImageLoad: 1},
		lists:  map[string][]string{NameRegistryAllowList: {"anything.example"}},
	}
	p := Read(m, r)
	if len(p.Errors) != 0 {
		t.Fatalf("errors: %v", p.Errors)
	}
	mv := p.Mandatory
	if want := []string{"docker.io", "ghcr.io", "*.corp.example", "registry.corp:5000"}; !reflect.DeepEqual(mv.RegistryAllowList.V, want) {
		t.Errorf("allow list %v, want %v (lower case, deduplicated, in order)", mv.RegistryAllowList.V, want)
	}
	if !mv.InsecureRegistries.Set || len(mv.InsecureRegistries.V) != 0 {
		t.Errorf("an enabled empty insecure list is set and empty: %+v", mv.InsecureRegistries)
	}
	if mv.ProxyHTTPS != (Str{true, "http://proxy.corp:3128"}) {
		t.Errorf("proxy %+v", mv.ProxyHTTPS)
	}
	if !mv.ProxyNoProxy.Set || strings.Contains(mv.ProxyNoProxy.V, " ") {
		t.Errorf("no proxy not normalized: %+v", mv.ProxyNoProxy)
	}
	if mv.BlockImageLoad != (Bool{true, true}) || mv.DisableSandbox != (Bool{true, false}) {
		t.Errorf("booleans %+v %+v", mv.BlockImageLoad, mv.DisableSandbox)
	}
	rv := p.Recommended
	if !rv.ProxyHTTP.Set || !rv.ImportWindowsCA.V {
		t.Errorf("recommended %+v", rv)
	}
	if rv.BlockImageLoad.Set || rv.RegistryAllowList.Set {
		t.Errorf("a recommended value with no user setting behind it must be ignored: %+v", rv)
	}
}

func TestReadErrors(t *testing.T) {
	cases := []struct {
		name string
		src  fake
		key  string
	}{
		{"empty allow list", fake{lists: map[string][]string{NameRegistryAllowList: {}}}, NameRegistryAllowList},
		{"bad host", fake{lists: map[string][]string{NameRegistryAllowList: {"https://docker.io"}}}, NameRegistryAllowList},
		{"wildcard with port", fake{lists: map[string][]string{NameRegistryAllowList: {"*.corp.example:5000"}}}, NameRegistryAllowList},
		{"bare wildcard", fake{lists: map[string][]string{NameRegistryAllowList: {"*.com"}}}, NameRegistryAllowList},
		{"control char", fake{lists: map[string][]string{NameRegistryAllowList: {"a\x00b"}}}, NameRegistryAllowList},
		{"too many", fake{lists: map[string][]string{NameRegistryAllowList: make([]string, MaxListEntries+1)}}, NameRegistryAllowList},
		{"mirror ftp", fake{lists: map[string][]string{NameRegistryMirrors: {"ftp://m"}}}, NameRegistryMirrors},
		{"mirror creds", fake{lists: map[string][]string{NameRegistryMirrors: {"https://u:p@m.corp"}}}, NameRegistryMirrors},
		{"insecure junk", fake{lists: map[string][]string{NameInsecureRegistries: {"not a host"}}}, NameInsecureRegistries},
		{"proxy junk", fake{strs: map[string]string{NameProxyHTTP: "proxy.corp:3128 x"}}, NameProxyHTTP},
		{"dword 2", fake{dwords: map[string]uint32{NameBlockImageLoad: 2}}, NameBlockImageLoad},
		{"wrong type", fake{typeErr: map[string]bool{NameDisableSandbox: true}}, NameDisableSandbox},
		{"bad list entry", fake{typeErr: map[string]bool{NameRegistryMirrors: true}}, NameRegistryMirrors},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Read(c.src, nil)
			b := p.Blocking()
			if len(b) != 1 || b[0].Name != c.key {
				t.Fatalf("blocking %v, want one error on %s", b, c.key)
			}
			if !strings.Contains(b[0].Error(), `HKLM\SOFTWARE\Policies\hyperbutler\`+c.key) {
				t.Errorf("the error does not name the value: %v", b[0])
			}
			if !p.Any() {
				t.Error("a policy with only an error must count as configured")
			}
			// The value with the error is not used.
			if !reflect.DeepEqual(p.Mandatory, Values{}) {
				t.Errorf("a value that did not parse was used: %+v", p.Mandatory)
			}
		})
		t.Run(c.name+"/recommended", func(t *testing.T) {
			p := Read(nil, c.src)
			if len(p.Blocking()) != 0 {
				t.Errorf("a recommended value never blocks: %v", p.Blocking())
			}
		})
	}
}

func TestListSwitch(t *testing.T) {
	// Disabled (0) with entries left behind, or no switch at all: not set.
	for _, d := range []map[string]uint32{{NameRegistryAllowList: 0}, {}} {
		src := fake{dwords: d, lists: map[string][]string{}}
		if _, ok := d[NameRegistryAllowList]; ok {
			src.lists[NameRegistryAllowList] = []string{"docker.io"}
		}
		p := Read(src, nil)
		if p.Mandatory.RegistryAllowList.Set || len(p.Errors) != 0 {
			t.Errorf("%v: %+v %v", d, p.Mandatory.RegistryAllowList, p.Errors)
		}
	}
	// Enabled with no subkey: an empty list, which for the allow list is an error.
	p := Read(fake{dwords: map[string]uint32{NameRegistryAllowList: 1, NameRegistryMirrors: 1}}, nil)
	if len(p.Blocking()) != 1 || p.Blocking()[0].Name != NameRegistryAllowList {
		t.Errorf("enabled allow list with no entries: %v", p.Errors)
	}
	if !p.Mandatory.RegistryMirrors.Set || len(p.Mandatory.RegistryMirrors.V) != 0 {
		t.Errorf("enabled mirrors with no entries is set and empty: %+v", p.Mandatory.RegistryMirrors)
	}
	if p := Read(fake{dwords: map[string]uint32{NameRegistryMirrors: 2}}, nil); len(p.Blocking()) != 1 {
		t.Errorf("switch 2: %v", p.Errors)
	}
}

func TestConfiguredEmptyProxy(t *testing.T) {
	p := Read(fake{strs: map[string]string{NameProxyHTTPS: "  "}}, nil)
	if len(p.Errors) != 0 || p.Mandatory.ProxyHTTPS != (Str{true, ""}) {
		t.Fatalf("an empty proxy is configured as none: %+v %v", p.Mandatory.ProxyHTTPS, p.Errors)
	}
}

func TestCheckHosts(t *testing.T) {
	good := []string{"docker.io", "ghcr.io", "localhost:5000", "10.0.0.5:5000", "[fd00::1]:5000", "[fd00::1]", "a-b.c", "*.corp.example"}
	for _, s := range good {
		if _, err := CheckRegistryHost(s); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	bad := []string{"", "docker.io/", "a..b", "-a.b", "a.b:0", "a.b:65536", "a.b:080", "[fd00::1", "[1.2.3.4]:5", "*.b", "*.a.b:1", "a b", "a_b.c", "[fe80::1%eth0]:5"}
	for _, s := range bad {
		if _, err := CheckRegistryHost(s); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
	if v, err := CheckInsecureRegistry("10.1.2.3/8"); err != nil || v != "10.0.0.0/8" {
		t.Errorf("cidr: %q %v", v, err)
	}
}

func TestParseListNames(t *testing.T) {
	got, err := ParseListNames([]string{"10", "2", "", "1"})
	if err != nil || !reflect.DeepEqual(got, []string{"1", "2", "10"}) {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range [][]string{{"a"}, {"0"}, {"01"}, {"-1"}, {"99999999"}} {
		if _, err := ParseListNames(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestRefDomain(t *testing.T) {
	cases := map[string]string{
		"alpine":                         "docker.io",
		"alpine:3.20":                    "docker.io",
		"library/alpine":                 "docker.io",
		"docker.io/library/alpine":       "docker.io",
		"index.docker.io/library/alpine": "docker.io",
		"registry-1.docker.io/x/y":       "docker.io",
		"ghcr.io/o/r:tag":                "ghcr.io",
		"GHCR.io/o/r":                    "ghcr.io",
		"localhost/x":                    "localhost",
		"localhost:5000/x":               "localhost:5000",
		"Foo/bar":                        "foo",
		"myuser/app@sha256:abc":          "docker.io",
		"[fd00::1]:5000/x":               "[fd00::1]:5000",
	}
	for in, want := range cases {
		if got := RefDomain(in); got != want {
			t.Errorf("RefDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAllowsRegistry(t *testing.T) {
	var none *Policy
	if !none.AllowsRegistry("evil.example") || !(&Policy{}).AllowsRegistry("evil.example") {
		t.Fatal("no allow list allows everything")
	}
	p := Read(fake{lists: map[string][]string{NameRegistryAllowList: {"docker.io", "*.corp.example", "registry.corp:5000"}}}, nil)
	for host, want := range map[string]bool{
		"docker.io":                 true,
		"index.docker.io":           true,
		"registry-1.docker.io":      true,
		"ghcr.io":                   false,
		"a.corp.example":            true,
		"a.b.corp.example:5000":     true,
		"corp.example":              false,
		"evilcorp.example":          false,
		"registry.corp:5000":        true,
		"registry.corp":             false,
		"registry.corp:5001":        false,
		"a.corp.example.evil.com":   false,
		"REGISTRY.CORP:5000":        true,
		"[fd00::1]:5000":            false,
		"x.corp.example:5000/../ab": false,
	} {
		if got := p.AllowsRegistry(host); got != want {
			t.Errorf("AllowsRegistry(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestHubAliasEntries(t *testing.T) {
	for _, e := range []string{"index.docker.io", "registry-1.docker.io", "Docker.IO", "registry.hub.docker.com"} {
		p := Read(fake{lists: map[string][]string{NameRegistryAllowList: {e, "docker.io"}}}, nil)
		if len(p.Errors) != 0 {
			t.Fatalf("%s: %v", e, p.Errors)
		}
		if got := p.Mandatory.RegistryAllowList.V; len(got) != 1 || got[0] != "docker.io" {
			t.Errorf("%s: list %q, want [docker.io]", e, got)
		}
		for _, ref := range []string{"ubuntu", "index.docker.io/x/y", "docker.io/library/alpine"} {
			if !p.AllowsRegistry(RefDomain(ref)) {
				t.Errorf("entry %s: %s refused", e, ref)
			}
		}
	}
}

func TestListMarkers(t *testing.T) {
	got, err := ParseListNames([]string{"**delvals.", "2", "1", "**del.3"})
	if err != nil || len(got) != 2 || got[0] != "1" || got[1] != "2" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestMirrorErrorHidesPassword(t *testing.T) {
	for _, s := range []string{"https://u:hunter2@m.example", "ftp://u:hunter2@m.example", "https://u:hunter2@m.example/?q"} {
		_, err := CheckMirror(s)
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v", s, err)
		}
	}
}

// TestRefDomainDistribution has the cases of distribution/reference's domain split
// (splitDockerDomain) that decide a registry.
func TestRefDomainDistribution(t *testing.T) {
	for ref, want := range map[string]string{
		"ubuntu":                   "docker.io",
		"library/ubuntu":           "docker.io",
		"foo/bar/baz":              "docker.io",
		"docker.io/library/ubuntu": "docker.io",
		"index.docker.io/x/y":      "docker.io",
		"localhost/x":              "localhost",
		"localhost:5000/x":         "localhost:5000",
		"foo.com/bar":              "foo.com",
		"foo:5000/bar":             "foo:5000",
		"Foo/bar":                  "foo",
		"[fd00::1]:5000/x":         "[fd00::1]:5000",
		"docker.io:443/x":          "docker.io:443",
		"ghcr.io/o/r@sha256:" + strings.Repeat("a", 64): "ghcr.io",
		"ghcr.io/o/r:tag": "ghcr.io",
	} {
		if got := RefDomain(ref); got != want {
			t.Errorf("RefDomain(%q) = %q, want %q", ref, got, want)
		}
	}
}
