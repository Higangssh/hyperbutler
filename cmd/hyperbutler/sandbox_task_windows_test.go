//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/schema"
	"github.com/Higangssh/hyperbutler/internal/winipc"
)

// sandboxHome is an installation of its own, without a policy, where nothing starts a manager:
// the program that would run is this test.
func sandboxHome(t *testing.T) (dir, pipe string) {
	t.Helper()
	home, _ := testHome(t)
	oldPolicy, oldStart := machinePolicy, startSandboxManager
	t.Cleanup(func() { machinePolicy, startSandboxManager = oldPolicy, oldStart })
	machinePolicy = func() *policy.Policy { return &policy.Policy{} }
	startSandboxManager = func(*install) error { return errors.New("this would start a manager") }
	return filepath.Join(home, "sandbox"), manager.PipeName(engine.Layout{Home: home}.Tag())
}

// fakeSandbox is a manager that answers with reply; nil hangs up.
type fakeSandbox struct {
	l     net.Listener
	ended chan struct{}

	mu  sync.Mutex
	got []manager.Request
}

func serveSandbox(t *testing.T, pipe string, reply func(manager.Request) *manager.Reply) *fakeSandbox {
	t.Helper()
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := tu.User.Sid.String()
	l, err := winipc.ListenPipe(pipe, &winipc.PipeConfig{SecurityDescriptor: "O:" + sid + "D:P(A;;GA;;;" + sid + ")"})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSandbox{l: l, ended: make(chan struct{})}
	go func() {
		defer close(f.ended)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			f.serve(c, reply)
		}
	}()
	t.Cleanup(f.stop)
	return f
}

func (f *fakeSandbox) serve(c net.Conn, reply func(manager.Request) *manager.Reply) {
	defer func() { _ = c.Close() }()
	d := json.NewDecoder(c)
	for {
		var req manager.Request
		if d.Decode(&req) != nil {
			return
		}
		r := &manager.Reply{Protocol: manager.Protocol}
		if req.Op != manager.OpPing {
			f.mu.Lock()
			f.got = append(f.got, req)
			f.mu.Unlock()
			r = reply(req)
		}
		if r == nil || json.NewEncoder(c).Encode(r) != nil {
			return
		}
	}
}

func (f *fakeSandbox) stop() { _ = f.l.Close(); <-f.ended }

func (f *fakeSandbox) requests() []manager.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

var taskBegan = time.Date(2026, 12, 22, 5, 32, 10, 0, time.UTC)

// rec is a task of the session s.
func rec(s string, n int, state task.State) *task.Record {
	r := &task.Record{
		Session: s, Task: n, State: state, Command: []string{"codex", "exec", "fix it"}, EnvNames: []string{},
		Started: taskBegan, LimitSeconds: 14400,
	}
	if state == task.Interrupted {
		r.Reason = task.VMEnded
	}
	if state != task.Running {
		r.Ended, r.RanSeconds = taskBegan.Add(842*time.Second), 842
	}
	return r
}

func exited(s string, n int, code int32) *task.Record {
	r := rec(s, n, task.Exited)
	r.ExitCode = &code
	return r
}

// FuzzParseTaskRef: what is accepted is a session's name, alone or with a number exactly as
// taskRef prints it, so that no two spellings mean one task.
func FuzzParseTaskRef(f *testing.F) {
	for _, s := range []string{"fix", "fix/1", "fix/0", "fix/01", "fix/+1", "/1", "fix/1/2", "fix/99999999999999999999", "../fix/1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		name, n, err := parseTaskRef(s)
		if err != nil {
			return
		}
		if err := manager.CheckName(name); err != nil {
			t.Fatalf("%q -> %q: %v", s, name, err)
		}
		if back := taskRef(&task.Record{Session: name, Task: n}); n < 0 || s != back && (n != 0 || s != name) {
			t.Fatalf("%q -> %q, %d", s, name, n)
		}
	})
}

