package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Higangssh/hyperbutler/guest/internal/regate"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// startGate starts the registry gate for doc's allow-list and the firewall rules that
// make it dockerd's only way out. It leaves the name of dockerd's cgroup in cgroupFile,
// where the init reads it: an init that cannot put dockerd there does not start it.
// failed is called if the gate stops serving.
//
// The listener comes first. A container on the host network could take the port, and
// with it stand in for the gate, so a port that is taken is an error.
//
// dockerd's own name lookups are cut off (blockedResolver); the gate asks dns.
func startGate(doc *policy.GuestDoc, dns netip.Addr, cgroupRoot, cgroupFile string, failed func(error)) (*regate.Gate, error) {
	rules := doc.GateRules()
	ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", fmt.Sprint(gatePort)))
	if err != nil {
		return nil, fmt.Errorf("registry gate: %w", err)
	}
	if err := installFirewall(cgroupRoot, rules.LoopbackPorts()); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("registry gate: %w", err)
	}
	// /etc/resolv.conf is a link to it.
	if err := writeOpt("/run/resolv.conf", []byte("nameserver "+blockedResolver+"\n")); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("registry gate: %w", err)
	}
	if err := os.Chmod("/run/resolv.conf", 0o644); err != nil { //nolint:gosec // G302: world-readable, as resolv.conf is
		_ = ln.Close()
		return nil, fmt.Errorf("registry gate: %w", err)
	}
	if err := os.WriteFile(cgroupFile, []byte(fwCgroup+"\n"), 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("registry gate: %w", err)
	}
	g := regate.New(rules, policyWhy, resolver(dns), logf)
	go func() { failed(fmt.Errorf("registry gate: %w", g.Serve(ln))) }()
	logf("registry gate: dockerd reaches only the policy's registries (%d allow-list entries)", len(*doc.Allow))
	return g, nil
}

// resolver asks the DNS server dns, whatever resolv.conf says.
func resolver(dns netip.Addr) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, netip.AddrPortFrom(dns, 53).String())
	}}
}

func installFirewall(cgroupRoot string, loopback []uint16) error {
	if err := os.MkdirAll(filepath.Join(cgroupRoot, fwCgroup), 0o755); err != nil {
		return err
	}
	for _, v6 := range []bool{false, true} {
		tool := "iptables"
		if v6 {
			tool = "ip6tables"
		}
		if err := run(firewallRules(v6, loopback), tool+"-restore", "--noflush"); err != nil {
			return err
		}
		jump := firewallJump()
		if run("", tool, append([]string{"-C"}, jump...)...) == nil {
			continue // a restarted hyperbutlerd
		}
		if err := run("", tool, append([]string{"-I"}, jump...)...); err != nil {
			return err
		}
		if err := run("", tool, append([]string{"-C"}, jump...)...); err != nil {
			return err
		}
	}
	return nil
}

func run(stdin, name string, args ...string) error {
	c := exec.Command(name, args...) //nolint:gosec // G204: fixed tools and arguments built here
	c.Stdin = strings.NewReader(stdin)
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, lastLine(out))
	}
	return nil
}

// blockedResolver is the nameserver of the guest's own resolv.conf while the registry
// gate runs: an address nobody answers on, and which the firewall rules keep dockerd
// from. dockerd must not resolve registry names. With any mirror or insecure registry
// set, it looks up every registry's name, and one whose addresses are all in
// 127.0.0.0/8 (always insecure) or in a CIDR of insecure-registries is an insecure
// registry: no certificate check. The DNS server is the user's own network stack, so
// its answers could turn the check off for any name. A lookup that fails means secure.
//
// Containers do not use this resolver: daemonJSON gives dockerd the real server as the
// "dns" default, unless the user's daemon.json sets its own. The gate asks the real
// server itself.
const blockedResolver = "127.0.0.54"

// cmdlineValue returns the value of the argument key=value in the kernel command line
// text, or "".
func cmdlineValue(cmdline, key string) string {
	for _, a := range strings.Fields(cmdline) {
		if v, ok := strings.CutPrefix(a, key+"="); ok {
			return v
		}
	}
	return ""
}

func newLocks(doc *policy.GuestDoc, cmdline string) *locks {
	l := &locks{doc: doc}
	l.hostGW, _ = netip.ParseAddr(cmdlineValue(cmdline, "hyperbutler.hostgw"))
	l.self, _ = netip.ParsePrefix(cmdlineValue(cmdline, "hyperbutler.ip"))
	l.dns, _ = netip.ParseAddr(cmdlineValue(cmdline, "hyperbutler.dns"))
	return l
}

// firewallJump is the OUTPUT rule that sends fwCgroup's packets through fwChain.
func firewallJump() []string {
	return []string{"OUTPUT", "-m", "cgroup", "--path", fwCgroup, "-j", fwChain}
}
