package task

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// job is a request's program on a terminal of its own, as sbxd starts it.
type job struct {
	cmd  *exec.Cmd
	key  string
	out  bytes.Buffer // read it after wait
	read chan struct{}
	ptmx *os.File
}

func start(t *testing.T, command ...string) *job {
	t.Helper()
	req, key, err := Request(1, command, nil)
	if err != nil {
		t.Fatal(err)
	}
	j := &job{key: key, read: make(chan struct{})}
	mfd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	j.ptmx = os.NewFile(uintptr(mfd), "ptmx")
	if err := unix.IoctlSetPointerInt(mfd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	sfd, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(mfd), unix.TIOCGPTPEER, uintptr(unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC))
	if errno != 0 {
		t.Fatal(errno)
	}
	pts := os.NewFile(sfd, "pts")
	defer func() { _ = pts.Close() }()
	j.cmd = exec.Command(req.Argv[0], req.Argv[1:]...)
	j.cmd.Dir = t.TempDir()
	j.cmd.Env = append(os.Environ(), req.Env...)
	j.cmd.Stdin, j.cmd.Stdout, j.cmd.Stderr = pts, pts, pts
	j.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := j.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(j.read)
		b := make([]byte, 4096)
		for {
			n, err := j.ptmx.Read(b)
			j.out.Write(b[:n])
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		for _, pid := range holders(j.key) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		_ = j.cmd.Process.Kill()
		_ = j.ptmx.Close()
		<-j.read
	})
	return j
}

// wait returns the program's exit code and what it printed.
func (j *job) wait(t *testing.T) (int, string) {
	t.Helper()
	timer := time.AfterFunc(20*time.Second, func() { _ = j.cmd.Process.Kill() })
	defer timer.Stop()
	err := j.cmd.Wait()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	// As sbxd does: a process left behind can hold the terminal open.
	select {
	case <-j.read:
	case <-time.After(time.Second):
	}
	_ = j.ptmx.Close()
	<-j.read
	return j.cmd.ProcessState.ExitCode(), j.out.String()
}

// holders returns the live processes that have key in their environment.
func holders(key string) (pids []int) {
	envs, _ := filepath.Glob("/proc/[0-9]*/environ")
	for _, e := range envs {
		if b, err := os.ReadFile(e); err == nil && bytes.Contains(b, []byte(key)) {
			pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(e)))
			pids = append(pids, pid)
		}
	}
	return pids
}

func alive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
	return f[0] != "Z" && f[0] != "X"
}

// need skips the test on a computer without the program. CI must have it: these tests are all
// that shows that the scripts work.
func need(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("no %s on the CI runner", name)
		}
		t.Skipf("no %s here", name)
	}
}

func needSetsid(t *testing.T) {
	t.Helper()
	need(t, "setsid") // util-linux, which the sandbox image has
}

func TestWrapper(t *testing.T) {
	needSetsid(t)
	for _, tc := range []struct {
		name    string
		command []string
		code    int
		out     string // after Took
	}{
		{"done", []string{"true"}, 0, ""},
		{"failed", []string{"sh", "-c", "exit 7"}, 7, ""},
		{"code 255", []string{"sh", "-c", "exit 255"}, 255, ""},
		{"TERM", []string{"sh", "-c", "kill -TERM $$"}, 128 + 15, ""},
		{"KILL", []string{"sh", "-c", "kill -KILL $$"}, 128 + 9, ""},
		{"arguments as they are", []string{"printf", "%s|", "a b", "", "$x", "-w", "*"}, 0, "a b||$x|-w|*|"},
		{"newlines as they are", []string{"printf", `1\n2\r\n`}, 0, "1\n2\r\n"},
		{"standard output is a terminal", []string{"sh", "-c", "test -t 1 && test -t 2 && stty size <&1"}, 0, ""},
		{"standard input is empty", []string{"cat"}, 0, ""},
		{"no pager, no color", []string{"sh", "-c", "echo $TERM $NO_COLOR $PAGER $GIT_PAGER $GIT_TERMINAL_PROMPT"}, 0, "dumb 1 cat cat 0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out := start(t, tc.command...).wait(t)
			if code != tc.code {
				t.Fatalf("code %d, want %d (printed %q)", code, tc.code, out)
			}
			if !strings.HasPrefix(out, string(Took)) || tc.out != "" && out[1:] != tc.out {
				t.Fatalf("printed %q, want %q", out, string(Took)+tc.out)
			}
		})
	}
	t.Run("no such command", func(t *testing.T) {
		if code, out := start(t, "/no/such/command").wait(t); code != 127 || !strings.HasPrefix(out, string(Took)) {
			t.Fatalf("code %d, printed %q", code, out)
		}
	})
}

