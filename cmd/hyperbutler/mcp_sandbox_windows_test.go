//go:build windows

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/broker"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

func TestMCPSandboxFlags(t *testing.T) {
	testHome(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]string{
		"--allow-sandbox=" + dir:                                                  "--allow-sandbox needs --allow-write",
		"--allow-write --sandbox-allow=pypi.org":                                  "--sandbox-allow needs --allow-sandbox",
		"--allow-write --sandbox-egress=dev":                                      "--sandbox-egress needs --allow-sandbox",
		"--allow-write --sandbox-credential=work":                                 "--sandbox-credential needs --allow-sandbox",
		"--allow-write --allow-sandbox=" + dir + "-none":                          "--allow-sandbox:",
		"--allow-write --allow-sandbox=" + file:                                   "is not a folder",
		"--allow-write --allow-sandbox=" + dir + ",":                              "an empty name",
		"--allow-write --sandbox-egress=open --allow-sandbox=" + dir:              "it is locked or dev",
		"--allow-write --sandbox-allow=http://x --allow-sandbox=" + dir:           "--sandbox-allow",
		"--allow-write --sandbox-allow=API.openai.com:443 --allow-sandbox=" + dir: "is a model provider's",
		"--allow-write --sandbox-allow=*.anthropic.com --allow-sandbox=" + dir:    "is a model provider's",
		"--allow-write --sandbox-env=A=b --allow-sandbox=" + dir:                  "is not the name of a variable",
		"--allow-write --sandbox-credential=Work --allow-sandbox=" + dir:          "--sandbox-credential",
	} {
		var e bytes.Buffer
		err := cmdMCP(strings.Fields(args), strings.NewReader(""), io.Discard, &e)
		if err == nil || !strings.Contains(err.Error()+e.String(), want) {
			t.Errorf("%s: %v %s", args, err, &e)
		}
	}
}

