//go:build windows

package main

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
)

// TestSandboxQuit: what the installer runs ends the manager, also under a policy that turns the
// sandbox off, and makes nothing where there is none.
func TestSandboxQuit(t *testing.T) {
	home, _ := testHome(t)
	old := machinePolicy
	t.Cleanup(func() { machinePolicy = old })
	machinePolicy = func() *policy.Policy {
		return &policy.Policy{Mandatory: policy.Values{DisableSandbox: policy.Bool{Set: true, V: true}}}
	}
	if code, out, e := runCLI(t, "sandbox", "quit"); code != 0 || out+e != "" {
		t.Fatalf("without a manager: %d %q %q", code, out, e)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("it made %s: %v", home, err)
	}
	if code, _, e := runCLI(t, "sandbox", "ls"); code != 1 || !strings.Contains(e, "DisableSandbox") {
		t.Fatalf("under the policy: %d %q", code, e)
	}

	pipe := manager.PipeName(engine.Layout{Home: home}.Tag())
	ready, ended := make(chan struct{}), make(chan error, 1)
	go func() {
		ended <- manager.Run(context.Background(), pipe, nil, t.TempDir(), slog.New(slog.DiscardHandler), func(*manager.Manager) { close(ready) })
	}()
	select {
	case <-ready:
	case err := <-ended:
		t.Fatal(err)
	}
	if code, out, e := runCLI(t, "sandbox", "quit"); code != 0 || out+e != "" {
		t.Fatalf("%d %q %q", code, out, e)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the manager still runs")
	}
}

// TestSandboxDisabled: the manager refuses what the broker refuses.
func TestSandboxDisabled(t *testing.T) {
	for name, tc := range map[string]struct {
		p    *policy.Policy
		want string
	}{
		"none":  {&policy.Policy{}, ""},
		"off":   {&policy.Policy{Mandatory: policy.Values{DisableSandbox: policy.Bool{Set: true}}}, ""},
		"on":    {&policy.Policy{Mandatory: policy.Values{DisableSandbox: policy.Bool{Set: true, V: true}}}, "DisableSandbox"},
		"wrong": {&policy.Policy{Errors: []policy.KeyError{{Name: policy.NameDisableSandbox, Err: "not a DWORD"}}}, "not a DWORD"},
	} {
		if err := sandboxDisabled(tc.p); (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
