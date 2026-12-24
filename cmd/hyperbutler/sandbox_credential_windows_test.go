//go:build windows

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/schema"
)

const someKey = "sk-ant-command-test-0123456789"

// credentialHome is a home whose entries in Windows Credential Manager go with the test.
func credentialHome(t *testing.T) (dir, pipe string, store *cred.Store) {
	t.Helper()
	dir, pipe = sandboxHome(t)
	store = cred.NewStore(engine.Layout{Home: filepath.Dir(dir)}.Tag())
	clean := func() {
		names, err := store.Names()
		if errors.Is(err, cred.ErrNoStore) {
			t.Skip(err)
		}
		if err != nil {
			t.Error(err)
		}
		for _, n := range names {
			if err := store.Remove(n); err != nil {
				t.Error(err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	return dir, pipe, store
}

func credentialCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code, err := sandboxCredential(args, strings.NewReader(stdin), &out, &errb)
	if err != nil {
		errb.WriteString(err.Error())
	}
	if strings.Contains(out.String()+errb.String(), someKey[:12]) {
		t.Fatalf("%q prints the key", args)
	}
	return code, out.String(), errb.String()
}

func TestCredentialCommands(t *testing.T) {
	dir, _, store := credentialHome(t)
	add := []string{"add", "work", "--provider", "anthropic"}
	for name, tc := range map[string]struct {
		stdin string
		args  []string
		want  string
	}{
		"no command":      {"", nil, "takes add, ls or rm"},
		"no provider":     {someKey, []string{"add", "work"}, "needs --provider anthropic"},
		"not yet":         {someKey, []string{"add", "work", "--provider", "openai"}, "openai"},
		"the key given":   {"", []string{"add", "work", someKey, "--provider", "anthropic"}, "takes one name"},
		"the key named":   {"", []string{"add", someKey + "-AND-MORE", "--provider", "anthropic"}, "name"},
		"nothing":         {"", add, "no key was given"},
		"empty line":      {"\r\n" + someKey, add, "no key was given"},
		"short":           {"abc\n", add, "20"},
		"placeholder":     {cred.Placeholder, add, "placeholder"},
		"bad workspace":   {someKey, append(slices.Clone(add), "--workspace", "a b"), "workspace"},
		"rm of nothing":   {"", []string{"rm", "work"}, "no credential named work"},
		"rm of the key":   {"", []string{"rm", someKey + "_X"}, "name"},
		"ls of a name":    {"", []string{"ls", "work"}, "no arguments"},
		"another command": {"", []string{"show", "work"}, "it is add, ls or rm"},
	} {
		if code, out, e := credentialCLI(t, tc.stdin, tc.args...); code == 0 || out != "" || !strings.Contains(e, tc.want) {
			t.Errorf("%s: %d %q %q", name, code, out, e)
		}
	}
	if code, out, e := credentialCLI(t, "", "ls"); code != 0 || out != "no credentials\n" || e != "" {
		t.Fatalf("%d %q %q", code, out, e)
	}
	if code, out, e := credentialCLI(t, "\ufeff"+someKey+"\r\nmore\n", add...); code != 0 || !strings.Contains(out, "--credential work") || !strings.Contains(e, "spending limit") {
		t.Fatalf("%d %q %q", code, out, e)
	}
	if _, key, err := store.Read("work"); err != nil || key != someKey {
		t.Fatal(err)
	}
	if code, _, e := credentialCLI(t, someKey, add...); code != 1 || !strings.Contains(e, "--replace") {
		t.Errorf("%d %q", code, e)
	}
	// A new key for the same account needs no more than the name.
	code, out, _ := credentialCLI(t, someKey+"-2", "add", "work", "--replace", "--workspace", "wrkspc_1", "--json")
	var added schema.SandboxCredentialAdd
	if err := json.Unmarshal([]byte(out), &added); err != nil || code != 0 || !added.Replaced || added.Credential.Workspace != "wrkspc_1" {
		t.Errorf("%d %s %v", code, out, err)
	}
	if code, _, e := credentialCLI(t, someKey+"-3", "add", "work", "--replace"); code != 0 {
		t.Errorf("%d %q", code, e)
	}
	if e, key, err := store.Read("work"); err != nil || key != someKey+"-3" || e.Workspace != "wrkspc_1" {
		t.Errorf("%+v %v", e, err)
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rec, err := json.Marshal(manager.Record{Name: "fix", Slot: 1, Dir: `C:\p`, Mode: "dev+credential", Credentials: []string{"work"}, CredentialRequests: 1000, CPUs: 1, MemoryMB: 1024, Created: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fix.json"), rec, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, e := credentialCLI(t, "", "ls"); code != 0 || !strings.Contains(out, "wrkspc_1") || !strings.Contains(out, "fix") || e != "" {
		t.Errorf("%d %q %q", code, out, e)
	}
	// A policy that turns the sandbox off leaves what cleans up.
	machinePolicy = func() *policy.Policy {
		return &policy.Policy{Mandatory: policy.Values{DisableSandbox: policy.Bool{Set: true, V: true}}}
	}
	if code, _, e := credentialCLI(t, someKey, "add", "more", "--provider", "anthropic"); code != 1 || !strings.Contains(e, "DisableSandbox") {
		t.Errorf("%d %q", code, e)
	}
	if code, out, e := runCLI(t, "sandbox", "credential", "ls", "--json"); code != 0 || !strings.Contains(out, `"fix"`) {
		t.Errorf("%d %q %q", code, out, e)
	}
	if code, out, e := runCLI(t, "sandbox", "credential", "rm", "work"); code != 0 || !strings.Contains(out, "next request to the provider fails: fix") {
		t.Errorf("%d %q %q", code, out, e)
	}
	if _, _, err := store.Read("work"); !errors.Is(err, cred.ErrNotFound) {
		t.Error(err)
	}
}

// TestCredentialFlags: what run and start send. The key is never in it.
func TestCredentialFlags(t *testing.T) {
	_, pipe, store := credentialHome(t)
	if err := store.Write(cred.Entry{Name: "work", Provider: cred.Anthropic}, someKey); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HTTPS_PROXY", "http://env.example:1")
	t.Setenv("NO_PROXY", "a.example")
	f := serveSandbox(t, pipe, func(manager.Request) *manager.Reply { return &manager.Reply{Error: "enough"} })
	ask := func(args ...string) (manager.Request, string) {
		t.Helper()
		before := len(f.requests())
		_, _, e := runCLI(t, append([]string{"sandbox"}, args...)...)
		got := f.requests()
		if b, err := json.Marshal(got); err != nil || strings.Contains(string(b), someKey) {
			t.Fatal("the key is in a request")
		}
		if len(got) == before {
			return manager.Request{}, e
		}
		return got[len(got)-1], e
	}
	d := t.TempDir()
	r, _ := ask("run", "--credential", "work", "--credential-requests", "7", d, "agent", "x")
	if !slices.Equal(r.Credentials, []string{"work"}) || r.CredentialRequests == nil || *r.CredentialRequests != 7 ||
		!slices.Equal(r.Argv, []string{"agent", "x"}) || r.Proxy != "http://env.example:1" || r.NoProxy != "a.example" {
		t.Errorf("%+v", r)
	}
	if r, _ = ask("run", "--detach", "--credential", "work", d, "agent"); r.Op != manager.OpTaskRun || r.CredentialRequests != nil {
		t.Errorf("%+v", r)
	}
	if r, _ = ask("run", d, "agent"); r.Proxy != "" || r.Argv != nil {
		t.Errorf("%+v", r)
	}
	if r, _ = ask("start", "fix"); r.Op != manager.OpStart || r.Proxy == "" || r.NoCredentials {
		t.Errorf("%+v", r)
	}
	if r, _ = ask("start", "--no-credential", "fix"); !r.NoCredentials || r.Proxy != "" {
		t.Errorf("%+v", r)
	}
	if r, e := ask("start", "--no-credential", "--credential", "work", "fix"); r.Op != "" || !strings.Contains(e, "do not go together") {
		t.Errorf("%+v %q", r, e)
	}
	if r, e := ask("stop", "--credential", "work", "fix"); r.Op != "" || !strings.Contains(e, "not defined") {
		t.Errorf("%+v %q", r, e)
	}
}

// TestCredentialNeeds: an older manager, which would ignore a credential, is not asked
// (REQ-SBX-024).
func TestCredentialNeeds(t *testing.T) {
	for args, want := range map[string]int{
		"": 0, "--credential a": manager.NeedsCredentials, "--credential-requests 0": manager.NeedsCredentials, "--no-credential": manager.NeedsCredentials,
	} {
		fs := newFlagSet("test", io.Discard)
		f := addCredentialFlags(fs, true)
		if err := fs.Parse(strings.Fields(args)); err != nil {
			t.Fatal(err)
		}
		req := &manager.Request{Op: manager.OpStart}
		if err := f.fill(&install{}, req); err != nil || req.Needs != want {
			t.Errorf("%q: needs %d, %v", args, req.Needs, err)
		}
	}
}

func TestCredentialProxy(t *testing.T) {
	old := machinePolicy
	t.Cleanup(func() { machinePolicy = old })
	str := func(s string) policy.Str { return policy.Str{Set: true, V: s} }
	mine := &engine.Settings{HTTPSProxy: "http://mine:1", NoProxy: "mine.example"}
	for name, tc := range map[string]struct {
		p        policy.Policy
		s        *engine.Settings
		env, no  string
		want, wn string
	}{
		"none":          {},
		"environment":   {env: "http://env:1", no: "env.example", want: "http://env:1", wn: "env.example"},
		"setting":       {s: mine, env: "http://env:1", no: "env.example", want: "http://mine:1", wn: "mine.example"},
		"only noProxy":  {s: &engine.Settings{NoProxy: "mine.example"}, env: "http://env:1", want: "http://env:1"},
		"policy":        {p: policy.Policy{Mandatory: policy.Values{ProxyHTTPS: str("http://pol:1"), ProxyNoProxy: str("pol.example")}}, s: mine, env: "http://env:1", want: "http://pol:1", wn: "pol.example"},
		"policy, alone": {p: policy.Policy{Mandatory: policy.Values{ProxyHTTPS: str("http://pol:1")}}, no: "env.example", want: "http://pol:1"},
		"recommended":   {p: policy.Policy{Recommended: policy.Values{ProxyHTTPS: str("http://pol:1")}}, s: mine, want: "http://mine:1", wn: "mine.example"},
	} {
		machinePolicy = func() *policy.Policy { return &tc.p }
		for _, n := range []string{"HTTPS_PROXY", "NO_PROXY", "HTTP_PROXY"} {
			t.Setenv(n, "")
		}
		t.Setenv("HTTPS_PROXY", tc.env)
		t.Setenv("NO_PROXY", tc.no)
		if p, n := credentialProxy(&install{settings: tc.s}); p != tc.want || n != tc.wn {
			t.Errorf("%s: %q %q", name, p, n)
		}
	}
}

func TestManagerEnv(t *testing.T) {
	in := []string{"=C:=C:\\", "Path=x", "OPENAI_API_KEY=1", "anthropic_auth_token=2", "CLAUDE_CODE_OAUTH_TOKEN=3", "GOTRACEBACK=wer", "GODEBUG=x=1", "MY_ANTHROPIC_API_KEY=4", "HYPERBUTLER_HOME=h"}
	want := []string{"=C:=C:\\", "Path=x", "MY_ANTHROPIC_API_KEY=4", "HYPERBUTLER_HOME=h"}
	if got := managerEnv(in); !slices.Equal(got, want) || len(in) != 9 || in[2] != "OPENAI_API_KEY=1" {
		t.Errorf("%q", got)
	}
}

// TestRecordShowsCredentials: with the numbers of the task and of the session.
func TestRecordShowsCredentials(t *testing.T) {
	_, pipe := sandboxHome(t)
	f := someFacts()
	all := cred.Use{Name: "work", Provider: "anthropic", Host: "api.example", Requests: []cred.RequestCount{{Path: "POST /v1/messages", Answer: "2xx", Count: 41}}, Sent: 42, Received: 43,
		Refused: []cred.Count{{Name: "path", Count: 44}}, KeyFound: 45, Dropped: []cred.Count{{Name: "x-made-up", Count: 46}}, DroppedLeftOut: 47, Faults: 48}
	part := cred.Use{Name: "work", Provider: "anthropic", Host: "api.example", Requests: []cred.RequestCount{}, Refused: []cred.Count{{Name: "path", Count: 31}}}
	f.Credentials = []task.CredentialUse{{Task: part, Session: all}}
	serveSandbox(t, pipe, func(manager.Request) *manager.Reply { return &manager.Reply{Task: exited("fix", 1, 0), Facts: f} })
	code, out, e := runCLI(t, "sandbox", "record", "fix")
	top, _, _ := strings.Cut(out, "CLAIMED BY THE SESSION")
	for _, s := range []string{"credential work: anthropic, api.example", "0x", "41x since", "42 bytes since", "43 bytes since", "31x", "44x", "45x", "x-made-up", "46x", "47x", "48x"} {
		if !strings.Contains(top, s) {
			t.Errorf("%q is missing", s)
		}
	}
	if code != 0 || e != "" || t.Failed() {
		t.Fatalf("%d %q\n%s", code, e, out)
	}
	_, out, _ = runCLI(t, "sandbox", "record", "fix", "--json")
	var d schema.SandboxRecord
	if err := json.Unmarshal([]byte(out), &d); err != nil || len(d.Seen.Credentials) != 1 {
		t.Fatal(out, err)
	}
	if c := d.Seen.Credentials[0]; c.Session.Requests[0].Count != 41 || c.Task.Refused[0].Count != 31 || c.Task.Requests == nil || c.Session.DroppedUnlisted != 47 {
		t.Errorf("%+v", c)
	}
}

// TestUninstallTakesCredentials: what a dry run lists is what goes, and --keep-data keeps it
// (REQ-SBX-021).
func TestUninstallTakesCredentials(t *testing.T) {
	dir, _, store := credentialHome(t)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"one", "two"} {
		if err := store.Write(cred.Entry{Name: n, Provider: cred.Anthropic}, someKey); err != nil {
			t.Fatal(err)
		}
	}
	in, err := openInstallLenient()
	if err != nil {
		t.Fatal(err)
	}
	of := func(l []UninstallItem) (out []string) {
		for _, i := range l {
			if i.Kind == uninstallCredential {
				out = append(out, i.Path)
			}
		}
		return out
	}
	want := []string{store.Target("one"), store.Target("two")}
	if p := in.planUninstall(true, false); !slices.Equal(of(p.kept), want) {
		t.Errorf("%+v", p.kept)
	}
	code, out, e := runCLI(t, "uninstall", "--dry-run", "--json")
	var r UninstallJSON
	if err := json.Unmarshal([]byte(out), &r); err != nil || code != 0 || !slices.Equal(of(r.Items), want) || strings.Contains(out+e, someKey) {
		t.Fatalf("%d %q %q %v", code, out, e, err)
	}
	if code, out, e = runCLI(t, "uninstall", "--yes", "--json"); json.Unmarshal([]byte(out), &r) != nil || code != 0 || !slices.Equal(of(r.Items), want) {
		t.Fatalf("%d %q %q", code, out, e)
	}
	if n, err := store.Names(); err != nil || len(n) != 0 {
		t.Errorf("%q %v", n, err)
	}
}

const consoleChildEnv = "HYPERBUTLER_TEST_CONSOLE_CHILD"

// TestHiddenLine: in a console of its own, the key is not echoed, and Ctrl+C at the prompt leaves
// the console's mode as it was.
func TestHiddenLine(t *testing.T) {
	if out := os.Getenv(consoleChildEnv); out != "" {
		if err := os.WriteFile(out, []byte(hiddenLineChild()), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	cmd := exec.Command(exe, "-test.run=^TestHiddenLine$")
	cmd.Env = append(os.Environ(), consoleChildEnv+"="+out)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE, HideWindow: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
	defer stop.Stop()
	err = cmd.Wait()
	if b, rerr := os.ReadFile(out); rerr != nil || string(b) != "ok" {
		t.Fatalf("%q %v %v", b, rerr, err)
	}
}

func hiddenLineChild() string {
	name, err := windows.UTF16PtrFromString("CONIN$")
	if err != nil {
		return err.Error()
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return "open the console: " + err.Error()
	}
	f := os.NewFile(uintptr(h), "CONIN$")
	mode := func() (m uint32) { _ = windows.GetConsoleMode(h, &m); return m }
	// A child of a process that ignores Ctrl+C would ignore it too.
	k := windows.NewLazySystemDLL("kernel32.dll")
	_, _, _ = k.NewProc("SetConsoleCtrlHandler").Call(0, 0)
	before := mode()
	if before&windows.ENABLE_ECHO_INPUT == 0 {
		return "the console has no echo to begin with"
	}
	done := make(chan error, 1)
	go func() {
		_, err := hiddenLine(f, io.Discard, "")
		done <- err
	}()
	for i := 0; mode()&windows.ENABLE_ECHO_INPUT != 0; i++ {
		if i > 500 {
			return "the echo stays on"
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // until it reads
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_C_EVENT, 0); err != nil {
		return err.Error()
	}
	select {
	case err := <-done:
		if err == nil {
			return "no error"
		}
	case <-time.After(10 * time.Second):
		return "Ctrl+C does not end it"
	}
	if after := mode(); after != before {
		return "the mode was not restored"
	}
	return "ok"
}