// TestMCPSandboxRequests: the flags decide what the manager is asked for, and every request says
// that it is a client's.
func TestMCPSandboxRequests(t *testing.T) {
	_, pipe := sandboxHome(t)
	dir := t.TempDir()
	t.Setenv("HB_TEST_TOKEN", "value-of-token")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("HYPERBUTLER_SANDBOX_IMAGE", filepath.Join(dir, "image.json"))
	info := work(true)
	info.MCP = true
	out := strings.Repeat("0123456789\n", 60_000) + "\x1b[31mlast\x1b[0m\n"
	r1 := rec("work", 1, task.Running)
	r1.OutputBytes = int64(len(out))
	f := serveSandbox(t, pipe, func(q manager.Request) *manager.Reply {
		switch q.Op {
		case manager.OpTaskRun:
			return &manager.Reply{Session: info, Task: r1}
		case manager.OpList:
			return &manager.Reply{Sessions: []manager.Info{*info}}
		case manager.OpDiff:
			return &manager.Reply{About: info, Items: []manager.DiffItem{{Path: "a.txt", Kind: "added", Text: "+x\n"}}}
		case manager.OpTaskOutput:
			end := min(q.Offset+256<<10, int64(len(out)))
			return &manager.Reply{Output: &manager.OutputChunk{At: q.Offset, End: int64(len(out)), Data: []byte(out[q.Offset:end])}}
		case manager.OpTaskRecord:
			return &manager.Reply{Task: r1, Facts: &task.Facts{Network: &task.Network{Blocked: []task.NetName{{Name: "evil.example", Kind: "dns", Count: 1}}}}}
		}
		return &manager.Reply{Task: r1}
	})
	cs := mcpSession(t, "--allow-write", "--allow-sandbox="+dir, "--sandbox-egress=dev", "--sandbox-allow=a.example,b.example:8443", "--sandbox-env=HB_TEST_TOKEN,HB_TEST_UNSET", "--sandbox-credential=work")
	must := func(tool string, args map[string]any, words string) {
		t.Helper()
		s, isErr := mcpCall(t, cs, tool, args)
		if isErr || !strings.Contains(s, words) || strings.Contains(s, "value-of-token") {
			t.Fatalf("%s: %v %.500s", tool, isErr, s)
		}
	}
	must("sandbox_run", map[string]any{"folder": dir, "command": []string{"sh", "-c", "x"}, "limitMinutes": 5, "envNames": []string{"HB_TEST_TOKEN"}}, `"session":"work"`)
	must("sandbox_task_start", map[string]any{"session": "work", "command": []string{"y"}}, `"task":1`)
	must("sandbox_task", nil, `"session":"work"`)
	must("sandbox_task", map[string]any{"session": "work", "waitSeconds": 3}, "evil.example")
	must("sandbox_output", map[string]any{"session": "work", "tail": 2}, `"untrustedText":"0123456789\nlast"`)
	must("sandbox_changes", map[string]any{"session": "work"}, "a.txt")
	must("sandbox_changes", map[string]any{"session": "work", "path": "a.txt"}, "+x")
	must("sandbox_task_stop", map[string]any{"session": "work", "task": 1}, `"task":1`)
	before := len(f.requests())
	if s, isErr := mcpCall(t, cs, "sandbox_run", map[string]any{"folder": dir, "command": []string{"x"}, "envNames": []string{"HB_TEST_UNSET"}}); !isErr || !strings.Contains(s, "is not set") {
		t.Error(s)
	}
	got := f.requests()
	if len(got) != before {
		t.Error("a run without its variable was sent")
	}
	for _, q := range got {
		if q.MCP == nil || len(q.MCP.Server) != 32 || q.MCP.Server != got[0].MCP.Server || !reflect.DeepEqual(q.MCP.Folders, []string{dir}) {
			t.Errorf("%s: %+v", q.Op, q.MCP)
		}
	}
	first := got[0]
	first.MCP = nil
	want := manager.Request{Op: manager.OpTaskRun, Dir: dir, Kept: true, Mode: "dev", Allow: []string{"a.example", "b.example:8443"}, Credentials: []string{"work"},
		Argv: []string{"sh", "-c", "x"}, Env: []string{"HB_TEST_TOKEN=value-of-token"}, LimitSeconds: 300}
	if !reflect.DeepEqual(first, want) {
		t.Errorf("%+v\nwant %+v", first, want)
	}
	if first.CredentialRequests != nil {
		t.Error("a limit of its own")
	}

	// Two servers are two callers.
	cs2 := mcpSession(t, "--allow-write", "--allow-sandbox="+dir)
	if _, isErr := mcpCall(t, cs2, "sandbox_task", nil); isErr {
		t.Fatal("list")
	}
	got = f.requests()
	if got[len(got)-1].MCP.Server == got[0].MCP.Server {
		t.Error("the same server ID")
	}
}

// TestMCPSandboxManager: none is started that would end with the client, and none against the
// policy.
func TestMCPSandboxManager(t *testing.T) {
	sandboxHome(t)
	old := canLeaveJob
	t.Cleanup(func() { canLeaveJob = old })
	started := 0
	startSandboxManager = func(*install) error { started++; return errors.New("started one") }
	cs := mcpSession(t, "--allow-write", "--allow-sandbox="+t.TempDir())
	canLeaveJob = func() bool { return false }
	if s, isErr := mcpCall(t, cs, "sandbox_task", nil); !isErr || !strings.Contains(s, "in an ordinary terminal") || started != 0 {
		t.Errorf("%d %s", started, s)
	}
	canLeaveJob = func() bool { return true }
	// On a PC where nothing has made the home folder yet, the manager's log would.
	t.Setenv("HYPERBUTLER_HOME", filepath.Join(t.TempDir(), "home"))
	startSandboxManager = func(in *install) error {
		started++
		if err := takenByBroker(in.l.Home); err != nil {
			t.Errorf("the home folder of a first use: %v", err)
		}
		return errors.New("started one")
	}
	if s, isErr := mcpCall(t, cs, "sandbox_task", nil); !isErr || !strings.Contains(s, "started one") || started != 1 {
		t.Errorf("%d %s", started, s)
	}
	p := &policy.Policy{}
	p.Mandatory.DisableSandbox.V = true
	machinePolicy = func() *policy.Policy { return p }
	if s, isErr := mcpCall(t, cs, "sandbox_task", nil); !isErr || !strings.Contains(s, "DisableSandbox") || started != 1 {
		t.Errorf("%d %s", started, s)
	}
}

