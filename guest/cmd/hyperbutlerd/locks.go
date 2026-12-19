package main

import (
	"crypto/x509"
	"encoding/json"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/Higangssh/hyperbutler/guest/internal/regate"
	"github.com/Higangssh/hyperbutler/internal/daemoncfg"
	"github.com/Higangssh/hyperbutler/internal/dockerenv"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// gatePort is where the registry gate listens on 127.0.0.1. It is fixed, so a restarted
// hyperbutlerd serves the dockerd that is running, and a low one, so it does not get in
// the way of a published port (docker-proxy listens in the same network namespace).
const gatePort = 1021

var gateURL = "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(gatePort))

// policyWhy names the allow-list in messages dockerd passes on to the user.
const policyWhy = policy.NameRegistryAllowList + ` under HKLM\` + policy.KeyPath

// locks is what the installed policy document fixes in dockerd's settings, whatever the
// host sends (ADR 0013, "What is locked with an allow-list"). A nil *locks fixes nothing.
type locks struct {
	doc *policy.GuestDoc
	// hostGW is the guest's address for the Windows host's loopback, where a corporate
	// proxy policy that says 127.0.0.1 is reached; self is the guest's own network.
	hostGW netip.Addr
	self   netip.Prefix
	// dns is the guest network's DNS server, for containers (blockedResolver).
	dns netip.Addr
}

func (l *locks) gated() bool { return l != nil && l.doc.Allow != nil }

// daemonJSON returns the daemon.json dockerd gets for the host's b (empty: none): the
// registry mirrors and insecure registries are the policy's, and with an allow-list
// there are none but the policy's. With BlockImageLoad, hyperbutlerd is the first
// authorization plugin, before any of the user's. A b that says otherwise, or that sets a key
// hyperbutler owns (proxies would go around the gate), is refused, as the host's own
// check refuses it: only a changed client sends one.
func (l *locks) daemonJSON(b []byte) ([]byte, error) {
	if l == nil {
		return b, nil
	}
	var keys []daemoncfg.PolicyKey
	add := func(key, name string, v *[]string) {
		if v == nil {
			if !l.gated() {
				return
			}
			v, name = &[]string{}, policy.NameRegistryAllowList
		}
		j, _ := json.Marshal(*v)
		keys = append(keys, daemoncfg.PolicyKey{Key: key, Policy: name, Value: j})
	}
	add("registry-mirrors", policy.NameRegistryMirrors, l.doc.Mirrors)
	add("insecure-registries", policy.NameInsecureRegistries, l.doc.Insecure)
	if len(keys) == 0 && !l.doc.BlockImageLoad {
		return b, nil
	}
	if len(b) == 0 {
		b = nil
	}
	b, err := daemoncfg.Lock(b, keys)
	if err == nil && l.doc.BlockImageLoad {
		b, err = daemoncfg.WithFirst(b, "authorization-plugins", authzName)
	}
	if err != nil || !l.gated() || !l.dns.IsValid() {
		return b, err
	}
	j, _ := json.Marshal([]string{l.dns.String()})
	return daemoncfg.WithDefault(b, "dns", j)
}

// env returns dockerd's environment for the host's doc, the CA certificates dockerd
// trusts beyond the stock bundle (DER), and, with an allow-list, how the registry gate
// reaches registries. With an allow-list dockerd's only proxy is the gate, with no
// exceptions, and the certificates are the policy's: the host's are the user's to
// choose, and a CA of the user's could serve any image under an allowed name.
func (l *locks) env(host *dockerenv.Doc) (doc *dockerenv.Doc, certs [][]byte, up *regate.Upstream) {
	if !l.gated() {
		return host, host.Certs(), nil
	}
	up = &regate.Upstream{HTTPProxy: host.HTTPProxy, HTTPSProxy: host.HTTPSProxy, NoProxy: host.NoProxy}
	if p := l.doc.Proxy; p != nil {
		fixed := func(dst *string, v *string) {
			if v != nil {
				*dst, _ = dockerenv.RewriteLoopback(*v, l.hostGW)
			}
		}
		fixed(&up.HTTPProxy, p.HTTP)
		fixed(&up.HTTPSProxy, p.HTTPS)
		if p.NoProxy != nil {
			no := []string{"localhost", "127.0.0.1", "::1"}
			if l.self.IsValid() {
				no = append(no, l.self.Masked().String())
			}
			if *p.NoProxy != "" {
				no = append(no, *p.NoProxy)
			}
			up.NoProxy = strings.Join(no, ",")
		}
	}
	return &dockerenv.Doc{HTTPProxy: gateURL, HTTPSProxy: gateURL}, l.doc.Roots, up
}

// certPool is the pool of a PEM bundle, for an https:// proxy; nil if it has none.
func certPool(pem []byte) *x509.CertPool {
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(pem) {
		return nil
	}
	return p
}

// fwChain is the registry gate's chain in the filter table, and fwCgroup the cgroup the
// init starts dockerd in (and so the containerd, BuildKit and docker-proxy it runs; the
// containers have cgroups of their own under /docker).
const (
	fwChain  = "HB-REGISTRY"
	fwCgroup = "hyperbutler-dockerd"
)

// firewallRules is the iptables-restore input (with --noflush) that keeps the processes
// in fwCgroup from opening connections other than to the registry gate. It replaces the
// chain's rules as a whole, so it can run again.
//
// Only connections they open are refused, and only those that leave through eth0 or
// stay on this machine: docker-proxy is one of these processes, and it answers the
// clients of published ports and connects to containers over their bridges. dockerd
// itself does not connect to a container's address except through the gate, its only
// proxy. DNS leaves through eth0, since dockerd forwards the queries of containers on
// user networks; its own go to blockedResolver, on lo, and are refused.
func firewallRules(v6 bool, loopback []uint16) string {
	var b strings.Builder
	add := func(rule string) { b.WriteString("-A " + fwChain + " " + rule + "\n") }
	b.WriteString("*filter\n:" + fwChain + " - [0:0]\n")
	add("-o lo -p udp -m udp --dport 53 -j REJECT")
	add("-p tcp -m tcp ! --tcp-flags FIN,SYN,RST,ACK SYN -j RETURN")
	if !v6 {
		add("-d 127.0.0.1/32 -o lo -p tcp -m tcp --dport " + strconv.Itoa(gatePort) + " -j RETURN")
	}
	var last uint16
	for _, p := range loopback {
		if p != last {
			add("-o lo -p tcp -m tcp --dport " + strconv.Itoa(int(p)) + " -j RETURN")
		}
		last = p
	}
	add("-o lo -p tcp -j REJECT --reject-with tcp-reset")
	add("-o eth0 -p tcp -m tcp --dport 53 -j RETURN")
	add("-o eth0 -p tcp -j REJECT --reject-with tcp-reset")
	b.WriteString("COMMIT\n")
	return b.String()
}