func TestParseTaskRef(t *testing.T) {
	for ref, want := range map[string]struct {
		name string
		n    int
	}{"fix": {"fix", 0}, "fix/1": {"fix", 1}, "sbx-0a1b2c/12": {"sbx-0a1b2c", 12}} {
		if name, n, err := parseTaskRef(ref); err != nil || name != want.name || n != want.n {
			t.Errorf("%s: %q %d %v", ref, name, n, err)
		}
	}
	for _, bad := range []string{"", "/", "/1", "fix/", "fix/0", "fix/-1", "fix/+1", "fix/01", "fix/1/2", "fix/x", "Fix", "fix 1", "fix/99999999999999999999"} {
		if name, n, err := parseTaskRef(bad); err == nil {
			t.Errorf("%q: took %q %d", bad, name, n)
		}
	}
}

// TestTaskUsage: a wrong command line is code 2, prints nothing on standard output and asks no
// manager.
func TestTaskUsage(t *testing.T) {
	sandboxHome(t)
	dir := t.TempDir()
	for _, args := range [][]string{
		{"run", "--detach", dir},
		{"run", "-d", "--time-limit", "59s", dir, "true"},
		{"run", "--json", dir, "true"},
		{"run", "--time-limit", "1h", dir, "true"},
		{"run", "--allow-sleep", dir},
		{"run", "--accept-job-bound", dir},
		{"task"},
		{"task", "attach"},
		{"task", "start"},
		{"task", "start", "fix"},
		{"task", "start", "fix", "--"},
		{"task", "start", "--bogus", "fix", "true"},
		{"task", "start", "--time-limit", "30", "fix", "true"},
		{"task", "start", "--time-limit", "168h1s", "fix", "true"},
		{"task", "start", "--time-limit=-1h", "fix", "true"},
		{"task", "start", "--env", "HYPERBUTLER_NOT_SET", "fix", "true"},
		{"task", "ls", "a", "b"},
		{"task", "ls", ""},
		{"task", "ls", "fix/1"},
		{"task", "logs"},
		{"task", "logs", "a", "b"},
		{"task", "logs", "--tail", "x", "fix"},
		{"task", "logs", "--tail", "-2", "fix"},
		{"task", "logs", "--json", "fix"},
		{"task", "logs", "fix/0"},
		{"task", "wait"},
		{"task", "wait", "fix", ""},
		{"task", "wait", "--timeout", "0", "fix"},
		{"task", "wait", "--timeout=-1s", "fix"},
		{"task", "stop"},
		{"task", "stop", "a", "b"},
		{"task", "stop", "fix/x"},
		{"record"},
		{"record", "a", "b"},
		{"record", "fix/0"},
		{"record", "--bogus", "fix"},
	} {
		if code, out, e := runCLI(t, append([]string{"sandbox"}, args...)...); code != 2 || out != "" || e == "" || strings.Contains(e, "start a manager") {
			t.Errorf("%q: %d, stdout %q, stderr %q", args, code, out, e)
		}
	}
	for _, args := range []string{"task start -h", "task wait --help", "task help", "run -h"} {
		if code, _, _ := runCLI(t, append([]string{"sandbox"}, strings.Fields(args)...)...); code != 0 {
			t.Errorf("%s: %d", args, code)
		}
	}
}

