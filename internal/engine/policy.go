package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"

	"github.com/Higangssh/hyperbutler/internal/daemoncfg"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// The machine's managed policy, phase 1 of ADR 0013: applied here, in the user's own
// process, so it is advisory. It keeps an honest user's settings in line with IT's; it
// does not stop a user who edits files or runs another client.

// WithPolicy returns the settings in effect under the machine's policy p: a mandatory
// value replaces the user's, and a recommended one is used where the user set nothing.
// s, the contents of settings.json, is not changed; nil s stays nil.
func (s *Settings) WithPolicy(p *policy.Policy) *Settings {
	if s == nil || !p.Any() {
		return s
	}
	cp := *s
	cp.CAImport = copyBoolPtr(s.CAImport)
	cp.UpdateCheck = copyBoolPtr(s.UpdateCheck)
	m, r := p.Mandatory, p.Recommended
	str := func(dst *string, m, r policy.Str) {
		switch {
		case m.Set:
			*dst = m.V
		case *dst == "" && r.Set:
			*dst = r.V
		}
	}
	str(&cp.HTTPProxy, m.ProxyHTTP, r.ProxyHTTP)
	str(&cp.HTTPSProxy, m.ProxyHTTPS, r.ProxyHTTPS)
	str(&cp.NoProxy, m.ProxyNoProxy, r.ProxyNoProxy)
	boolean := func(dst **bool, m, r policy.Bool, invert bool) {
		var v bool
		switch {
		case m.Set:
			v = m.V
		case *dst == nil && r.Set:
			v = r.V
		default:
			return
		}
		if invert {
			v = !v
		}
		*dst = &v
	}
	boolean(&cp.CAImport, m.ImportWindowsCA, r.ImportWindowsCA, false)
	boolean(&cp.UpdateCheck, m.DisableUpdateCheck, r.DisableUpdateCheck, true)
	return &cp
}

func copyBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	b := *p
	return &b
}

// PolicyLocation names where a policy value lives, for messages.
func PolicyLocation(name string) string {
	return fmt.Sprintf(`%s under HKLM\%s`, name, policy.KeyPath)
}

// DaemonPolicy returns the daemon.json keys the mandatory policy sets
// (REQ-POL-003): registry-mirrors and insecure-registries. With a registry allow-list
// the ones it does not set are held empty, as the guest holds them: a mirror or an
// insecure registry of the user's could serve any image under an allowed name.
func DaemonPolicy(p *policy.Policy) []daemoncfg.PolicyKey {
	if p == nil {
		return nil
	}
	var keys []daemoncfg.PolicyKey
	add := func(key, name string, l policy.List) {
		if !l.Set {
			if !p.Mandatory.RegistryAllowList.Set {
				return
			}
			name = policy.NameRegistryAllowList
		}
		v := l.V
		if v == nil {
			v = []string{}
		}
		b, _ := json.Marshal(v)
		keys = append(keys, daemoncfg.PolicyKey{Key: key, Policy: PolicyLocation(name), Value: b})
	}
	add("registry-mirrors", policy.NameRegistryMirrors, p.Mandatory.RegistryMirrors)
	add("insecure-registries", policy.NameInsecureRegistries, p.Mandatory.InsecureRegistries)
	return keys
}

var (
	pullPath        = regexp.MustCompile(`^(/v[0-9.]+)?/images/create$`)
	loadPath        = regexp.MustCompile(`^(/v[0-9.]+)?/images/load$`)
	pushPath        = regexp.MustCompile(`^(/v[0-9.]+)?/images/(.+)/push$`)
	pluginPullPath  = regexp.MustCompile(`^(/v[0-9.]+)?/plugins/pull$`)
	pluginUpgrdPath = regexp.MustCompile(`^(/v[0-9.]+)?/plugins/.+/upgrade$`)
)

// PolicyAdmit returns the Docker API proxy's request check for p (REQ-POL-002, -004,
// phase 1), or nil when p restricts nothing the proxy sees. It refuses pulls and pushes
// of registries the allow-list leaves out, and image load and import under
// BlockImageLoad. The guest enforces both, builds included (ADR 0013, phase 2); this
// check answers sooner, and is all there is with a broker that predates phase 2.
func PolicyAdmit(p *policy.Policy) func(*http.Request) error {
	if p == nil || !p.Mandatory.RegistryAllowList.Set && !p.Mandatory.BlockImageLoad.V {
		return nil
	}
	m := p.Mandatory
	registry := func(what, ref string) error {
		if ref == "" {
			return nil // dockerd refuses it itself
		}
		host := policy.RefDomain(ref)
		if p.AllowsRegistry(host) {
			return nil
		}
		return fmt.Errorf("%s %s: the registry %s is not allowed by your organization's policy (%s)", what, ref, host, PolicyLocation(policy.NameRegistryAllowList))
	}
	load := func(what string) error {
		return fmt.Errorf("%s is turned off by your organization's policy (%s)", what, PolicyLocation(policy.NameBlockImageLoad))
	}
	return func(req *http.Request) error {
		if req.Method != http.MethodPost {
			return nil
		}
		path := req.URL.Path
		switch {
		case pullPath.MatchString(path):
			// As dockerd decides (postImagesCreate): a fromImage makes it a pull,
			// whatever else the query has; without one it is an import.
			q := req.URL.Query()
			if img := q.Get("fromImage"); img != "" {
				return registry("pull", img)
			}
			if m.BlockImageLoad.V {
				return load("docker import")
			}
			return nil
		case loadPath.MatchString(path):
			if m.BlockImageLoad.V {
				return load("docker load")
			}
		case pushPath.MatchString(path):
			return registry("push", pushPath.FindStringSubmatch(path)[2])
		case pluginPullPath.MatchString(path), pluginUpgrdPath.MatchString(path):
			return registry("plugin install", req.URL.Query().Get("remote"))
		}
		return nil
	}
}
