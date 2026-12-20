//go:build windows

package main

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/vhdxtest"
	"github.com/Higangssh/hyperbutler/internal/vm"
)

// REQ-DISK-011. The disk of a running VM has a pending log, and so has one a power loss left. The
// doctor must not call either broken, nor say to delete it.
func TestDataDirCheckPendingLog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := engine.MkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(dir, "data.vhdx")
	if err := vm.CreateSparseVHDX(disk, engine.MinDiskSize); err != nil {
		t.Fatal(err)
	}
	if c, ok := dataDirCheck(dir, false); !ok || c.Status != doctorOK {
		t.Skipf("the service's check refuses a new disk here: %+v", c) // an elevated run: owned by Administrators
	}
	if err := vhdxtest.LeaveLog(disk, false); err != nil {
		t.Fatal(err)
	}
	if c, _ := dataDirCheck(dir, true); c.Status != doctorOK {
		t.Errorf("running: %+v", c)
	}
	c, _ := dataDirCheck(dir, false)
	if c.Status != doctorInfo || strings.Contains(c.Summary+c.Fix, "delete") {
		t.Errorf("after a power loss: %+v", c)
	}

	// --fix has nothing to fix, and after it fixed the folder's access the log is no failure.
	in := &install{l: engine.Layout{Home: dir, Data: dir}}
	var out bytes.Buffer
	fixDataDir(in, &out)
	if s := out.String(); !strings.Contains(s, "hyperbutler start") || strings.Contains(s, "delete") {
		t.Errorf("--fix: %s", s)
	}
	if o, err := exec.Command("icacls", dir, "/grant", "*S-1-5-32-545:(OI)(CI)M").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v: %s", err, o)
	}
	if c, _ := dataDirCheck(dir, false); c.Status != doctorFail {
		t.Errorf("a folder others may write to, with a pending log: %+v", c)
	}
	out.Reset()
	fixDataDir(in, &out)
	if s := out.String(); !strings.Contains(s, "doctor --fix: limited") {
		t.Errorf("--fix of the folder: %s", s)
	}
	if c, _ := dataDirCheck(dir, false); c.Status != doctorInfo {
		t.Errorf("after --fix: %+v", c)
	}
}