// TestTaskRequests: the flags reach the manager, and what follows the session is the command's.
func TestTaskRequests(t *testing.T) {
	_, pipe := sandboxHome(t)
	dir := t.TempDir()
	t.Setenv("HB_TEST_KEY", "sk-secret")
	f := serveSandbox(t, pipe, func(req manager.Request) *manager.Reply {
		return &manager.Reply{Task: exited("fix", 1, 0), Session: &manager.Info{Name: "fix"}, Facts: &task.Facts{Session: "fix", Task: 1, Mode: "dev"}}
	})
	for args, want := range map[string]manager.Request{
		"task start fix codex exec --json": {Op: manager.OpTaskStart, Name: "fix", Argv: []string{"codex", "exec", "--json"}, LimitSeconds: 14400},
		"task start --time-limit 0 --env HB_TEST_KEY --allow-sleep --accept-job-bound fix -- true": {
			Op: manager.OpTaskStart, Name: "fix", Argv: []string{"true"}, Env: []string{"HB_TEST_KEY=sk-secret"}, AllowSleep: true, AcceptJobBound: true},
		"run -d --time-limit 90m --egress locked --allow api.openai.com --memory 4096 --env HB_TEST_KEY DIR codex -d": {
			Op: manager.OpTaskRun, Dir: dir, Mode: "locked", Allow: []string{"api.openai.com"}, MemoryMB: 4096,
			Argv: []string{"codex", "-d"}, Env: []string{"HB_TEST_KEY=sk-secret"}, LimitSeconds: 5400},
		"run --name fix --detach DIR true": {Op: manager.OpTaskRun, Name: "fix", Kept: true, Dir: dir, Argv: []string{"true"}, LimitSeconds: 14400},
		"task stop fix/3":                  {Op: manager.OpTaskStop, Name: "fix", Task: 3},
		"task stop fix":                    {Op: manager.OpTaskStop, Name: "fix"},
		"record fix/2 --json":              {Op: manager.OpTaskRecord, Name: "fix", Task: 2, WaitMS: 25_000},
		"record fix":                       {Op: manager.OpTaskRecord, Name: "fix", WaitMS: 25_000},
		"task ls":                          {Op: manager.OpTaskList},
		"task ls fix":                      {Op: manager.OpTaskList, Name: "fix"},
	} {
		argv := []string{"sandbox"}
		for _, a := range strings.Fields(args) {
			if a == "DIR" {
				a = dir
			}
			argv = append(argv, a)
		}
		before := len(f.requests())
		code, out, e := runCLI(t, argv...)
		got := f.requests()[before:]
		if code != 0 || len(got) != 1 || !reflect.DeepEqual(got[0], want) {
			t.Errorf("%s: %d %q\n got %+v\nwant %+v", args, code, e, got, want)
		}
		if strings.Contains(out+e, "sk-secret") {
			t.Errorf("%s: shows the variable's value", args)
		}
	}
}

// TestTaskStarted: run and start return the same code however soon the task ends, and 4 only if
// the session did not take the command. Standard output has the reference alone, or the
// document.
func TestTaskStarted(t *testing.T) {
	_, pipe := sandboxHome(t)
	dir := t.TempDir()
	refused := rec("fix", 1, task.NotStarted)
	refused.Detail = "exec: \"nope\": not found"
	var first, later *manager.Reply
	f := serveSandbox(t, pipe, func(req manager.Request) *manager.Reply {
		r := *first
		if req.Op == manager.OpTaskGet {
			return later
		}
		if req.Op == manager.OpTaskRun {
			r.Session = &manager.Info{Name: "fix", Dir: dir, Running: true, Kept: true, Mode: "dev", MemoryMB: 2048, Created: taskBegan, Task: r.Task}
			r.Files, r.Bytes, r.Skipped = 3, 4096, []manager.Skipped{{Path: ".env", Reason: "named like a secret"}}
		}
		return &r
	})
	running := &manager.Reply{Task: rec("fix", 1, task.Running)}
	for name, tc := range map[string]struct {
		first, later *manager.Reply
		code         int
		state, says  string
	}{
		"runs":                  {running, running, 0, "running", "for at most 4h"},
		"ends within a second":  {running, &manager.Reply{Task: exited("fix", 1, 127)}, 0, "exited", "ended already: exited 127"},
		"ended before":          {&manager.Reply{Task: exited("fix", 1, 127)}, nil, 0, "exited", "ended already: exited 127"},
		"the manager is gone":   {running, nil, 0, "running", "runs in the background"},
		"not taken":             {&manager.Reply{Task: refused}, nil, 4, "not-started", "was not started: exec"},
		"nobody knows":          {&manager.Reply{Task: running.Task, Error: "fix/1 may run"}, nil, 1, "", "fix/1 may run"},
		"refused, no task made": {&manager.Reply{Error: "run this in an ordinary terminal, or --accept-job-bound"}, nil, 1, "", "--accept-job-bound"},
	} {
		first, later = tc.first, tc.later
		for _, cmd := range [][]string{{"run", "--detach", dir, "codex"}, {"task", "start", "fix", "codex"}} {
			t.Run(name+"/"+cmd[0], func(t *testing.T) {
				before := len(f.requests())
				code, out, e := runCLI(t, append([]string{"sandbox"}, cmd...)...)
				want := "fix/1\n"
				if tc.code == 1 {
					want = ""
				}
				if code != tc.code || out != want || !strings.Contains(e, tc.says) {
					t.Fatalf("%d, stdout %q, stderr %q", code, out, e)
				}
				got := f.requests()[before:]
				if asked := len(got) > 1; asked != (tc.first == running) || asked && (got[1].WaitMS != 1000 || got[1].Task != 1) {
					t.Fatalf("%+v", got)
				}
				if left := strings.Contains(e, "left out: .env"); left != (cmd[0] == "run" && tc.code != 1) {
					t.Fatalf("stderr %q", e)
				}

				i := slices.Index(cmd, "--detach") + 1
				if i == 0 {
					i = 2
				}
				code, out, _ = runCLI(t, append([]string{"sandbox"}, slices.Insert(slices.Clone(cmd), i, "--json")...)...)
				if code != tc.code {
					t.Fatalf("--json: %d", code)
				}
				if tc.code == 1 {
					if out != "" {
						t.Fatalf("--json: %q", out)
					}
					return
				}
				var doc schema.SandboxRun
				d := json.NewDecoder(strings.NewReader(out))
				d.DisallowUnknownFields()
				if err := d.Decode(&doc); err != nil || doc.Schema != 1 || doc.Task.State != tc.state || doc.Task.Session != "fix" || doc.Task.Task != 1 {
					t.Fatalf("%v: %s", err, out)
				}
				if cmd[0] == "run" && (doc.Session.Name != "fix" || !doc.Session.Kept || doc.Files != 3 || len(doc.Skipped) != 1 || doc.Skipped[0].Path != ".env") {
					t.Fatalf("%s", out)
				}
				if doc.Session.Task != nil { // the one document that has it next to the session
					t.Fatalf("the task is there twice: %s", out)
				}
			})
		}
	}
}

