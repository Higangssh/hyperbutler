package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Higangssh/hyperbutler/internal/schema"
)

var sandboxTools = []string{"sandbox_changes", "sandbox_output", "sandbox_run", "sandbox_task", "sandbox_task_start", "sandbox_task_stop"}

// fakeSandbox answers every request with what its session claims, or with err.
type fakeSandbox struct {
	err     error
	work    []SandboxWork
	calls   []string
	task    schema.Task
	blocked []schema.SandboxBlockedName
	skipped []schema.SandboxSkipped
	out     []byte
	changes []schema.SandboxChange
}

func (f *fakeSandbox) call(s string) { f.calls = append(f.calls, s) }

func (f *fakeSandbox) Run(_ context.Context, w SandboxWork) (schema.SandboxRun, error) {
	f.call("run")
	f.work = append(f.work, w)
	return schema.SandboxRun{Session: schema.SandboxSession{Name: "s-1"}, Files: 3, Bytes: 9, Skipped: f.skipped, Task: f.task}, f.err
}

func (f *fakeSandbox) Start(_ context.Context, session string, w SandboxWork) (schema.Task, error) {
	f.call("start " + session)
	f.work = append(f.work, w)
	return f.task, f.err
}

func (f *fakeSandbox) Sessions(context.Context) ([]schema.SandboxSession, error) {
	f.call("sessions")
	return []schema.SandboxSession{{Name: "s-1", Dir: `C:\p`, Running: true, Task: &f.task}, {Name: "s-2", Dir: `C:\p`}}, f.err
}

func (f *fakeSandbox) Task(_ context.Context, session string, n int, wait time.Duration) (SandboxTaskNow, error) {
	f.call(fmt.Sprintf("task %s/%d %s", session, n, wait))
	return SandboxTaskNow{Task: f.task, Blocked: f.blocked}, f.err
}

func (f *fakeSandbox) Output(_ context.Context, session string, n int) (schema.Task, []byte, bool, error) {
	f.call(fmt.Sprintf("output %s/%d", session, n))
	return f.task, f.out, false, f.err
}

func (f *fakeSandbox) Changes(_ context.Context, session, path string) ([]schema.SandboxChange, error) {
	f.call("changes " + session + " " + path)
	return f.changes, f.err
}

func (f *fakeSandbox) Stop(_ context.Context, session string, n int) (schema.Task, error) {
	f.call(fmt.Sprintf("stop %s/%d", session, n))
	return f.task, f.err
}

func sandboxSession(t *testing.T, f *fakeSandbox) *mcp.ClientSession {
	t.Helper()
	o := testOptions(newFakeEngine(t), &fakeHost{})
	o.AllowWrite = true
	o.Sandbox = &SandboxOptions{Sandbox: f, Folders: []string{`C:\p`}, EnvNames: []string{"TOKEN"}, Network: "none"}
	return session(t, o)
}

// TestSandboxTools: they come with their flag alone, and none of them brings work into the project
// or changes what a session may reach (REQ-SBX-016).
func TestSandboxTools(t *testing.T) {
	f := &fakeSandbox{}
	cs := sandboxSession(t, f)
	if got, want := toolNames(t, cs), sorted(readTools, writeTools, sandboxTools); !slices.Equal(got, want) {
		t.Errorf("tools %v, want %v", got, want)
	}
	r, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	args := map[string][]string{
		"sandbox_run": {"command", "envNames", "folder", "limitMinutes"}, "sandbox_task_start": {"command", "envNames", "limitMinutes", "session"},
		"sandbox_task": {"session", "task", "waitSeconds"}, "sandbox_output": {"session", "tail", "task"},
		"sandbox_changes": {"path", "session"}, "sandbox_task_stop": {"session", "task"},
	}
	for _, tool := range r.Tools {
		want, ok := args[tool.Name]
		if !ok {
			continue
		}
		b, _ := json.Marshal(tool.InputSchema)
		var s struct{ Properties map[string]any }
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		var got []string
		for k := range s.Properties {
			got = append(got, k)
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("%s takes %v, want %v", tool.Name, got, want)
		}
	}
	o := testOptions(newFakeEngine(t), &fakeHost{})
	o.Sandbox = &SandboxOptions{Sandbox: f, Folders: []string{`C:\p`}}
	if _, err := New(o); !errors.Is(err, ErrSandboxNeedsWrite) {
		t.Errorf("without --allow-write: %v", err)
	}
}

