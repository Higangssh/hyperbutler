//go:build windows

package ordinary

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

const childEnv = "HYPERBUTLER_TEST_ORDINARY"

// elevatedEnv says that these tests are meant to run from an administrator's terminal with UAC on,
// where TestLowered has something to take away. It fails anywhere else.
const elevatedEnv = "HYPERBUTLER_TEST_ELEVATED"

func TestClassify(t *testing.T) {
	const def, full, limited = 1, 2, 3
	bad := errors.New("no")
	for _, c := range []struct {
		name     string
		kind     uint32
		kindErr  error
		admin    bool
		adminErr error
		want     bool
	}{
		{"a standard user", def, nil, false, nil, false},
		{"an administrator without UAC, or SYSTEM", def, nil, true, nil, false},
		{"an administrator's ordinary program", limited, nil, false, nil, false},
		{"an administrator's elevated program", full, nil, true, nil, true},
		{"one that Lower started", full, nil, false, nil, false},
		{"membership unknown", full, nil, false, bad, true},
		{"type unknown, an administrator", 0, bad, true, nil, true},
		{"type unknown, not one", 0, bad, false, nil, false},
	} {
		if got := classify(c.kind, c.kindErr, c.admin, c.adminErr); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func member(t *testing.T, sid string) bool {
	t.Helper()
	s, err := windows.StringToSid(sid)
	if err != nil {
		t.Fatal(err)
	}
	in, err := windows.Token(0).IsMember(s)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

const (
	administrators = "S-1-5-32-544"
	hyperVAdmins   = "S-1-5-32-578"
)

// TestChild is the process that TestLowered starts: it says what rights it has.
func TestChild(t *testing.T) {
	if os.Getenv(childEnv) == "" {
		t.Skip("only as a child of TestLowered")
	}
	if member(t, administrators) {
		t.Error("the child is an administrator")
	}
	if Elevated() {
		t.Error("the child has rights that the user's other programs lack")
	}
	level, err := integrity(windows.GetCurrentProcessToken())
	if err != nil || level > mediumIntegrity {
		t.Errorf("integrity %#x (%v), want at most medium", level, err)
	}
	var privs [512]uint64 // aligned, which this call insists on
	var n uint32
	if err := windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenPrivileges, (*byte)(unsafe.Pointer(&privs)), uint32(unsafe.Sizeof(privs)), &n); err != nil {
		t.Fatal(err)
	}
	// Count, then 12 bytes each. An ordinary program has five or six; an administrator, 24.
	if n := uint32(privs[0]); n > 8 { //nolint:gosec // G115: the count is the first 32 bits
		t.Errorf("%d privileges", n)
	}

	// What it makes without saying whose it is, it can open again, and so can the user's other
	// programs: an administrator's token gives such things to Administrators.
	name, _ := windows.UTF16PtrFromString(`Local\hyperbutler-test-ordinary-` + os.Getenv(childEnv))
	ev, err := windows.CreateEvent(nil, 1, 0, name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(ev) }()
	again, err := windows.OpenEvent(windows.EVENT_ALL_ACCESS, false, name)
	if err != nil {
		t.Errorf("open its own event: %v", err)
	} else {
		_ = windows.CloseHandle(again)
	}
	self, err := windows.OpenProcess(windows.PROCESS_ALL_ACCESS, false, windows.GetCurrentProcessId())
	if err != nil {
		t.Errorf("open its own process: %v", err)
	} else {
		_ = windows.CloseHandle(self)
	}
	sd, err := windows.GetSecurityInfo(ev, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := sd.Owner()
	tu, uerr := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || uerr != nil || !owner.Equals(tu.User.Sid) {
		t.Errorf("its event belongs to %v (%v, %v)", owner, err, uerr)
	}
	if member(t, hyperVAdmins) {
		t.Log("in Hyper-V Administrators")
	}
}

// TestLowered: a child has no administrator's rights, whatever this process has, and keeps the
// environment and the membership that lets it start VMs. From an ordinary terminal there is little
// to take away, so it proves that on CI, whose runner is an administrator, and with elevatedEnv.
func TestLowered(t *testing.T) {
	t.Logf("this process is elevated: %v; an administrator: %v", Elevated(), member(t, administrators))
	if os.Getenv(elevatedEnv) != "" && !Elevated() {
		t.Fatalf("%s is set, but this is no administrator's terminal", elevatedEnv)
	}
	t.Setenv(childEnv, "of-the-parent")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestChild$", "-test.v") //nolint:gosec // G204: this test binary
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	done, err := lower(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestChild") {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := member(t, hyperVAdmins); strings.Contains(string(out), "in Hyper-V Administrators") != want {
		t.Errorf("in Hyper-V Administrators: want %v\n%s", want, out)
	}
}

// TestLowerOnlyWhenElevated: a process that has no more than the user's others starts its
// children as ever.
func TestLowerOnlyWhenElevated(t *testing.T) {
	if Elevated() {
		t.Skip("from an administrator's console")
	}
	cmd := exec.Command("nothing")
	done, err := Lower(cmd)
	if err != nil {
		t.Fatal(err)
	}
	done()
	if cmd.SysProcAttr != nil || cmd.Env != nil {
		t.Errorf("changed: %+v %v", cmd.SysProcAttr, cmd.Env)
	}
}
