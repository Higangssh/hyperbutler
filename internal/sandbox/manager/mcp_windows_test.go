//go:build windows

package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/egress"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

const (
	serverA = "0123456789abcdef0123456789abcdef"
	serverB = "ffffffffffffffffffffffffffffffff"
)

// caller is a Caller whose user listed the rig's project.
func (r *rig) caller(server string) *Caller {
	return &Caller{Server: server, Folders: []string{r.project}}
}

// handOver makes a session as an MCP client does, and returns its name.
func (r *rig) handOver(req Request) (string, error) {
	r.t.Helper()
	req.Op, req.Kept, req.Argv = OpTaskRun, true, []string{"agent"}
	if req.MCP == nil {
		req.MCP = r.caller(serverA)
	}
	if req.Dir == "" {
		req.Dir = r.project
	}
	if req.Mode == "" {
		req.Mode = string(egress.Locked)
	}
	if r.h.program == nil {
		r.h.program = func(*fakeProcess) int32 { return 0 }
	}
	rep, err := r.do(req)
	if err != nil {
		return "", err
	}
	return rep.Session.Name, nil
}

func (r *rig) handed(req Request) string {
	r.t.Helper()
	n, err := r.handOver(req)
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func refusedFor(t *testing.T, err error, words string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), words) {
		t.Fatalf("%v, want %q", err, words)
	}
}

func junction(t *testing.T, link, target string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
}

// TestMCPNeedsAPerson: what an MCP client's session made comes into the project only with a
// person's yes, also after the manager's end (REQ-SBX-016).
func TestMCPNeedsAPerson(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.handed(Request{})
		r.wait(n)
		r.guest(n, "a.txt", "one\nTWO\n")
		id := r.diff(n, false, true)
		for _, req := range []Request{
			{Op: OpApply, All: true}, {Op: OpApply, Paths: []string{"a.txt"}}, {Op: OpApplyReview, Review: id, All: true}, {Op: OpCommits},
		} {
			req.Name = n
			rep, err := r.do(req)
			refusedFor(t, err, "only after a yes at a console; run `hyperbutler sandbox ")
			if req.Op == OpApplyReview && !strings.Contains(err.Error(), "sandbox apply "+n+" --review "+id+" --all`") {
				t.Error(err)
			}
			if !rep.Confirm || rep.About == nil || !rep.About.MCP || req.Op != OpCommits && rep.Review != id {
				t.Errorf("%s: %+v", req.Op, rep)
			}
			if r.read("a.txt") != "one\ntwo\n" {
				t.Fatalf("%s wrote", req.Op)
			}
		}
		r.must(Request{Op: OpStop, Name: n})
		r.m.Close()
		r.reload()
		r.must(Request{Op: OpStart, Name: n})
		id = r.diff(n, false, true)
		_, err := r.do(Request{Op: OpApply, Name: n, All: true})
		refusedFor(t, err, "console")
		r.must(Request{Op: OpApplyReview, Name: n, Review: id, All: true, Confirmed: true})
		if r.read("a.txt") != "one\nTWO\n" {
			t.Error("a confirmed apply wrote nothing")
		}
		// A person's own session asks nothing.
		own := r.run("own")
		r.guest(own, "b.txt", "mine\n")
		r.diff(own, false, true)
		if rep := r.must(Request{Op: OpApply, Name: own, All: true}); rep.Confirm || r.read("b.txt") != "mine\n" {
			t.Errorf("%+v", rep)
		}
	})
}

