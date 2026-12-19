package policy

import (
	"slices"
	"testing"
)

func gateFor(t *testing.T, mirrors []string, allow ...string) *GateRules {
	t.Helper()
	d := &GuestDoc{Allow: &allow}
	if mirrors != nil {
		d.Mirrors = &mirrors
	}
	b, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if d, err = DecodeGuestDoc(b); err != nil {
		t.Fatal(err)
	}
	return d.GateRules()
}

func TestGateRules(t *testing.T) {
	type c struct {
		host string
		port uint16
		want bool
	}
	for _, tt := range []struct {
		name    string
		allow   []string
		mirrors []string
		cases   []c
	}{
		{"docker hub and its CDN", []string{"docker.io"}, nil, []c{
			{"registry-1.docker.io", 443, true}, {"auth.docker.io", 443, true}, {"REGISTRY-1.docker.io", 443, true},
			{"production.cloudfront.docker.com", 443, true}, {"registry-1.docker.io", 5000, false},
			{"evil.docker.io", 443, false}, {"ghcr.io", 443, false}, {"registry-1.docker.io.evil.com", 443, false},
			{"registry-1.docker.io.", 443, false}, {"", 443, false}, {"registry-1.docker.io", 0, false},
		}},
		{"a wildcard CDN", []string{"mcr.microsoft.com"}, nil, []c{
			{"eastasia.data.mcr.microsoft.com", 443, true}, {"data.mcr.microsoft.com", 443, false},
			{"evildata.mcr.microsoft.com", 443, false}, {"www.microsoft.com", 443, false},
		}},
		{"ports", []string{"registry.corp:5000", "other.corp"}, nil, []c{
			{"registry.corp", 5000, true}, {"registry.corp", 443, false},
			{"other.corp", 443, true}, {"other.corp", 80, true}, {"other.corp", 5000, false},
		}},
		{"a wildcard", []string{"*.corp.example"}, nil, []c{
			{"a.corp.example", 5000, true}, {"a.b.corp.example", 443, true},
			{"corp.example", 443, false}, {"evilcorp.example", 443, false}, {".corp.example", 443, false},
		}},
		{"a wildcard that covers a known registry", []string{"*.access.redhat.com"}, nil, []c{
			{"registry.access.redhat.com", 443, true}, {"cdn01.quay.io", 443, true}, {"quay.io", 443, false},
		}},
		{"addresses", []string{"10.0.0.5:5000", "[fd00::1]:5000"}, nil, []c{
			{"10.0.0.5", 5000, true}, {"10.0.0.50", 5000, false}, {"fd00::1", 5000, true}, {"fd00::1%eth0", 5000, false},
		}},
		{"mirrors", []string{"ghcr.io"}, []string{"https://Mirror.corp", "http://m2.corp:8080/x"}, []c{
			{"mirror.corp", 443, true}, {"mirror.corp", 80, false}, {"m2.corp", 8080, true}, {"registry-1.docker.io", 443, false},
		}},
		{"no shared hosts for registry.k8s.io", []string{"registry.k8s.io"}, nil, []c{
			{"registry.k8s.io", 443, true}, {"asia-northeast2-docker.pkg.dev", 443, false},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := gateFor(t, tt.mirrors, tt.allow...)
			for _, c := range tt.cases {
				if got := g.Allows(c.host, c.port); got != c.want {
					t.Errorf("Allows(%q, %d) = %v", c.host, c.port, got)
				}
			}
		})
	}
	if (&GuestDoc{BlockImageLoad: true}).GateRules() != nil {
		t.Error("rules without an allow-list")
	}
}

func TestGateLoopbackPorts(t *testing.T) {
	g := gateFor(t, nil, "localhost:5000", "127.0.0.1:5001", "docker.io", "localhost", "[::1]:5000")
	if got := g.LoopbackPorts(); !slices.Equal(got, []uint16{80, 443, 5000, 5000, 5001}) {
		t.Errorf("%v", got)
	}
	if g := gateFor(t, nil, "docker.io"); len(g.LoopbackPorts()) != 0 {
		t.Errorf("%v", g.LoopbackPorts())
	}
}

// Every alias must be a valid entry of its own, and the registry itself must be one the
// allow-list can name.
func TestBlobHostsValid(t *testing.T) {
	for reg, hosts := range blobHosts {
		for _, h := range append([]string{reg}, hosts...) {
			if h == "index.docker.io" || h == "registry-1.docker.io" || h == "registry.hub.docker.com" {
				continue // normalized to docker.io
			}
			if n, err := CheckRegistryHost(h); err != nil || n != h {
				t.Errorf("%s: %q, %v", reg, n, err)
			}
		}
	}
}

// What the gate allows must be an entry's host, a subdomain of a wildcard, or an alias:
// with one fixed entry, nothing but that host passes.
func FuzzGateAllows(f *testing.F) {
	for _, s := range []string{"reg.corp", "reg.corp.", "REG.corp", "a.reg.corp", "::1", "reg.corp:443", "reg.corp\x00", "[reg.corp]", "a.wild.example", ".wild.example"} {
		f.Add(s, uint16(443))
	}
	allow := []string{"reg.corp:443", "*.wild.example"}
	g := (&GuestDoc{Allow: &allow}).GateRules()
	f.Fuzz(func(t *testing.T, host string, port uint16) {
		if !g.Allows(host, port) {
			return
		}
		p := &Policy{}
		p.Mandatory.RegistryAllowList = List{Set: true, V: allow}
		hp := host
		if port == 443 && len(host) == len("reg.corp") {
			hp += ":443"
		}
		if !p.AllowsRegistry(hp) {
			t.Fatalf("the gate allows %q:%d, the allow-list does not", host, port)
		}
	})
}
