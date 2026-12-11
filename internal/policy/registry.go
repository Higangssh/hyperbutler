package policy

import "strings"

// Docker Hub's reference domain and the other names that reach it. An allow-list entry
// "docker.io" covers all of them, and an image named with any of them is Docker Hub's.
const dockerHub = "docker.io"

var hubAliases = map[string]bool{
	"docker.io":               true,
	"index.docker.io":         true,
	"registry-1.docker.io":    true,
	"registry.hub.docker.com": true,
}

// RefDomain returns the registry host of an image reference, the way the docker CLI
// and dockerd split it (distribution/reference): the part before the first "/" when it
// has a "." or ":", is "localhost", or has an upper-case letter; otherwise Docker Hub.
// Docker Hub's aliases come back as "docker.io". The result is lower case.
func RefDomain(ref string) string {
	i := strings.IndexByte(ref, '/')
	if i < 0 {
		return dockerHub
	}
	d := ref[:i]
	if !strings.ContainsAny(d, ".:") && d != "localhost" && strings.ToLower(d) == d {
		return dockerHub
	}
	d = strings.ToLower(d)
	if hubAliases[d] {
		return dockerHub
	}
	return d
}

// AllowsRegistry reports whether the mandatory allow-list lets images come from
// registry host (as RefDomain returns it). Without an allow-list, every registry is
// allowed. The registries of the mandatory mirror policy are Docker Hub's mirrors and
// change nothing here: a Docker Hub image still needs docker.io in the list.
func (p *Policy) AllowsRegistry(host string) bool {
	if p == nil || !p.Mandatory.RegistryAllowList.Set {
		return true
	}
	host = strings.ToLower(host)
	if !validHostPort(host) {
		return false // not a registry host: nothing on the list can mean it
	}
	if hubAliases[host] {
		host = dockerHub
	}
	for _, e := range p.Mandatory.RegistryAllowList.V {
		if rest, ok := strings.CutPrefix(e, "*."); ok {
			// A wildcard covers subdomains (and any port on them), not the domain itself.
			h := host
			if i := strings.LastIndexByte(h, ':'); i >= 0 && !strings.HasSuffix(h, "]") {
				h = h[:i]
			}
			if strings.HasSuffix(h, "."+rest) {
				return true
			}
			continue
		}
		if e == host {
			return true
		}
	}
	return false
}