// TestWrapperNoTerminalToAsk: ssh and the like ask on /dev/tty. That must fail at once.
func TestWrapperNoTerminalToAsk(t *testing.T) {
	needSetsid(t)
	t0 := time.Now()
	code, out := start(t, "sh", "-c", "cat </dev/tty").wait(t)
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("took %v", d)
	}
	if code == 0 {
		t.Fatalf("/dev/tty could be read (printed %q)", out)
	}
}

// TestWrapperBackground: what a task leaves behind does not keep it from ending.
func TestWrapperBackground(t *testing.T) {
	needSetsid(t)
	t0 := time.Now()
	if code, out := start(t, "sh", "-c", "sleep 60 & exit 3").wait(t); code != 3 {
		t.Fatalf("code %d, printed %q", code, out)
	}
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

// eachShell runs f with the shells the stop script must work in: /bin/sh is dash in the image.
func eachShell(t *testing.T, f func(t *testing.T, shell []string)) {
	for name, shell := range map[string][]string{"sh": {"/bin/sh"}, "dash": {"dash"}, "busybox": {"busybox", "sh"}} {
		t.Run(name, func(t *testing.T) {
			need(t, shell[0])
			t.Parallel()
			f(t, shell)
		})
	}
}

// stop runs the stop script in shell, in a session of its own as sbxd does, and returns its
// exit code.
func stop(t *testing.T, shell []string, key string) int {
	t.Helper()
	req := StopRequest(1, key)
	argv := append(append([]string(nil), shell...), req.Argv[1:]...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	timer := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode()
}

const deaf = `trap "" TERM; while :; do sleep 1; done`

func TestStopScript(t *testing.T) {
	needSetsid(t)
	eachShell(t, func(t *testing.T, shell []string) {
		for _, tc := range []struct {
			name, script string
			slow         bool // ends by KILL only
		}{
			{"a tree", `sleep 60 & sh -c "sleep 60 & sleep 60" & echo $! >pid; wait`, false},
			{"one that ignores TERM", `echo $$ >pid; ` + deaf, true},
			{"a child with a session of its own", `setsid sh -c 'echo $$ >pid; exec sleep 60' & wait`, false},
			{"an orphan", `setsid sh -c 'echo $$ >pid; exec sleep 60' & exit 0`, false},
			// Only its session gives it away, and nobody else in that session outlives TERM.
			{"a child without the variable", `env -i "PATH=$PATH" sh -c 'echo $$ >pid; ` + deaf + `' & sleep 60`, true},
			{"a name made to confuse", `cp "$(command -v sh)" ") Z 1 1 1 ("; "./) Z 1 1 1 (" -c "sleep 60; :" & echo $! >pid; wait`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				other := exec.Command("sleep", "60") // somebody else's
				other.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				if err := other.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = other.Process.Kill(); _ = other.Wait() }()

				j := start(t, "sh", "-c", tc.script)
				pid := 0
				for range 500 {
					b, _ := os.ReadFile(filepath.Join(j.cmd.Dir, "pid"))
					if pid, _ = strconv.Atoi(strings.TrimSpace(string(b))); pid != 0 {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if pid == 0 {
					t.Fatal("the program did not start")
				}
				time.Sleep(100 * time.Millisecond) // the rest of the tree
				t0 := time.Now()
				if code := stop(t, shell, j.key); code != StopEnded {
					t.Fatalf("the script gave %d", code)
				}
				if d := time.Since(t0); (d > 4*time.Second) != tc.slow || d > 9*time.Second {
					t.Errorf("took %v", d)
				}
				if h := holders(j.key); alive(pid) || len(h) != 0 {
					t.Errorf("process %d or %v still run", pid, h)
				}
				if !alive(other.Process.Pid) {
					t.Error("it ended a process that is not the task's")
				}
				j.wait(t)
				if code := stop(t, shell, j.key); code != StopNone {
					t.Errorf("a second time it gave %d", code)
				}
			})
		}
	})
}

// TestStopScriptSparesItsParent: whatever sits in sbxd's session is not touched. This process
// is the script's parent here.
func TestStopScriptSparesItsParent(t *testing.T) {
	eachShell(t, func(t *testing.T, shell []string) {
		_, key, err := Request(1, []string{"x"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sleep", "60")
		cmd.Env = append(os.Environ(), keyName+"="+key)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		if code := stop(t, shell, key); code != StopNone {
			t.Fatalf("the script gave %d", code)
		}
		if !alive(cmd.Process.Pid) {
			t.Fatal("it ended a process in its parent's session")
		}
	})
}