// TestTaskWaitCodes: 0, 3 and 4 for one task and for several, in the order asked.
func TestTaskWaitCodes(t *testing.T) {
	_, pipe := sandboxHome(t)
	tasks := map[string]*task.Record{
		"ok/1": exited("ok", 1, 0), "ok/2": exited("ok", 2, 0), "bad/1": exited("bad", 1, 3), "lost/1": exited("lost", 1, -1),
		"stopped/1": rec("stopped", 1, task.Stopped), "late/1": rec("late", 1, task.TimeLimit), "cut/1": rec("cut", 1, task.Interrupted),
		"no/1": rec("no", 1, task.NotStarted), "runs/1": rec("runs", 1, task.Running),
	}
	newest := map[string]int{"ok": 2}
	serveSandbox(t, pipe, func(req manager.Request) *manager.Reply {
		n := max(req.Task, newest[req.Name], 1)
		if req.Task > 0 {
			n = req.Task
		}
		r := tasks[fmt.Sprintf("%s/%d", req.Name, n)]
		if r == nil {
			return &manager.Reply{Error: "no such session: " + req.Name}
		}
		if r.State == task.Running {
			time.Sleep(time.Duration(req.WaitMS) * time.Millisecond)
		}
		return &manager.Reply{Task: r}
	})
	for _, tc := range []struct {
		refs string
		code int
		out  string
	}{
		{"ok", 0, "ok/2: exited 0\n"},
		{"ok/1", 0, "ok/1: exited 0\n"},
		{"bad", 4, "bad/1: exited 3\n"},
		{"lost", 4, "lost/1: exited, code unknown\n"},
		{"stopped", 4, "stopped/1: stopped\n"},
		{"late", 4, "late/1: time-limit\n"},
		{"cut", 4, "cut/1: interrupted (vm-ended)\n"},
		{"no", 4, "no/1: not-started\n"},
		{"runs", 3, "runs/1: running\n"},
		{"ok ok/1", 0, "ok/2: exited 0\nok/1: exited 0\n"},
		{"ok/1 bad ok", 4, "ok/1: exited 0\nbad/1: exited 3\nok/2: exited 0\n"},
		{"bad runs ok", 3, "bad/1: exited 3\nruns/1: running\nok/2: exited 0\n"},
		{"runs bad", 3, "runs/1: running\nbad/1: exited 3\n"},
		{"runs gone", 1, ""},
		{"ok/7", 1, ""},
	} {
		args := append([]string{"sandbox", "task", "wait", "--timeout", "30ms"}, strings.Fields(tc.refs)...)
		code, out, e := runCLI(t, args...)
		if code != tc.code || out != tc.out || (e != "") != (code == 1) {
			t.Errorf("%s: %d, stdout %q, stderr %q", tc.refs, code, out, e)
		}
		code, out, _ = runCLI(t, append(args, "--json")...)
		if tc.code == 1 {
			if code != 1 || out != "" {
				t.Errorf("%s --json: %d %q", tc.refs, code, out)
			}
			continue
		}
		var doc schema.SandboxWait
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		if code != tc.code || doc.Schema != 1 || doc.TimedOut != (tc.code == 3) || len(doc.Tasks) != len(strings.Fields(tc.refs)) {
			t.Errorf("%s --json: %d %s", tc.refs, code, out)
		}
		for i, r := range doc.Tasks {
			if !strings.HasPrefix(strings.Fields(tc.refs)[i], r.Session) {
				t.Errorf("%s: task %d is %s", tc.refs, i, r.Session)
			}
		}
	}
}