func takenByBroker(dir string) error {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	return broker.ValidateDataDir(h, tu.User.Sid.String())
}

// TestSandboxAsksAPerson: apply and commits of a session that an MCP client made (REQ-SBX-016).
func TestSandboxAsksAPerson(t *testing.T) {
	_, pipe := sandboxHome(t)
	old := atConsole
	t.Cleanup(func() { atConsole = old })
	info := work(true)
	info.MCP = true
	f := serveSandbox(t, pipe, func(q manager.Request) *manager.Reply {
		if !q.Confirmed {
			return &manager.Reply{Error: "run it in a console", Confirm: true, About: info, Review: reviewOne}
		}
		return &manager.Reply{About: info, Outcomes: []manager.Outcome{{Path: "a.txt", Named: "a.txt"}}, Commits: "done\n"}
	})
	for _, tc := range []struct {
		args    string
		console bool
		answer  string
		code    int
		sent    int
		op      manager.Op
	}{
		{"apply work --all", false, "yes\n", 1, 1, ""},
		{"apply work --all", true, "yes\n", 0, 2, manager.OpApplyReview},
		{"apply work --all", true, "YES \r\n", 0, 2, manager.OpApplyReview},
		{"apply work --all", true, "y\n", 1, 1, ""},
		{"apply work --all", true, "", 1, 1, ""},
		{"apply work --all --review " + reviewOne, true, "yes\n", 0, 2, manager.OpApplyReview},
		{"apply work --all --json --review " + reviewOne, true, "yes\n", 1, 1, ""},
		{"commits work", false, "yes\n", 1, 1, ""},
		{"commits work", true, "no\n", 1, 1, ""},
		{"commits work", true, "yes\n", 0, 2, manager.OpCommits},
		{"commits work --json", true, "yes\n", 1, 1, ""},
	} {
		// As the real one: --json passes no stdin.
		atConsole = func(in io.Reader, _ io.Writer) bool { return in != nil && tc.console }
		before := len(f.requests())
		var out, e bytes.Buffer
		code, err := cmdSandbox(strings.Fields(tc.args), strings.NewReader(tc.answer), &out, &e)
		sent := f.requests()[before:]
		if code != tc.code || (err != nil) != (code != 0) || len(sent) != tc.sent {
			t.Errorf("%s, %q: %d %v, %d requests, %s", tc.args, tc.answer, code, err, len(sent), &e)
			continue
		}
		asked := strings.Contains(e.String(), "An MCP client handed the work in work over") && strings.Contains(e.String(), `C:\src\my <app>`)
		if want := tc.console && !strings.Contains(tc.args, "--json"); asked != want {
			t.Errorf("%s: asked %v: %s", tc.args, asked, &e)
		}
		if tc.sent == 2 {
			if q := sent[1]; !q.Confirmed || q.Op != tc.op || tc.op == manager.OpApplyReview && (q.Review != reviewOne || !q.All) {
				t.Errorf("%s: %+v", tc.args, q)
			}
		}
	}
	// The origin is where a person and a script see it.
	list := serveList(t, info)
	if !strings.Contains(list, `"origin": "mcp"`) {
		t.Error(list)
	}
}

func serveList(t *testing.T, i *manager.Info) string {
	t.Helper()
	b, err := json.MarshalIndent(listJSON(manager.Reply{Sessions: []manager.Info{*i}}), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