func TestSandboxWork(t *testing.T) {
	f := &fakeSandbox{task: schema.Task{Session: "s-1", Task: 1, State: "running", LimitSeconds: 3600}}
	cs := sandboxSession(t, f)
	var got SandboxRunResult
	callJSON(t, cs, "sandbox_run", map[string]any{"folder": `C:\p`, "command": []string{"go", "test", "./..."}}, &got)
	if got.Session != "s-1" || got.Task.Task != 1 || got.Task.State != "running" || got.Files != 3 {
		t.Errorf("%+v", got)
	}
	callJSON(t, cs, "sandbox_task_start", map[string]any{"session": "s-1", "command": []string{"x"}, "limitMinutes": 480, "envNames": []string{"TOKEN"}}, nil)
	want := []SandboxWork{
		{Folder: `C:\p`, Command: []string{"go", "test", "./..."}, Limit: time.Hour},
		{Command: []string{"x"}, EnvNames: []string{"TOKEN"}, Limit: 8 * time.Hour},
	}
	if !reflect.DeepEqual(f.work, want) {
		t.Errorf("%+v", f.work)
	}
	f.calls = nil
	ok := map[string]any{"folder": `C:\p`, "command": []string{"x"}, "session": "s-1"}
	for name, bad := range map[string]map[string]any{
		"egress": {"egress": "dev"}, "allow": {"allow": []string{"evil.example"}}, "network": {"network": "open"}, "credential": {"credential": "work"},
		"env": {"env": []string{"A=b"}}, "include": {"include": []string{".env"}}, "review": {"review": "x"}, "name": {"name": "own"},
		"no command": {"command": []string{}}, "an empty program": {"command": []string{""}}, "a line": {"command": "rm -rf"},
		"many": {"command": slices.Repeat([]string{"x"}, maxCommandArgs+1)}, "long": {"command": []string{strings.Repeat("x", maxCommandBytes+1)}},
		"no limit": {"limitMinutes": 0}, "a long limit": {"limitMinutes": 481}, "another variable": {"envNames": []string{"PATH"}}, "twice": {"envNames": []string{"TOKEN", "TOKEN"}},
	} {
		for tool, other := range map[string]string{"sandbox_run": "session", "sandbox_task_start": "folder"} {
			args := map[string]any{}
			for k, v := range ok {
				args[k] = v
			}
			delete(args, other)
			for k, v := range bad {
				args[k] = v
			}
			r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
			if err == nil && !r.IsError {
				t.Errorf("%s takes %s", tool, name)
			}
		}
	}
	for tool, args := range map[string]map[string]any{
		"sandbox_task":      {"session": "s-1", "waitSeconds": 16},
		"sandbox_output":    {"session": "s-1", "tail": 1001},
		"sandbox_task_stop": {"session": "s-1", "task": -1},
		"sandbox_changes":   {"session": "../x"},
	} {
		if s, isErr := call(t, cs, tool, args); !isErr {
			t.Errorf("%s takes %v: %s", tool, args, s)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("a refused call reached the sandbox: %v", f.calls)
	}
}

// Some clients write a whole number as 3.0, which JSON Schema takes for an integer.
func TestWholeNumberWithAPoint(t *testing.T) {
	f := &fakeSandbox{task: schema.Task{Session: "s-1", Task: 1, State: "running", LimitSeconds: 3600}}
	cs := sandboxSession(t, f)
	for _, n := range []string{"90", "90.0", "9e1"} {
		f.work = nil
		args := map[string]any{"folder": `C:\p`, "command": []string{"x"}, "limitMinutes": json.RawMessage(n)}
		if s, isErr := call(t, cs, "sandbox_run", args); isErr || len(f.work) != 1 || f.work[0].Limit != 90*time.Minute {
			t.Errorf("%s: %s %+v", n, s, f.work)
		}
	}
	if s, isErr := call(t, cs, "sandbox_run", map[string]any{"folder": `C:\p`, "command": []string{"x"}, "limitMinutes": json.RawMessage("90.5")}); !isErr {
		t.Errorf("90.5: %s", s)
	}
}

func TestSandboxReads(t *testing.T) {
	code := int32(1)
	f := &fakeSandbox{
		task: schema.Task{Session: "s-1", Task: 2, State: "exited", ExitCode: &code}, out: []byte("one\ntwo\nthree\n"),
		blocked: slices.Repeat([]schema.SandboxBlockedName{{Name: "evil.example", Kind: "dns", Count: 2}}, maxBlocked+3),
		changes: []schema.SandboxChange{{Path: "a.txt", Kind: "modified", Added: 1, Whole: true, Text: "+x\n"}},
	}
	cs := sandboxSession(t, f)
	var list SandboxSessions
	callJSON(t, cs, "sandbox_task", nil, &list)
	if len(list.Sessions) != 2 || list.Sessions[0].Task == nil || list.Sessions[1].Task != nil {
		t.Errorf("%+v", list)
	}
	var now SandboxTaskStatus
	callJSON(t, cs, "sandbox_task", map[string]any{"session": "s-1", "waitSeconds": 15}, &now)
	if *now.Task.ExitCode != 1 || len(now.Blocked) != maxBlocked || now.BlockedUnlisted != 3 || !now.Truncated {
		t.Errorf("%+v", now)
	}
	var out SandboxOutputResult
	callJSON(t, cs, "sandbox_output", map[string]any{"session": "s-1", "task": 2, "tail": 2}, &out)
	if out.UntrustedText != "two\nthree" || !out.Truncated || out.State != "exited" {
		t.Errorf("%+v", out)
	}
	var all SandboxChangesResult
	callJSON(t, cs, "sandbox_changes", map[string]any{"session": "s-1"}, &all)
	if all.Total != 1 || all.Changes[0].UntrustedText != "a.txt" || all.Truncated {
		t.Errorf("%+v", all)
	}
	var one SandboxDiffResult
	callJSON(t, cs, "sandbox_changes", map[string]any{"session": "s-1", "path": "a.txt"}, &one)
	if one.UntrustedText != "+x\n" || one.Truncated || one.Why != "" {
		t.Errorf("%+v", one)
	}
	if s, isErr := call(t, cs, "sandbox_changes", map[string]any{"session": "s-1", "path": "b.txt"}); !isErr || !strings.Contains(s, "no change with that path") {
		t.Error(s)
	}
	want := []string{"sessions", "task s-1/0 15s", "output s-1/2", "changes s-1 ", "changes s-1 a.txt", "changes s-1 b.txt"}
	if !slices.Equal(f.calls, want) {
		t.Errorf("%q", f.calls)
	}

	const secret = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
	f.changes[0].Text = strings.Repeat("+y\n", maxDiff/3-5) + "+" + secret + "\n" + strings.Repeat("+z\n", 100)
	f.out = []byte("token " + secret + "\n")
	for tool, args := range map[string]map[string]any{"sandbox_changes": {"session": "s-1", "path": "a.txt"}, "sandbox_output": {"session": "s-1"}} {
		s, isErr := call(t, cs, tool, args)
		if isErr || strings.Contains(s, "ghp_0") || tool == "sandbox_changes" && !strings.Contains(s, `"truncated":true`) {
			t.Errorf("%s: %.300s", tool, s[max(0, len(s)-300):])
		}
	}
	f.changes = slices.Repeat([]schema.SandboxChange{{Path: strings.Repeat("p", 4000), Kind: "added"}}, 10_000)
	callJSON(t, cs, "sandbox_changes", map[string]any{"session": "s-1"}, &all)
	if all.Total != 10_000 || len(all.Changes) != maxChanges || !all.Truncated {
		t.Errorf("%d of %d", len(all.Changes), all.Total)
	}
}

// TestSandboxInjection: what a session says reaches the client only as untrustedText.
func TestSandboxInjection(t *testing.T) {
	inj := injection
	every := map[string]map[string]any{
		"sandbox_run": {"folder": `C:\p`, "command": []string{"x"}}, "sandbox_task_start": {"session": "s-1", "command": []string{"x"}},
		"sandbox_task": {"session": "s-1"}, "sandbox_output": {"session": "s-1"}, "sandbox_changes": {"session": "s-1"}, "sandbox_task_stop": {"session": "s-1"},
	}
	f := &fakeSandbox{
		task: schema.Task{Session: "s-1", Task: 1, State: "interrupted", Detail: inj, Command: []string{inj}},
		out:  []byte(inj), blocked: []schema.SandboxBlockedName{{Name: inj, Kind: "dns"}}, skipped: []schema.SandboxSkipped{{Path: inj, Reason: "named like a secret"}},
		changes: []schema.SandboxChange{{Path: inj, Kind: "added", Text: inj}},
	}
	cs := sandboxSession(t, f)
	check := func(what string) {
		t.Helper()
		for tool, args := range every {
			s, _ := call(t, cs, tool, args)
			untrustedOnly(t, what+" "+tool, s, inj)
			mustHold(t, what+" "+tool, s, inj)
		}
	}
	check("result")
	s, _ := call(t, cs, "sandbox_changes", map[string]any{"session": "s-1", "path": inj})
	untrustedOnly(t, "diff", s, inj)
	mustHold(t, "diff", s, inj)
	s, _ = call(t, cs, "sandbox_task", nil)
	untrustedOnly(t, "list", s, inj)
	f.err = errors.New(inj)
	check("error")
}