// TestTaskWaitIsForTheTaskItSaw: NAME is the newest task when wait starts, and a task that runs
// for longer than one request waits is asked for again. Without a timeout there is no code 3.
func TestTaskWaitIsForTheTaskItSaw(t *testing.T) {
	_, pipe := sandboxHome(t)
	asked := 0
	f := serveSandbox(t, pipe, func(req manager.Request) *manager.Reply {
		if asked++; asked < 5 {
			return &manager.Reply{Task: rec("fix", 1, task.Running)}
		}
		if req.Task != 1 {
			return &manager.Reply{Task: rec("fix", 2, task.Running)}
		}
		return &manager.Reply{Task: exited("fix", 1, 0)}
	})
	if code, out, e := runCLI(t, "sandbox", "task", "wait", "fix"); code != 0 || out != "fix/1: exited 0\n" || e != "" {
		t.Fatalf("%d %q %q", code, out, e)
	}
	for i, req := range f.requests()[1:] {
		if req.Task != 1 || req.WaitMS != taskPoll.Milliseconds() {
			t.Fatalf("request %d: %+v", i+2, req)
		}
	}
}

// TestTaskWaitWhenTheManagerEnds: one that was told to end saved the task's end, and wait reads
// that instead of starting a manager in the middle of an upgrade. One that was killed did not,
// and the next one tells.
func TestTaskWaitWhenTheManagerEnds(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(fmt.Sprint("killed ", killed), func(t *testing.T) {
			dir, pipe := sandboxHome(t)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			end := rec("fix", 1, task.Interrupted)
			end.Reason = task.ManagerEnded
			var f *fakeSandbox
			asked := 0
			f = serveSandbox(t, pipe, func(manager.Request) *manager.Reply {
				if asked++; asked == 1 {
					return &manager.Reply{Task: rec("fix", 1, task.Running)}
				}
				r := end
				if killed {
					r = rec("fix", 1, task.Running)
				}
				if err := task.NewStore(dir).Save(r); err != nil {
					t.Error(err)
				}
				_ = f.l.Close()
				return nil
			})
			started := 0
			startSandboxManager = func(*install) error {
				started++
				serveSandbox(t, pipe, func(manager.Request) *manager.Reply { return &manager.Reply{Task: end} })
				return nil
			}
			code, out, e := runCLI(t, "sandbox", "task", "wait", "fix")
			if code != 4 || out != "fix/1: interrupted (manager-ended)\n" || (started == 1) != killed {
				t.Fatalf("%d %q %q, started %d", code, out, e, started)
			}
		})
	}
}

func TestTaskStop(t *testing.T) {
	_, pipe := sandboxHome(t)
	var reply manager.Reply
	serveSandbox(t, pipe, func(manager.Request) *manager.Reply { return &reply })
	for name, tc := range map[string]struct {
		reply manager.Reply
		code  int
		out   string
	}{
		"stopped":     {manager.Reply{Task: rec("fix", 1, task.Stopped)}, 0, "fix/1: stopped\n"},
		"had ended":   {manager.Reply{Task: exited("fix", 1, 3)}, 0, "fix/1: exited 3\n"},
		"may run":     {manager.Reply{Task: rec("fix", 1, task.Running), Error: "fix/1 may still run"}, 1, ""},
		"has no task": {manager.Reply{Error: "fix has no task"}, 1, ""},
	} {
		reply = tc.reply
		if code, out, e := runCLI(t, "sandbox", "task", "stop", "fix"); code != tc.code || out != tc.out || !strings.Contains(e, tc.reply.Error) {
			t.Errorf("%s: %d %q %q", name, code, out, e)
		}
		code, out, _ := runCLI(t, "sandbox", "task", "stop", "fix", "--json")
		if tc.code == 1 {
			if code != 1 || out != "" {
				t.Errorf("%s: %d %q", name, code, out)
			}
			continue
		}
		var doc schema.SandboxTask
		if err := json.Unmarshal([]byte(out), &doc); err != nil || code != 0 || doc.Task.State != string(tc.reply.Task.State) {
			t.Errorf("%s: %d %v %s", name, code, err, out)
		}
	}
}

