//go:build windows

package winjob

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/leaktest"
)

func TestMain(m *testing.M) { leaktest.VerifyTestMain(m) }

func TestBoundFlags(t *testing.T) {
	const kill = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	for flags, want := range map[uint32]bool{
		0:                                     true, // an application that keeps its tools
		kill:                                  true,
		windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK: false, // what Explorer starts
		breakaway:                             false, // the Windows session's own job
		windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK | kill: true,
	} {
		if got := bound(flags); got != want {
			t.Errorf("%#x: bound %v, want %v", flags, got, want)
		}
	}
}

const childEnv = "HYPERBUTLER_TEST_WINJOB"

// TestChild is the process that TestInAJob starts: it says what it sees of its job.
func TestChild(t *testing.T) {
	flags := os.Getenv(childEnv)
	if flags == "" {
		t.Skip("only as a child of TestInAJob")
	}
	if flags != "inherit" {
		j, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		if flags == "breakaway" {
			info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
		}
		if _, err := windows.SetInformationJobObject(j, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			t.Fatal(err)
		}
		if err := windows.AssignProcessToJobObject(j, windows.CurrentProcess()); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("bound=%v leave=%v", Bound(), CanLeave())
	if flags == "keep" {
		_, err := child("inherit", windows.CREATE_BREAKAWAY_FROM_JOB)
		t.Logf("denied=%v", errors.Is(err, windows.ERROR_ACCESS_DENIED))
		out, err := child("inherit", 0)
		t.Logf("%v %s", err, out)
	}
}

func child(flags string, create uint32) (string, error) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestChild$", "-test.v")
	cmd.Env = append(os.Environ(), childEnv+"="+flags)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: create, HideWindow: true}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestInAJob: a job that keeps its processes binds this one and every child, and one that lets
// them go does not.
func TestInAJob(t *testing.T) {
	out, err := child("breakaway", 0)
	if err != nil || !strings.Contains(out, "bound=false leave=true") {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err = child("keep", 0)
	if err != nil || strings.Count(out, "bound=true leave=false") != 2 || !strings.Contains(out, "denied=true") {
		t.Fatalf("%v\n%s", err, out)
	}
}
