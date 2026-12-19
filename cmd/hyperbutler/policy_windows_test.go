package main

import (
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/desktopimport"
	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

func TestPolicyChecks(t *testing.T) {
	if c := policyChecks(&policy.Policy{}, true, nil); c != nil {
		t.Fatalf("no policy, no lines: %+v", c)
	}
	p := &policy.Policy{
		Mandatory:   policy.Values{BlockImageLoad: policy.Bool{Set: true, V: true}},
		Recommended: policy.Values{ProxyHTTP: policy.Str{Set: true}},
		Errors: []policy.KeyError{
			{Name: policy.NameRegistryAllowList, Err: "entry 1: bad"},
			{Name: policy.NameProxyHTTPS, Recommended: true, Err: "bad"},
		},
	}
	st := &engine.State{Phase: engine.PhaseRunning, PolicyDigest: "old", Daemon: &engine.DaemonState{PolicyMissing: true, Error: "unknown key"}}
	cs := policyChecks(p, true, st)
	var got []string
	for _, c := range cs {
		if c.ID != "policy" {
			t.Errorf("id %q", c.ID)
		}
		got = append(got, c.Status+": "+c.Summary)
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{
		"fail: the managed policy has values hyperbutler cannot use",
		`RegistryAllowList: entry 1: bad`,
		"warn: recommended policy values that cannot be used are ignored",
		"info: managed policy in force",
		"BlockImageLoad, ProxyHttp (recommended)",
		"warn: your account is in Hyper-V Administrators",
		"warn: the running engine started with another policy",
		"warn: dockerd runs without the registry settings of the policy",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	// The same digest, no member, nothing broken: only the summary.
	ok := &policy.Policy{Mandatory: policy.Values{BlockImageLoad: policy.Bool{Set: true, V: true}}}
	cs = policyChecks(ok, false, &engine.State{Phase: engine.PhaseRunning, PolicyDigest: ok.Digest()})
	if len(cs) != 1 || cs[0].Status != doctorInfo || !strings.Contains(cs[0].Summary, "the VM enforces BlockImageLoad;") {
		t.Errorf("%+v", cs)
	}
	// The broker enforces DisableSandbox, alone and beside what the VM enforces.
	sandbox := &policy.Policy{Mandatory: policy.Values{DisableSandbox: policy.Bool{Set: true, V: true}}}
	cs = policyChecks(sandbox, false, nil)
	if len(cs) != 1 || !strings.Contains(cs[0].Summary, ". the broker service enforces DisableSandbox; hyperbutler applies any others itself") {
		t.Errorf("%+v", cs)
	}
	sandbox.Mandatory.BlockImageLoad = policy.Bool{Set: true, V: true}
	cs = policyChecks(sandbox, false, nil)
	if len(cs) != 1 || !strings.Contains(cs[0].Summary, "the VM enforces BlockImageLoad; the broker service enforces DisableSandbox;") {
		t.Errorf("%+v", cs)
	}
	// With an allow-list the VM enforces, and the user's own CA certificates are out.
	gated := &policy.Policy{Mandatory: policy.Values{RegistryAllowList: policy.List{Set: true, V: []string{"docker.io"}}}}
	cs = policyChecks(gated, false, nil)
	if len(cs) != 2 || !strings.Contains(cs[0].Summary, "the VM enforces RegistryAllowList") || !strings.Contains(cs[1].Summary, "ca.extraFile") {
		t.Errorf("%+v", cs)
	}
}

func TestPolicyRefuses(t *testing.T) {
	if policyRefuses("x", policy.NameDisableSandbox, false) != nil {
		t.Fatal("off is no refusal")
	}
	err := policyRefuses("hyperbutler sandbox", policy.NameDisableSandbox, true)
	if err == nil || !strings.Contains(err.Error(), `DisableSandbox under HKLM\SOFTWARE\Policies\hyperbutler`) {
		t.Fatal(err)
	}
}

func TestImportPolicy(t *testing.T) {
	old := machinePolicy
	t.Cleanup(func() { machinePolicy = old })
	machinePolicy = func() *policy.Policy {
		return &policy.Policy{Mandatory: policy.Values{BlockImageLoad: policy.Bool{Set: true, V: true}}}
	}
	if err := importPolicy(desktopimport.Selection{Volumes: []string{"v"}}); err != nil {
		t.Errorf("volumes only: %v", err)
	}
	for _, sel := range []desktopimport.Selection{{Images: []string{"a"}}, {AllImages: true}} {
		if err := importPolicy(sel); err == nil || !strings.Contains(err.Error(), "BlockImageLoad") {
			t.Errorf("%+v: %v", sel, err)
		}
	}
}