func TestTaskList(t *testing.T) {
	_, pipe := sandboxHome(t)
	var reply manager.Reply
	serveSandbox(t, pipe, func(manager.Request) *manager.Reply { return &reply })
	if code, out, _ := runCLI(t, "sandbox", "task", "ls"); code != 0 || out != "no tasks\n" {
		t.Fatalf("%d %q", code, out)
	}
	if code, out, _ := runCLI(t, "sandbox", "task", "ls", "--json"); code != 0 || strings.Join(strings.Fields(out), "") != `{"schema":1,"tasks":[]}` {
		t.Fatalf("%d %q", code, out)
	}
	long := rec("fix", 2, task.Running)
	long.Command = []string{"sh", "-c", strings.Repeat("a b\n", 100)}
	long.LimitSeconds, long.Detail = 0, "the time limit passed"
	reply.Tasks = []*task.Record{exited("fix", 1, 1), long}
	code, out, _ := runCLI(t, "sandbox", "task", "ls")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 0 || len(lines) != 4 || !strings.HasPrefix(lines[0], "TASK ") || lines[3] != "fix/2: the time limit passed" {
		t.Fatalf("%d\n%s", code, out)
	}
	if got := strings.Fields(lines[1]); !slices.Equal(got[:3], []string{"fix/1", "exited", "1"}) || !slices.Equal(got[5:], []string{"14m2s", "4h", "codex", "exec", "fix", "it"}) {
		t.Fatalf("%q", got)
	}
	if !strings.Contains(lines[2], " none ") || !strings.HasSuffix(lines[2], "...") || len(lines[2]) > 130 {
		t.Fatalf("%q", lines[2])
	}
	var doc schema.SandboxTasks
	if _, out, _ := runCLI(t, "sandbox", "task", "ls", "fix", "--json"); json.Unmarshal([]byte(out), &doc) != nil || len(doc.Tasks) != 2 || !slices.Equal(doc.Tasks[1].Command, long.Command) {
		t.Fatalf("%s", out)
	}

	// sandbox ls has each session's newest task.
	reply = manager.Reply{Sessions: []manager.Info{{Name: "fix", Running: true, Mode: "dev", Dir: `C:\src`, Task: reply.Tasks[0]}, {Name: "work", Mode: "dev", Dir: `C:\src`}}}
	code, out, _ = runCLI(t, "sandbox", "ls")
	if lines := strings.Split(out, "\n"); code != 0 || !strings.Contains(lines[0], "NEWEST TASK") || !strings.Contains(lines[1], " fix/1 exited 1 ") || !strings.Contains(lines[2], " - ") {
		t.Fatalf("%d\n%s", code, out)
	}
}

// chunks serves output as the manager does: what is kept starts at start, and pieces have at
// most size bytes. Of a task that runs, only avail bytes are there until somebody waits.
type chunks struct {
	data        string
	start, size int
	avail       int
	asked       []time.Duration
}

func (c *chunks) read(off int64, wait time.Duration) (*manager.OutputChunk, error) {
	c.asked = append(c.asked, wait)
	if int(off) >= c.avail && wait > 0 {
		c.avail = len(c.data)
	}
	at := max(int(off), c.start)
	end := max(at, min(at+c.size, c.avail))
	return &manager.OutputChunk{Start: int64(c.start), End: int64(c.avail), At: int64(at), Data: []byte(c.data[at:end]), Done: c.avail == len(c.data)}, nil
}

