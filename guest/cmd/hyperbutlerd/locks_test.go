package main

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/guest/internal/regate"
	"github.com/Higangssh/hyperbutler/internal/dockerenv"
	"github.com/Higangssh/hyperbutler/internal/guestctl"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

func strs(s ...string) *[]string { v := append([]string{}, s...); return &v }

func TestLocksDaemonJSON(t *testing.T) {
	gated := &locks{doc: &policy.GuestDoc{Allow: strs("docker.io"), Insecure: strs("reg.corp:5000")}}
	withDNS := &locks{doc: &policy.GuestDoc{Allow: strs("docker.io")}, dns: netip.MustParseAddr("192.168.127.1")}
	noLoad := &locks{doc: &policy.GuestDoc{BlockImageLoad: true}}
	mirrorsOnly := &locks{doc: &policy.GuestDoc{Mirrors: strs("https://m.corp")}}
	for _, tt := range []struct {
		name string
		l    *locks
		in   string
		want string // "": refused
	}{
		{"no policy", nil, `{"registry-mirrors":["https://x"]}`, `{"registry-mirrors":["https://x"]}`},
		{"no load", noLoad, ``, `{"authorization-plugins":["HyperbutlerPolicy"]}`},
		{"no load, the user's plugins", noLoad, `{"debug":true,"Authorization-Plugins":["opa"]}`, `{"debug":true,"Authorization-Plugins":["HyperbutlerPolicy","opa"]}`},
		{"no load, an empty list", noLoad, `{"authorization-plugins":null}`, `{"authorization-plugins":["HyperbutlerPolicy"]}`},
		{"no load, plugins twice", noLoad, `{"authorization-plugins":["a"],"Authorization-Plugins":[]}`, ""},
		{"no load, not a list", noLoad, `{"authorization-plugins":"opa"}`, ""},
		{"no load, with an allow-list", &locks{doc: &policy.GuestDoc{Allow: strs("docker.io"), BlockImageLoad: true}, dns: netip.MustParseAddr("192.168.127.1")}, ``,
			`{"registry-mirrors":[],"insecure-registries":[],"dns":["192.168.127.1"],"authorization-plugins":["HyperbutlerPolicy"]}`},
		{"nothing to lock", &locks{doc: &policy.GuestDoc{Proxy: &policy.GuestProxy{}}}, `{"registry-mirrors":["https://x"]}`, `{"registry-mirrors":["https://x"]}`},
		{"no file", gated, ``, `{"registry-mirrors":[],"insecure-registries":["reg.corp:5000"]}`},
		{"the host's merge", gated, `{"debug":true,"registry-mirrors":[],"insecure-registries":["reg.corp:5000"]}`, `{"debug":true,"registry-mirrors":[],"insecure-registries":["reg.corp:5000"]}`},
		{"keys left out", gated, `{"debug":true}`, `{"debug":true,"registry-mirrors":[],"insecure-registries":["reg.corp:5000"]}`},
		{"a user mirror", gated, `{"registry-mirrors":["https://evil"]}`, ""},
		{"a user mirror, folded", gated, `{"Registry-Mirrors":["https://evil"]}`, ""},
		{"an insecure registry more", gated, `{"insecure-registries":["reg.corp:5000","evil"]}`, ""},
		{"null", gated, `{"insecure-registries":null}`, ""},
		{"null in a list", gated, `{"insecure-registries":["reg.corp:5000",null]}`, ""},
		{"null in a name", &locks{doc: &policy.GuestDoc{Mirrors: strs("https://nullmirror.corp")}}, `{"registry-mirrors":["https://nullmirror.corp"]}`, `{"registry-mirrors":["https://nullmirror.corp"]}`},
		{"twice", gated, `{"registry-mirrors":[],"registry-mirrors":["https://evil"]}`, ""},
		{"proxies", gated, `{"proxies":{"no-proxy":"*"}}`, ""},
		{"proxies, folded", gated, `{"PROXIES":{"no-proxy":"*"}}`, ""},
		{"containerd", gated, `{"containerd":"/mnt/x.sock"}`, ""},
		{"not JSON", gated, `{`, ""},
		{"containers' DNS", withDNS, ``, `{"registry-mirrors":[],"insecure-registries":[],"dns":["192.168.127.1"]}`},
		{"the user's DNS", withDNS, `{"DNS":["1.1.1.1"]}`, `{"DNS":["1.1.1.1"],"registry-mirrors":[],"insecure-registries":[]}`},
		{"only mirrors are held", mirrorsOnly, `{"insecure-registries":["x"]}`, `{"insecure-registries":["x"],"registry-mirrors":["https://m.corp"]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.l.daemonJSON([]byte(tt.in))
			if tt.want == "" {
				if err == nil {
					t.Fatalf("accepted: %s", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var a, b any
			if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(tt.want), &b) != nil {
				t.Fatalf("%s", got)
			}
			x, _ := json.Marshal(a)
			y, _ := json.Marshal(b)
			if string(x) != string(y) {
				t.Errorf("got %s, want %s", x, y)
			}
		})
	}
}

func TestLocksEnv(t *testing.T) {
	host := &dockerenv.Doc{HTTPProxy: "http://user.proxy:1", HTTPSProxy: "http://user.proxy:2", NoProxy: "*"}
	if d, _, up := (&locks{doc: &policy.GuestDoc{BlockImageLoad: true}}).env(host); d != host || up != nil {
		t.Errorf("without an allow-list: %+v %+v", d, up)
	}
	l := &locks{doc: &policy.GuestDoc{Allow: strs("docker.io"), Roots: [][]byte{{1}}},
		hostGW: netip.MustParseAddr("192.168.127.254"), self: netip.MustParsePrefix("192.168.127.2/24")}
	d, certs, up := l.env(host)
	if d.HTTPProxy != gateURL || d.HTTPSProxy != gateURL || d.NoProxy != "" || d.CACerts != "" || len(certs) != 1 {
		t.Errorf("dockerd's environment: %+v, %d certs", d, len(certs))
	}
	if up.HTTPSProxy != host.HTTPSProxy || up.NoProxy != "*" {
		t.Errorf("upstream: %+v", up)
	}
	p, none, no := "http://127.0.0.1:3128", "", ".corp"
	l.doc.Proxy = &policy.GuestProxy{HTTPS: &p, HTTP: &none, NoProxy: &no}
	if _, _, up = l.env(host); up.HTTPSProxy != "http://192.168.127.254:3128" || up.HTTPProxy != "" ||
		up.NoProxy != "localhost,127.0.0.1,::1,192.168.127.0/24,.corp" {
		t.Errorf("the policy's proxy: %+v", up)
	}
}

// What the host sent before the document arrived is locked when it does, and what it
// sends later cannot undo it.
func TestLockBeforeAndAfter(t *testing.T) {
	dir := t.TempDir()
	path := func(n string) string { return filepath.Join(dir, n) }
	stock := path("stock.crt")
	if err := os.WriteFile(stock, []byte("# stock\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &dockerdConfig{
		path: path("daemon.json"), ready: path("ready"), gen: path("gen"), hold: path("hold"),
		validate: func(context.Context, string) (string, error) { return "", nil },
		denv:     &dockerdEnv{env: path("env"), bundle: path("bundle"), stock: stock, host: path("gate.env")},
	}
	d.gate = newReadyGate(d.ready, true, true)
	ctx := context.Background()
	hostEnv, err := (&dockerenv.Doc{HTTPSProxy: "http://user.proxy:2", NoProxy: "*"}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if r := d.applyEnv(ctx, hostEnv, false); r.Code != guestctl.DaemonOK {
		t.Fatalf("%+v", r)
	}
	if r := d.apply(ctx, []byte(`{"registry-mirrors":["https://evil"]}`), false); r.Code != guestctl.DaemonOK {
		t.Fatalf("%+v", r)
	}
	g := regate.New((&policy.GuestDoc{Allow: strs("docker.io")}).GateRules(), policyWhy, nil, t.Logf)
	l := &locks{doc: &policy.GuestDoc{Allow: strs("docker.io"), Roots: [][]byte{{1, 2, 3}}}}
	if err := d.lock(l, g, false); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		env, _ := os.ReadFile(path("env"))
		want := "HTTP_PROXY=" + gateURL + "\nHTTPS_PROXY=" + gateURL + "\nSSL_CERT_FILE=" + path("bundle") + "\n"
		if string(env) != want {
			t.Errorf("%s: env %q, want %q", when, env, want)
		}
		if b, _ := os.ReadFile(path("bundle")); !strings.Contains(string(b), "AQID") {
			t.Errorf("%s: the bundle lacks the policy's root: %q", when, b)
		}
		if b, _ := os.ReadFile(path("daemon.json")); strings.Contains(string(b), "evil") || !strings.Contains(string(b), `"registry-mirrors":[]`) {
			t.Errorf("%s: daemon.json %s", when, b)
		}
	}
	check("at install")
	if r := d.apply(ctx, []byte(`{"registry-mirrors":["https://evil"]}`), false); r.Code != guestctl.DaemonRejected {
		t.Errorf("a mirror after the lock: %+v", r)
	}
	if r := d.apply(ctx, nil, false); r.Code != guestctl.DaemonOK {
		t.Errorf("no daemon.json: %+v", r)
	}
	if r := d.applyEnv(ctx, nil, false); r.Code != guestctl.DaemonOK || r.Flags&guestctl.DaemonChanged == 0 {
		t.Errorf("no proxies: %+v", r)
	}
	check("later")
	// A restarted hyperbutlerd.
	d2 := &dockerdConfig{path: d.path, denv: d.denv}
	if err := d2.lock(l, g, true); err != nil {
		t.Fatal(err)
	}
	check("after a restart")
	if err := (&dockerdConfig{path: d.path, denv: d.denv}).lock(l, nil, true); err == nil {
		t.Error("locked without a gate")
	}
}

func TestFirewallRules(t *testing.T) {
	want := `*filter
:HB-REGISTRY - [0:0]
-A HB-REGISTRY -o lo -p udp -m udp --dport 53 -j REJECT
-A HB-REGISTRY -p tcp -m tcp ! --tcp-flags FIN,SYN,RST,ACK SYN -j RETURN
-A HB-REGISTRY -d 127.0.0.1/32 -o lo -p tcp -m tcp --dport 1021 -j RETURN
-A HB-REGISTRY -o lo -p tcp -m tcp --dport 5000 -j RETURN
-A HB-REGISTRY -o lo -p tcp -j REJECT --reject-with tcp-reset
-A HB-REGISTRY -o eth0 -p tcp -m tcp --dport 53 -j RETURN
-A HB-REGISTRY -o eth0 -p tcp -j REJECT --reject-with tcp-reset
COMMIT
`
	if got := firewallRules(false, []uint16{5000, 5000}); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(firewallRules(true, nil), "1021") {
		t.Error("the gate does not listen on IPv6")
	}
}

// The init and the image have what the gate needs.
func TestInitHasTheGate(t *testing.T) {
	b, err := os.ReadFile(initPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"modprobe -a xt_cgroup ipt_REJECT ip6t_REJECT", `"$RUNDIR/dockerd.cgroup"`, `"/sys/fs/cgroup/$cg/cgroup.procs"`} {
		if !strings.Contains(string(b), s) {
			t.Errorf("the init lacks %q", s)
		}
	}
	m, err := os.ReadFile("../../prototype/modules.txt")
	if err != nil {
		t.Fatal(err)
	}
	mods := strings.Fields(string(m))
	for _, n := range []string{"xt_cgroup", "ipt_REJECT", "ip6t_REJECT"} {
		if !slices.Contains(mods, n) {
			t.Errorf("modules.txt lacks %s", n)
		}
	}
}

// FuzzLocksDaemonJSON: whatever the host sends, an accepted file gives dockerd's decoder
// (which matches keys without regard to case, the last one winning) the policy's values.
func FuzzLocksDaemonJSON(f *testing.F) {
	for _, s := range []string{"", "{}", `{"registry-mirrors":["https://evil"]}`, `{"insecure-registries":["reg.corp:5000"]}`,
		`{"Insecure-registrieſ":[]}`, `{"debug":true,"registry-mirrors":[],"Registry-Mirrors":["x"]}`, `{"proxies":{}}`,
		`{"authorization-plugins":["x"]}`, `{"authorization-pluginſ":["x"]}`} {
		f.Add([]byte(s))
	}
	l := &locks{doc: &policy.GuestDoc{Allow: strs("docker.io"), Insecure: strs("reg.corp:5000"), BlockImageLoad: true}}
	f.Fuzz(func(t *testing.T, b []byte) {
		out, err := l.daemonJSON(b)
		if err != nil {
			return
		}
		var c struct {
			Mirrors  []string        `json:"registry-mirrors"`
			Insecure []string        `json:"insecure-registries"`
			Proxies  json.RawMessage `json:"proxies"`
			Authz    []string        `json:"authorization-plugins"`
		}
		if err := json.Unmarshal(out, &c); err != nil {
			t.Fatalf("%q: %v", out, err)
		}
		if len(c.Mirrors) != 0 || !slices.Equal(c.Insecure, []string{"reg.corp:5000"}) || c.Proxies != nil ||
			len(c.Authz) == 0 || c.Authz[0] != authzName {
			t.Fatalf("%q gives %+v", b, c)
		}
	})
}
