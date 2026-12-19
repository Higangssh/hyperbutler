package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/guestctl"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

func testDoc(t *testing.T) []byte {
	t.Helper()
	b, err := (&policy.GuestDoc{BlockImageLoad: true}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func cmdlineFor(b []byte) string {
	return "console=hvc0 " + policy.CmdlineKey + "=" + policy.HashOf(b).Hex() + " hyperbutler.daemoncfg=1"
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestGuestPolicyApply(t *testing.T) {
	doc := testDoc(t)
	path := filepath.Join(t.TempDir(), "run", "policy")
	calls := 0
	p := newGuestPolicy(cmdlineFor(doc), nil, path, func(*policy.GuestDoc, bool) error { calls++; return nil })
	if !p.enforced || p.done {
		t.Fatalf("enforced=%v done=%v", p.enforced, p.done)
	}
	other, _ := (&policy.GuestDoc{Mirrors: &[]string{}}).Encode()
	if r := p.apply(other); r.Code != guestctl.PolicyMismatch {
		t.Fatalf("another document: %+v", r)
	}
	if exists(path) || calls != 0 {
		t.Fatal("a mismatched document was installed")
	}
	if r := p.apply(doc); r.Code != guestctl.PolicyOK || calls != 1 {
		t.Fatalf("the document: %+v (installed %d times)", r, calls)
	}
	if b, _ := os.ReadFile(path); string(b) != string(doc) {
		t.Fatalf("installed %q", b)
	}
	if r := p.apply(doc); r.Code != guestctl.PolicyOK || calls != 1 {
		t.Fatalf("again: %+v (installed %d times)", r, calls)
	}
	if r := p.apply(other); r.Code != guestctl.PolicyMismatch {
		t.Fatalf("another after install: %+v", r)
	}
	// A restarted hyperbutlerd takes the installed document up again.
	calls2 := 0
	p2 := newGuestPolicy(cmdlineFor(doc), nil, path, func(_ *policy.GuestDoc, restarted bool) error {
		if !restarted {
			t.Error("not told it is a restart")
		}
		calls2++
		return nil
	})
	if !p2.done || calls2 != 1 {
		t.Fatalf("restart: done=%v installed %d", p2.done, calls2)
	}
}

// Bytes with the right hash that do not decode are a broker bug: not installed.
func TestGuestPolicyMalformed(t *testing.T) {
	bad := []byte(policy.GuestDocHeader + `{"x":1}`)
	path := filepath.Join(t.TempDir(), "policy")
	p := newGuestPolicy(cmdlineFor(bad), nil, path, func(*policy.GuestDoc, bool) error { t.Fatal("installed"); return nil })
	if r := p.apply(bad); r.Code != guestctl.PolicyMalformed || exists(path) {
		t.Fatalf("%+v", r)
	}
}

// Without a hash nothing is enforced and documents are dropped; a malformed hash, or a
// command line that cannot be read, fails closed: enforced, and nothing matches.
func TestGuestPolicyCommandLine(t *testing.T) {
	doc := testDoc(t)
	dir := t.TempDir()
	p := newGuestPolicy("console=hvc0 hyperbutler.daemoncfg=1", nil, filepath.Join(dir, "a"), func(*policy.GuestDoc, bool) error { return nil })
	if p.enforced {
		t.Fatal("enforced without a hash")
	}
	if r := p.apply(doc); r.Code != guestctl.PolicyNotEnforced || exists(filepath.Join(dir, "a")) {
		t.Fatalf("%+v", r)
	}
	for name, c := range map[string]struct {
		cmd string
		err error
	}{
		"malformed":  {policy.CmdlineKey + "=zz", nil},
		"twice":      {cmdlineFor(doc) + " " + policy.CmdlineKey + "=" + policy.HashOf(doc).Hex(), nil},
		"bare key":   {policy.CmdlineKey, nil},
		"unreadable": {"", errors.New("EIO")},
	} {
		p := newGuestPolicy(c.cmd, c.err, filepath.Join(dir, name), func(*policy.GuestDoc, bool) error { return nil })
		if !p.enforced {
			t.Errorf("%s: not enforced", name)
		}
		if r := p.apply(doc); r.Code != guestctl.PolicyMismatch {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

func TestReadyGate(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		name             string
		daemon, enforced bool
		order            []string
		after            []bool // the marker after each step
	}{
		{"plain", false, false, nil, nil},
		{"daemon only", true, false, []string{"daemon"}, []bool{true}},
		{"policy first", true, true, []string{"policy", "daemon"}, []bool{false, true}},
		{"daemon first", true, true, []string{"daemon", "policy"}, []bool{false, true}},
		{"policy, no daemon.json", false, true, []string{"policy"}, []bool{true}},
	} {
		path := filepath.Join(dir, c.name)
		g := newReadyGate(path, c.daemon, c.enforced)
		if want := !c.daemon && !c.enforced; exists(path) != want || g.open() != want {
			t.Fatalf("%s: at start the marker is %v", c.name, exists(path))
		}
		for i, step := range c.order {
			if step == "daemon" {
				g.daemonSettled()
			} else {
				g.policyInstalled()
			}
			if exists(path) != c.after[i] || g.open() != c.after[i] {
				t.Fatalf("%s: after %s the marker is %v", c.name, step, exists(path))
			}
		}
	}
	// A marker an earlier hyperbutlerd wrote counts.
	path := filepath.Join(dir, "left")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !newReadyGate(path, true, true).open() {
		t.Fatal("the marker left by an earlier hyperbutlerd is not open")
	}
}

// With a policy hash, a daemon.json committed before the document does not start
// dockerd: the init waits for the marker, and the apply does not wait for a dockerd
// that cannot come up yet. The document then opens the gate.
func TestDaemonConfigWaitsForPolicy(t *testing.T) {
	f := newFakeInit(t, false)
	f.d.gate = newReadyGate(f.d.ready, true, true)
	done := f.bootInit(t)
	t0 := time.Now()
	r := f.d.apply(context.Background(), []byte(`{"debug":true}`), false)
	if r.Code != guestctl.DaemonOK || time.Since(t0) > time.Second {
		t.Fatalf("apply: %+v after %v", r, time.Since(t0))
	}
	if exists(f.d.ready) {
		t.Fatal("daemon.ready before the policy document")
	}
	f.mu.Lock()
	gen := f.gen
	f.mu.Unlock()
	if gen != 0 {
		t.Fatal("dockerd started before the policy document")
	}
	f.d.gate.policyInstalled()
	<-done
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gen != 1 || !f.running {
		t.Fatalf("dockerd after the document: gen %d running %v", f.gen, f.running)
	}
}

func TestCmdline(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		want bool
	}{
		{"console=hvc0 hyperbutler.daemoncfg=1", true},
		{"hyperbutler.daemoncfg=1\n", true},
		{"hyperbutler.daemoncfg=10", false},
		{"xhyperbutler.daemoncfg=1", false},
		{"", false},
	} {
		if got := cmdlineHas(c.cmd, "hyperbutler.daemoncfg=1"); got != c.want {
			t.Errorf("%q: %v", c.cmd, got)
		}
	}
	path := filepath.Join(t.TempDir(), "cmdline")
	if err := os.WriteFile(path, []byte("a b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readCmdline(path); err != nil || got != "a b\n" {
		t.Fatalf("%q, %v", got, err)
	}
	if _, err := readCmdline(path + ".missing"); err == nil {
		t.Fatal("a missing command line read without an error")
	}
}
