//go:build windows

package main

import (
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/diag"
	"github.com/Higangssh/hyperbutler/internal/engine"
)

// TestBackgroundRights: both background processes are started with ordinary rights, or not at all.
func TestBackgroundRights(t *testing.T) {
	home, _ := testHome(t)
	in := &install{l: engine.Layout{Home: home, Data: home}}
	old := lowerRights
	t.Cleanup(func() { lowerRights = old })
	refused := errors.New("cannot lower")
	for name, spawn := range map[string]func() error{
		"engine": func() error {
			_, err := spawnEngine(in, engineImage{}, diag.Config{}, "")
			return err
		},
		"sandbox manager": func() error { return spawnSandboxManager(in) },
	} {
		var asked *exec.Cmd
		lowerRights = func(cmd *exec.Cmd) (func(), error) { asked = cmd; return nil, refused }
		if err := spawn(); !errors.Is(err, refused) {
			t.Fatalf("%s: %v", name, err)
		}
		if asked == nil || asked.Process != nil || asked.SysProcAttr == nil || asked.SysProcAttr.CreationFlags == 0 {
			t.Errorf("%s: asked with %+v", name, asked)
		}
	}
}

// TestElevatedRefused: neither runs with rights that the user's other programs lack, however it
// was started.
func TestElevatedRefused(t *testing.T) {
	home, _ := testHome(t)
	old := elevated
	t.Cleanup(func() { elevated = old })
	elevated = func() bool { return true }
	if code, err := cmdEngine([]string{"--home", home, "--broker", `\\.\pipe\hyperbutler-none`}, io.Discard); code != 1 || err == nil || !strings.Contains(err.Error(), "administrator rights") {
		t.Errorf("engine: %d %v", code, err)
	}
	if err := runSandboxManager(&install{l: engine.Layout{Home: home, Data: home}}, nil); err == nil || !strings.Contains(err.Error(), "administrator rights") {
		t.Errorf("sandbox manager: %v", err)
	}
}

// TestHCSAccess: an administrator's terminal does not count as HCS access, because the engine that
// it starts does not get its rights.
func TestHCSAccess(t *testing.T) {
	for _, c := range []struct{ admin, more, member, want bool }{
		{false, false, false, false},
		{false, false, true, true},
		{true, true, false, false}, // an administrator's terminal
		{true, true, true, true},
		{true, false, false, true}, // UAC is off
	} {
		if got := hcsAccess(c.admin, c.more, c.member); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