func TestTaskLogOutput(t *testing.T) {
	const esc = "\x1b[31mred\x1b[0m\r\n10%\r20%\rdone\n\u202eevil\x07\n\u00e9nd"
	const clean = "red\n10%\n20%\ndone\n\ufffdevil\ufffd\n\u00e9nd"
	for name, tc := range map[string]struct {
		c         chunks
		tail      int
		raw       bool
		toEnd     bool
		out, note string
	}{
		"clean":                    {c: chunks{data: esc, avail: len(esc)}, tail: -1, toEnd: true, out: clean},
		"raw":                      {c: chunks{data: esc, avail: len(esc)}, tail: -1, raw: true, toEnd: true, out: esc},
		"nothing":                  {tail: -1, toEnd: true},
		"tail":                     {c: chunks{data: esc, avail: len(esc)}, tail: 2, toEnd: true, out: "\ufffdevil\ufffd\n\u00e9nd"},
		"tail of more":             {c: chunks{data: esc, avail: len(esc)}, tail: 100, toEnd: true, out: clean},
		"tail 0":                   {c: chunks{data: esc, avail: len(esc)}, tail: 0, toEnd: true},
		"raw tail":                 {c: chunks{data: esc, avail: len(esc)}, tail: 1, raw: true, toEnd: true, out: "\u00e9nd"},
		"follow":                   {c: chunks{data: "a\nb\nc\nd\n", avail: 4}, tail: -1, toEnd: true, out: "a\nb\nc\nd\n"},
		"follow the tail":          {c: chunks{data: "a\nb\nc\nd\n", avail: 4}, tail: 1, toEnd: true, out: "b\nc\nd\n"},
		"follow from now":          {c: chunks{data: "a\nb\nc\nd\n", avail: 4}, tail: 0, toEnd: true, out: "c\nd\n"},
		"what is there":            {c: chunks{data: "a\nb\nc\nd\n", avail: 4}, tail: -1, out: "a\nb\n"},
		"the tail of what's there": {c: chunks{data: "a\nb\nc\nd\n", avail: 4}, tail: 1, out: "b\n"},
		"nothing yet":              {c: chunks{data: "a\n"}, tail: -1},
		"the start is not kept":    {c: chunks{data: "aaaa\nb\n", start: 3, avail: 7}, tail: -1, toEnd: true, out: "a\nb\n", note: "(3 bytes of output are not kept here)\n"},
		"a tail says no such":      {c: chunks{data: "aaaa\nb\n", start: 3, avail: 7}, tail: 1, toEnd: true, out: "b\n"},
		"cut in a sequence":        {c: chunks{data: "a\x1b[3", avail: 4}, tail: -1, toEnd: true, out: "a\ufffd"},
		"cut, but it goes on":      {c: chunks{data: "a\x1b[31mb", avail: 4}, tail: -1, out: "a"},
	} {
		for _, size := range []int{1, 3, 1000} {
			c := tc.c
			c.size = size
			var out, note bytes.Buffer
			l := &logPrinter{out: &out, note: &note, raw: tc.raw, tail: tc.tail, tailing: tc.tail >= 0}
			if err := l.print(c.read, tc.toEnd); err != nil || out.String() != tc.out || note.String() != tc.note {
				t.Errorf("%s, %d bytes at once: %v\n got %q %q\nwant %q %q", name, size, err, out.String(), note.String(), tc.out, tc.note)
			}
			if c.asked[0] != 0 {
				t.Errorf("%s: the first request waits", name)
			}
		}
	}
	l := &logPrinter{out: &failingWriter{after: 2}, note: io.Discard, tail: -1}
	if err := l.print((&chunks{data: "abc", avail: 3, size: 1}).read, true); err == nil {
		t.Error("no error although the output ended")
	}
}