// TestMCPOriginBeforeTheVM: the record says who made the session before the VM is there, in a way
// that an older manager cannot miss.
func TestMCPOriginBeforeTheVM(t *testing.T) {
	r := newRig(t)
	r.h.booting = make(chan struct{})
	done := make(chan error, 1)
	r.h.program = func(*fakeProcess) int32 { return 0 }
	go func() { _, err := r.handOver(Request{}); done <- err }()
	var b []byte
	for len(b) == 0 {
		select {
		case err := <-done:
			t.Fatalf("no VM was asked for: %v", err)
		case <-time.After(time.Millisecond):
		}
		all, _ := filepath.Glob(filepath.Join(r.state, "*.json"))
		if len(all) == 1 {
			b, _ = os.ReadFile(all[0])
		}
	}
	close(r.h.booting)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"mode":"locked+mcp"`) {
		t.Fatalf("%s", b)
	}
	if _, err := egress.ParseMode("locked+mcp"); err == nil {
		t.Error("an older manager starts it")
	}
	_, id, err := openFolder(r.project)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := ParseRecord(b)
	if err != nil || !rec.MCP || rec.Mode != "locked" || rec.DirID != id || rec.Server != serverA {
		t.Errorf("%+v %v", rec, err)
	}
	// An older manager that saves it drops what it does not know, but not the mode.
	var old map[string]any
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatal(err)
	}
	delete(old, "dirId")
	delete(old, "mcpServer")
	b, _ = json.Marshal(old)
	if rec, err := ParseRecord(b); err != nil || !rec.MCP {
		t.Errorf("%+v %v", rec, err)
	}
}

// TestMCPSeesOnlyItsOwn: no session of the user's, none of a folder that is not listed, and none
// whose folder is another one now.
func TestMCPSeesOnlyItsOwn(t *testing.T) {
	r := newRig(t)
	own := r.run("own")
	n := r.handed(Request{})
	other := t.TempDir()
	there := filepath.Join(t.TempDir(), "link")
	junction(t, there, r.project)
	see := func(name string, c *Caller, want bool) {
		t.Helper()
		listed := slices.ContainsFunc(r.must(Request{Op: OpList, MCP: c}).Sessions, func(i Info) bool { return i.Name == name })
		if listed != want {
			t.Errorf("%s with %v is listed: %v", name, c.Folders, listed)
		}
		for _, op := range clientOps {
			if op == OpList || op == OpTaskRun {
				continue
			}
			_, err := r.do(Request{Op: op, Name: name, Argv: []string{"agent"}, MCP: c})
			if hidden := err != nil && err.Error() == "no such session: "+name; hidden == want {
				t.Errorf("%s of %s with %v: %v", op, name, c.Folders, err)
			}
		}
	}
	see(n, r.caller(serverA), true)
	see(n, r.caller(serverB), true) // the client was restarted
	see(n, &Caller{Server: serverA, Folders: []string{there}}, true)
	see(n, &Caller{Server: serverA, Folders: []string{other}}, false)
	see(n, &Caller{Server: serverA, Folders: []string{filepath.Dir(r.project)}}, false)
	see(n, &Caller{Server: serverA}, false)
	see(own, r.caller(serverA), false)
	see("none", r.caller(serverA), false)

	// Another folder in the project's place: a diff would compare with that one.
	if err := os.Rename(r.project, r.project+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(r.project, 0o755); err != nil {
		t.Fatal(err)
	}
	see(n, r.caller(serverA), false)
	see(n, &Caller{Server: serverA, Folders: []string{r.project + "-moved"}}, false)
}

// TestMCPRefused: what a client may not ask for, whatever `hyperbutler mcp` let through.
func TestMCPRefused(t *testing.T) {
	r := newRig(t)
	n := r.handed(Request{})
	r.guest(n, "a.txt", "changed\n")
	for _, op := range []Op{OpRun, OpStart, OpStop, OpRemove, OpApply, OpApplyReview, OpPrinted, OpCommits, OpAllow, OpBlocked, OpTerm, OpQuit, OpQuitIfIdle, OpTaskList, "nonsense"} {
		_, err := r.do(Request{Op: op, Name: n, MCP: r.caller(serverA), Dir: r.project, All: true, Discard: true, Confirmed: true, Allow: []string{"evil.example"}})
		refusedFor(t, err, "an MCP client may not ask for")
	}
	inside := filepath.Join(r.project, "sub")
	r.write("sub/x.txt", "x")
	link := filepath.Join(t.TempDir(), "link")
	junction(t, link, t.TempDir())
	odd := `\\?\` + filepath.Join(t.TempDir(), "odd.") // without the prefix it is "odd", another folder
	if err := os.Mkdir(odd, 0o700); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(odd) }()
	for name, tc := range map[string]struct {
		req   Request
		words string
	}{
		"open":         {Request{Mode: "open"}, "may not choose"},
		"a name":       {Request{Name: "own"}, "may not choose"},
		"a secret":     {Request{Include: []string{".env"}}, "may not choose"},
		"too large":    {Request{LargeOK: true}, "may not choose"},
		"in a job":     {Request{AcceptJobBound: true}, "may not choose"},
		"no server":    {Request{MCP: &Caller{Folders: []string{r.project}}}, "no server ID"},
		"below":        {Request{Dir: inside}, "not one of those"},
		"above":        {Request{Dir: filepath.Dir(r.project)}, "not one of those"},
		"a dotted one": {Request{Dir: r.project + `\..`}, "not one of those"},
		// Not opened: Windows would sign in to that server.
		"a share":     {Request{Dir: `\\127.0.0.1\share`}, "not one of those"},
		"a junction":  {Request{Dir: link}, "not one of those"},
		"no own name": {Request{Dir: odd, MCP: &Caller{Server: serverA, Folders: []string{odd}}}, "by its own name"},
		"a file":      {Request{Dir: filepath.Join(r.project, "a.txt"), MCP: &Caller{Server: serverA, Folders: []string{filepath.Join(r.project, "a.txt")}}}, "not a folder"},
	} {
		if _, err := r.handOver(tc.req); err == nil || !strings.Contains(err.Error(), tc.words) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if r.read("a.txt") != "one\ntwo\n" || len(r.must(Request{Op: OpList}).Sessions) != 1 {
		t.Error("something happened")
	}
}

// TestMCPTakesTheListedFolder: Go folds more letters than Windows does. The Kelvin sign is a k to
// one and not to the other, so the folder that is opened is the listed one.
func TestMCPTakesTheListedFolder(t *testing.T) {
	r := newRig(t)
	top := t.TempDir()
	mine, other := filepath.Join(top, "work"), filepath.Join(top, "wor\u212a")
	for _, d := range []string{mine, other} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "private.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := r.handOver(Request{Dir: other, MCP: &Caller{Server: serverA, Folders: []string{mine}}})
	if err != nil {
		return // refused is as good
	}
	s, err := r.m.find(n)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(s.rec.Dir) != "work" {
		t.Errorf("took %+q", s.rec.Dir)
	}
	if _, err := os.Stat(filepath.Join(r.vm(n).dir, "private.txt")); err == nil {
		t.Error("the session has a file of another folder")
	}
}

// TestMCPOverThePipe: Serve answers a diff and a terminal without Handle, so it asks who the caller
// is on its own.
func TestMCPOverThePipe(t *testing.T) {
	r := newRig(t)
	own := r.run("own")
	n := r.handed(Request{})
	for _, name := range []string{own, n} {
		r.guest(name, "a.txt", "changed\n")
	}
	ask := func(req Request) Reply {
		t.Helper()
		a, b := net.Pipe()
		done := make(chan struct{})
		go func() { r.m.Serve(context.Background(), b); close(done) }()
		defer func() { _ = a.Close(); <-done }()
		_ = a.SetDeadline(time.Now().Add(20 * time.Second))
		enc, dec := json.NewEncoder(a), json.NewDecoder(a)
		var rep Reply
		if err := enc.Encode(req); err != nil {
			t.Fatal(err)
		}
		if err := dec.Decode(&rep); err != nil {
			t.Fatal(err)
		}
		if req.Op == OpDiff && rep.Error == "" {
			// What a person's diff says once it is printed. The answer does not matter.
			if enc.Encode(Request{Op: OpPrinted, Name: req.Name, Console: true, Review: strings.Repeat("0", 64)}) == nil {
				var said Reply
				_ = dec.Decode(&said)
			}
		}
		return rep
	}
	if rep := ask(Request{Op: OpDiff, Name: own, MCP: r.caller(serverA)}); !strings.Contains(rep.Error, ErrNoSession.Error()) || len(rep.Items) != 0 {
		t.Errorf("the user's session: %+v", rep)
	}
	if rep := ask(Request{Op: OpDiff, Name: n, MCP: r.caller(serverA)}); rep.Error != "" || rep.Review != "" || len(rep.Items) != 1 {
		t.Errorf("its own session: %+v", rep)
	}
	s, err := r.m.find(n)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.toApply(&Request{Op: OpApply, Name: n, All: true}); err == nil {
		t.Error("a client's diff became the review that an apply writes")
	}
	if rep := ask(Request{Op: OpTerm, Name: n, MCP: r.caller(serverA)}); !strings.Contains(rep.Error, "an MCP client may not ask for") {
		t.Errorf("a terminal: %+v", rep)
	}
}

// TestMCPRoom: two of the four sessions, and no names of the user's.
func TestMCPRoom(t *testing.T) {
	r := newRig(t)
	r.handed(Request{})
	r.handed(Request{MCP: r.caller(serverB)})
	_, err := r.handOver(Request{})
	refusedFor(t, err, "MCP clients have 2 sessions already")
	r.run("own-a")
	r.run("own-b")

	r = newRig(t)
	for _, n := range []string{"own-a", "own-b", "own-c", "own-d"} {
		r.run(n)
	}
	_, err = r.handOver(Request{})
	if refusedFor(t, err, "the user has 4 sessions already"); strings.Contains(err.Error(), "own") {
		t.Error(err)
	}
}

// TestMCPChangesAreNoReview: a client's look at the changes neither permits an apply nor changes
// what one writes.
func TestMCPChangesAreNoReview(t *testing.T) {
	r := newRig(t)
	n := r.handed(Request{})
	look := func(stat bool, paths ...string) Reply {
		t.Helper()
		rep := r.must(Request{Op: OpDiff, Name: n, StatOnly: stat, Paths: paths, Console: true, MCP: r.caller(serverA)})
		if rep.Review != "" {
			t.Errorf("a review: %s", rep.Review)
		}
		return rep
	}
	r.guest(n, "a.txt", "one\nREAD\n")
	r.guest(n, "new.txt", "new\n")
	if rep := look(true); len(rep.Items) != 2 || rep.Items[0].Text+rep.Items[1].Text != "" {
		t.Errorf("%+v", rep.Items)
	}
	if rep := look(false, "a.txt"); len(rep.Items) != 1 || !strings.Contains(rep.Items[0].Text, "+READ") {
		t.Errorf("%+v", rep.Items)
	}
	_, err := r.do(Request{Op: OpApply, Name: n, All: true, Confirmed: true})
	refusedFor(t, err, "nothing was reviewed")
	r.diff(n, false, true)
	r.guest(n, "a.txt", "one\nLATER\n")
	look(false)
	look(true)
	r.must(Request{Op: OpApply, Name: n, All: true, Confirmed: true})
	if r.read("a.txt") != "one\nREAD\n" {
		t.Errorf("wrote %q", r.read("a.txt"))
	}
}

// TestMCPChangesShowOnlyTheCopy: what a client reads never has what the session was not given.
func TestMCPChangesShowOnlyTheCopy(t *testing.T) {
	r := newRig(t)
	r.write(".env", "TOKEN=left-out\n")
	n := r.handed(Request{})
	r.write("a.txt", "one\nwritten here later\n")
	look := func() Reply {
		t.Helper()
		rep := r.must(Request{Op: OpDiff, Name: n, MCP: r.caller(serverA)})
		if s := fmt.Sprintf("%+v", rep.Items); strings.Contains(s, "left-out") || strings.Contains(s, "later") {
			t.Fatal(s)
		}
		return rep
	}
	r.guest(n, ".env", "TOKEN=guess\n")
	r.guest(n, "a.txt", "one\nTWO\n")
	r.guest(n, "b.txt", "KEEP\n")
	rep := look()
	if i := item(rep, ".env"); i == nil || !strings.Contains(i.Text, "+TOKEN=guess") {
		t.Errorf("%+v", i)
	}
	if i := item(rep, "a.txt"); i == nil || !i.Conflict || i.Text != "" || !i.Unshown {
		t.Errorf("%+v", i)
	}
	if i := item(rep, "b.txt"); i == nil || !strings.Contains(i.Text, "-keep") {
		t.Errorf("%+v", i)
	}
	// The right guess looks like a wrong one.
	wrong := *item(rep, ".env")
	r.guest(n, ".env", "TOKEN=left-out\n")
	i := item(r.must(Request{Op: OpDiff, Name: n, StatOnly: true, MCP: r.caller(serverA)}), ".env")
	if i == nil || i.Conflict != wrong.Conflict || i.Added != wrong.Added || i.Removed != wrong.Removed {
		t.Errorf("%+v, a wrong guess is %+v", i, wrong)
	}
}

// TestMCPProviders: no flag leads to a model provider, now or later.
func TestMCPProviders(t *testing.T) {
	r := newRig(t)
	n := r.handed(Request{Mode: "dev", Allow: []string{"files.example"}})
	check := func() {
		t.Helper()
		for _, h := range egress.ProviderHosts() {
			if r.asks(n, h) || r.asks(n, "x."+h) {
				t.Errorf("%s is open", h)
			}
			_, err := r.do(Request{Op: OpAllow, Name: n, Allow: []string{h}})
			refusedFor(t, err, "a model provider's")
		}
		if !r.asks(n, "files.example") || !r.asks(n, "registry.npmjs.org") {
			t.Error("the rest is closed")
		}
	}
	check()
	r.must(Request{Op: OpStop, Name: n})
	_, err := r.do(Request{Op: OpAllow, Name: n, Allow: []string{"*.openai.com"}})
	refusedFor(t, err, "a model provider's")
	r.must(Request{Op: OpStart, Name: n})
	check()
	for _, a := range []string{"api.anthropic.com", "API.OpenAI.com:443", "*.anthropic.com", "lan:api.openai.com"} {
		_, err := r.handOver(Request{Allow: []string{a}})
		refusedFor(t, err, "a model provider's")
	}
	n = r.handed(Request{})
	if r.asks(n, "registry.npmjs.org") {
		t.Error("locked is open")
	}
}

// TestMCPShareOneLimit: all sessions of one MCP server count together, and no client gets a new
// count by itself (REQ-SBX-020).
func TestMCPShareOneLimit(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer proxy.Close()
	r := newRig(t)
	r.h.creds.set("work", aKey)
	two := int64(2)
	req := Request{Credentials: []string{"work"}, CredentialRequests: &two, Proxy: proxy.URL}
	a, b := r.handed(req), r.handed(req)
	ga, gb := r.guestSide(a), r.guestSide(b)
	for i, g := range []*guestSide{ga, gb} {
		if code, body := g.post(t, "/v1/messages"); code != http.StatusBadGateway {
			t.Errorf("request %d: %d %s", i, code, body)
		}
	}
	for i, g := range []*guestSide{ga, gb} {
		if code, body := g.post(t, "/v1/messages"); code != http.StatusForbidden || !strings.Contains(body, "has used its 2 model requests") {
			t.Errorf("over the limit in %d: %d %s", i, code, body)
		}
	}
	r.must(Request{Op: OpRemove, Name: a, Discard: true})
	again := r.handed(req)
	if code, _ := r.guestSide(again).post(t, "/v1/messages"); code != http.StatusForbidden {
		t.Errorf("a new session has a new count: %d", code)
	}
	r.must(Request{Op: OpRemove, Name: again, Discard: true})
	// The count goes with the manager, which can end once no session runs.
	r.must(Request{Op: OpStop, Name: b})
	r.m.Close()
	r.reload()
	_, err := r.handOver(req)
	refusedFor(t, err, "the count of its model requests")
	req.MCP = r.caller(serverB)
	if code, _ := r.guestSide(r.handed(req)).post(t, "/v1/messages"); code != http.StatusBadGateway {
		t.Errorf("another server: %d", code)
	}
}

// TestMCPNoTaskInAJob: the client's end would end the task.
func TestMCPNoTaskInAJob(t *testing.T) {
	r := newRig(t)
	n := r.handed(Request{})
	r.h.bound.Store(true)
	_, err := r.handOver(Request{})
	refusedFor(t, err, "an ordinary terminal")
	_, err = r.do(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}, MCP: r.caller(serverA)})
	if refusedFor(t, err, "an ordinary terminal"); strings.Contains(err.Error(), "accept") {
		t.Error(err)
	}
}

// TestMCPNextTask: a client can go on in its session, see what became of it and end it.
func TestMCPNextTask(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.handed(Request{})
		r.wait(n)
		r.h.program = func(*fakeProcess) int32 { return 3 }
		c := r.caller(serverA)
		if rep := r.must(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}, MCP: c}); rep.Task.Task != 2 {
			t.Errorf("%+v", rep.Task)
		}
		r.wait(n)
		rep := r.must(Request{Op: OpTaskRecord, Name: n, WaitMS: 2000, MCP: c})
		if rep.Task.State != task.Exited || *rep.Task.ExitCode != 3 || rep.Facts == nil {
			t.Errorf("%+v", rep)
		}
		if rep := r.must(Request{Op: OpTaskStop, Name: n, MCP: c}); rep.Task.Task != 2 {
			t.Errorf("%+v", rep.Task)
		}
	})
}

// FuzzAdmit: whatever comes with a Caller, only a listed folder is copied and only the client's
// requests go on.
func FuzzAdmit(f *testing.F) {
	project := f.TempDir()
	m := &Manager{sessions: map[string]*sess{}}
	at, _, err := openFolder(project)
	if err != nil {
		f.Fatal(err)
	}
	for _, s := range []string{
		`{"op":"task-run","dir":"DIR","mode":"locked"}`, `{"op":"task-run","dir":"DIR/../x","mode":"dev"}`, `{"op":"task-run","dir":"DIR","mode":"open"}`,
		`{"op":"ls"}`, `{"op":"diff","name":"s"}`, `{"op":"apply","name":"s","confirmed":true}`, `{"op":"task-run","dir":"DIR","mode":"locked","include":[".env"]}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		var req Request
		if json.Unmarshal([]byte(strings.ReplaceAll(s, "DIR", filepath.ToSlash(project))), &req) != nil {
			return
		}
		req.MCP = &Caller{Server: serverA, Folders: []string{project}}
		if m.admit(&req) != nil {
			return
		}
		switch {
		case req.Op == OpList:
		case req.Op == OpTaskRun && req.Dir == at && req.dirID != "" && len(req.Include) == 0 && (req.Mode == "dev" || req.Mode == "locked"):
		default:
			t.Fatalf("%+v", req)
		}
	})
}
