package policy

import (
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// blobHosts are the other hosts a pull from a well-known registry needs: registries
// answer a blob request with a redirect to their CDN, and some have a separate token
// server. An allow-list entry for the registry covers them in the guest's registry gate
// (ADR 0013). "*." covers subdomains.
//
// Only hosts that serve that registry alone belong here. registry.k8s.io, for example,
// redirects to regional *.pkg.dev hosts, where anyone can have a registry, so it has no
// entry. Sources, checked 2026-12-19 and measured with real pulls the same day:
// docs.docker.com/desktop/setup/allow-list, GitHub's self-hosted runner reference,
// access.redhat.com/articles/7084334 and microsoft/containerregistry's
// client-firewall-rules.md. The CDN hosts of public.ecr.aws and nvcr.io are not
// documented, only measured.
var blobHosts = map[string][]string{
	dockerHub: {
		"registry-1.docker.io", "index.docker.io", "registry.hub.docker.com", "auth.docker.io",
		"hub.docker.com", "production.cloudfront.docker.com", "production.cloudflare.docker.com",
	},
	"ghcr.io":                    {"pkg-containers.githubusercontent.com"},
	"quay.io":                    quayCDN,
	"registry.access.redhat.com": quayCDN,
	"registry.redhat.io":         quayCDN,
	"mcr.microsoft.com":          {"*.data.mcr.microsoft.com"},
	"public.ecr.aws":             {"d5l0dvt14r5h8.cloudfront.net"},
	"nvcr.io":                    {"layers.nvcr.io"},
}

var quayCDN = []string{
	"cdn.quay.io", "cdn01.quay.io", "cdn02.quay.io", "cdn03.quay.io", "cdn04.quay.io", "cdn05.quay.io", "cdn06.quay.io",
}

// GateRules decides which hosts the guest's registry gate connects dockerd to.
type GateRules struct {
	exact    map[string]bool // host:port, the host without brackets
	suffixes []string        // ".example.com": any subdomain, any port
	loopback []uint16
}

// GateRules returns the rules of d's allow-list, or nil when d has none.
//
// An entry without a port stands for ports 443 and 80, the ones a registry named
// without a port is reached on; an entry with a port for that port; and a wildcard for
// any port of any subdomain, as AllowsRegistry reads it. The policy's mirrors are
// allowed too.
func (d *GuestDoc) GateRules() *GateRules {
	if d == nil || d.Allow == nil {
		return nil
	}
	g := &GateRules{exact: map[string]bool{}}
	for _, e := range *d.Allow {
		g.add(e)
		for reg, hosts := range blobHosts {
			rest, wild := strings.CutPrefix(e, "*")
			if e == reg || wild && strings.HasSuffix(reg, rest) {
				for _, h := range hosts {
					g.add(h)
				}
			}
		}
	}
	if d.Mirrors != nil {
		for _, m := range *d.Mirrors {
			u, err := url.Parse(m)
			if err != nil {
				continue // DecodeGuestDoc checked it
			}
			port := u.Port()
			if port == "" {
				port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
			}
			g.addPort(strings.ToLower(u.Hostname()), port)
		}
	}
	sort.Slice(g.loopback, func(i, j int) bool { return g.loopback[i] < g.loopback[j] })
	return g
}

func (g *GateRules) add(e string) {
	if rest, ok := strings.CutPrefix(e, "*"); ok {
		g.suffixes = append(g.suffixes, rest)
		return
	}
	u := url.URL{Host: e}
	if p := u.Port(); p != "" {
		g.addPort(u.Hostname(), p)
		return
	}
	g.addPort(u.Hostname(), "443")
	g.addPort(u.Hostname(), "80")
}

func (g *GateRules) addPort(host, port string) {
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return
	}
	k := host + ":" + port
	if g.exact[k] {
		return
	}
	g.exact[k] = true
	if isLoopback(host) {
		g.loopback = append(g.loopback, uint16(n))
	}
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.Unmap().IsLoopback()
}

// Allows reports whether the gate may connect dockerd to host (a name or an IP address,
// without brackets) on port. Anything that is not a plain host name or address, such as
// a name with a trailing dot, is refused.
func (g *GateRules) Allows(host string, port uint16) bool {
	host = strings.ToLower(host)
	hp := host
	if strings.Contains(host, ":") {
		hp = "[" + host + "]"
	}
	if port == 0 || !validHostPort(hp) {
		return false
	}
	if g.exact[host+":"+strconv.Itoa(int(port))] {
		return true
	}
	for _, s := range g.suffixes {
		if strings.HasSuffix(host, s) && len(host) > len(s) {
			return true
		}
	}
	return false
}

// LoopbackPorts are the ports of the entries that name the guest's own loopback, such as
// localhost:5000 for a registry in a container. Go's HTTP clients never send those
// through a proxy, so dockerd must be let through to them directly. The entry's address
// is not kept: localhost:5000 opens port 5000 on every loopback address.
func (g *GateRules) LoopbackPorts() []uint16 { return append([]uint16(nil), g.loopback...) }