// TestTaskLogs: the command itself, with a manager that ends in the middle: it starts no other.
func TestTaskLogs(t *testing.T) {
	_, pipe := sandboxHome(t)
	state := rec("fix", 2, task.Running)
	c := &chunks{data: "one\ntwo\n", avail: 4, size: 100}
	var f *fakeSandbox
	end := false
	f = serveSandbox(t, pipe, func(req manager.Request) *manager.Reply {
		if req.Op == manager.OpTaskGet {
			return &manager.Reply{Task: state}
		}
		if end && req.WaitMS > 0 {
			_ = f.l.Close()
			return nil
		}
		o, _ := c.read(req.Offset, time.Duration(req.WaitMS)*time.Millisecond)
		return &manager.Reply{Output: o}
	})
	if code, out, e := runCLI(t, "sandbox", "task", "logs", "fix"); code != 0 || out != "one\n" || e != "" {
		t.Fatalf("%d %q %q", code, out, e)
	}
	if got := f.requests(); len(got) != 2 || got[1].Task != 2 || got[1].WaitMS != 0 {
		t.Fatalf("%+v", got)
	}
	if code, out, e := runCLI(t, "sandbox", "task", "logs", "fix/2", "--follow", "--tail", "0"); code != 0 || out != "two\n" || e != "" {
		t.Fatalf("%d %q %q", code, out, e)
	}
	state.OutputGap = true
	if code, out, e := runCLI(t, "sandbox", "task", "logs", "fix"); code != 0 || out != "one\ntwo\n" || !strings.Contains(e, "missing or repeated") {
		t.Fatalf("%d %q %q", code, out, e)
	}
	// The end of a task can show before its last output is on the disk.
	state, c.avail = exited("fix", 2, 0), 4
	if code, out, e := runCLI(t, "sandbox", "task", "logs", "fix"); code != 0 || out != "one\ntwo\n" || e != "" {
		t.Fatalf("%d %q %q", code, out, e)
	}
	state, c.avail, end = rec("fix", 2, task.Running), 4, true
	if code, out, e := runCLI(t, "sandbox", "task", "logs", "--follow", "fix"); code != 1 || out != "one\n" || !strings.Contains(e, "the sandbox manager ended") {
		t.Fatalf("%d %q %q", code, out, e)
	}
}

// TestTaskCommandsWithTheRealManager: a manager that finds the files of one that was killed.
func TestTaskCommandsWithTheRealManager(t *testing.T) {
	dir, pipe := sandboxHome(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j, err := json.Marshal(manager.Record{Name: "fix", Slot: 1, Dir: `C:\src\myapp`, Kept: true, Mode: "dev", CPUs: 2, MemoryMB: 2048, Created: taskBegan})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fix.json"), j, 0o600); err != nil {
		t.Fatal(err)
	}
	store := task.NewStore(dir)
	for _, r := range []*task.Record{exited("fix", 1, 0), rec("fix", 2, task.Running)} {
		if err := store.Save(r); err != nil {
			t.Fatal(err)
		}
		o, err := store.CreateOutput("fix", r.Task)
		if err != nil {
			t.Fatal(err)
		}
		o.Append([]byte(strings.Repeat(fmt.Sprintf("\x1b[1mtask %d\x1b[0m\r\n", r.Task), 50_000)))
		if err := o.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	ready, ended := make(chan struct{}), make(chan error, 1)
	go func() {
		ended <- manager.Run(context.Background(), pipe, idleHost{}, dir, slog.New(slog.DiscardHandler), func(*manager.Manager) { close(ready) })
	}()
	<-ready
	for _, tc := range []struct {
		args string
		code int
		out  string
	}{
		{"task wait fix/1", 0, "fix/1: exited 0\n"},
		{"task wait fix", 4, "fix/2: interrupted (manager-ended)\n"},
		{"task wait fix/1 fix/2", 4, "fix/1: exited 0\nfix/2: interrupted (manager-ended)\n"},
		{"task wait fix/3", 1, ""},
		{"task wait other", 1, ""},
		{"task stop fix", 0, "fix/2: interrupted (manager-ended)\n"},
		{"task logs fix", 0, strings.Repeat("task 2\n", 50_000)},
		{"task logs --raw --tail 1 fix/1", 0, "\x1b[1mtask 1\x1b[0m\r\n"},
		{"task start fix true", 1, ""}, // it is stopped
	} {
		if code, out, e := runCLI(t, append([]string{"sandbox"}, strings.Fields(tc.args)...)...); code != tc.code || out != tc.out || (e != "") != (code == 1) {
			t.Errorf("%s: %d %.200q %q", tc.args, code, out, e)
		}
	}
	if code, out, _ := runCLI(t, "sandbox", "ls"); code != 0 || !strings.Contains(out, "fix/2 interrupted (manager-ended)") {
		t.Errorf("%d %s", code, out)
	}
	if code, _, e := runCLI(t, "sandbox", "quit"); code != 0 {
		t.Fatal(e)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

// idleHost is for a manager whose sessions never run.
type idleHost struct{ manager.Host }

func (idleHost) Disabled() error { return nil }
func (idleHost) JobBound() bool  { return false }
