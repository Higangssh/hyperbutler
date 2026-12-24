//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode"

	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/sandbox/review"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/schema"
)

const reviewOne = "3f9a000000000000000000000000000000000000000000000000000000000001"

// work is a session as the manager tells of it.
func work(running bool) *manager.Info {
	return &manager.Info{Name: "work", Dir: `C:\src\my <app>`, Running: running, Kept: true, Mode: "dev", MemoryMB: 2048, Created: taskBegan}
}

const workJSON = `{"name":"work","dir":"C:\\src\\my <app>","running":true,"kept":true,"origin":"cli","mode":"dev","memoryMB":2048,"created":"2026-12-22T05:32:10Z","credentials":[]}`

var stoppedJSON = strings.Replace(workJSON, `"running":true`, `"running":false`, 1)

// one checks that out is one JSON document and nothing else, and returns it without its layout.
func one(t *testing.T, out string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(out)); err != nil || !strings.HasSuffix(out, "\n}\n") {
		t.Fatalf("not one document: %v\n%s", err, out)
	}
	return b.String()
}

// TestSandboxJSON: each command's document, and the same request as without --json.
func TestSandboxJSON(t *testing.T) {
	_, pipe := sandboxHome(t)
	var reply manager.Reply
	f := serveSandbox(t, pipe, func(manager.Request) *manager.Reply { return &reply })
	withTask := *work(true)
	withTask.Task = exited("work", 2, 1)
	for name, tc := range map[string]struct {
		args  string
		reply manager.Reply
		req   manager.Request
		want  string
	}{
		"no sessions": {"ls", manager.Reply{}, manager.Request{Op: manager.OpList}, `{"schema":1,"sessions":[]}`},
		"sessions": {"ls", manager.Reply{Sessions: []manager.Info{*work(true), withTask}}, manager.Request{Op: manager.OpList},
			`{"schema":1,"sessions":[` + workJSON + `,` + strings.TrimSuffix(workJSON, "}") + `,"task":{"session":"work","task":2,"state":"exited","exitCode":1,` +
				`"command":["codex","exec","fix it"],"envNames":[],"started":"2026-12-22T05:32:10Z","ended":"2026-12-22T05:46:12Z","ranSeconds":842,"limitSeconds":14400,` +
				`"outputBytes":0,"outputDropped":0,"outputGap":false}}]}`},
		"start": {"start work", manager.Reply{Session: work(true)}, manager.Request{Op: manager.OpStart, Name: "work"}, `{"schema":1,"session":` + workJSON + `}`},
		"stop": {"stop work", manager.Reply{About: work(false)}, manager.Request{Op: manager.OpStop, Name: "work"},
			`{"schema":1,"session":` + stoppedJSON + `,"removed":false}`},
		"stop an unnamed one": {"stop work --discard", manager.Reply{About: work(false), Removed: true}, manager.Request{Op: manager.OpStop, Name: "work", Discard: true},
			`{"schema":1,"session":` + stoppedJSON + `,"removed":true}`},
		"rm": {"rm work", manager.Reply{About: work(false), Removed: true}, manager.Request{Op: manager.OpRemove, Name: "work"},
			`{"schema":1,"session":` + stoppedJSON + `,"removed":true}`},
		"apply": {"apply work --all --review " + reviewOne, manager.Reply{About: work(true), Outcomes: []manager.Outcome{{Path: "a.txt", Named: "a.txt"}}},
			manager.Request{Op: manager.OpApplyReview, Name: "work", Review: reviewOne, All: true},
			`{"schema":1,"session":` + workJSON + `,"review":"` + reviewOne + `","ok":true,"changes":[{"path":"a.txt","applied":true}]}`},
		"nothing to apply": {"apply work --all --review " + reviewOne, manager.Reply{About: work(true)},
			manager.Request{Op: manager.OpApplyReview, Name: "work", Review: reviewOne, All: true},
			`{"schema":1,"session":` + workJSON + `,"review":"` + reviewOne + `","ok":true,"changes":[]}`},
		"commits": {"commits work --branch b", manager.Reply{About: work(true), Branch: "b", Commit: "c0ffee", Commits: "c0f fix\n", Log: []manager.Commit{{Commit: "c0ffee", Subject: `a\\b & \u202e`}}, LogMore: true},
			manager.Request{Op: manager.OpCommits, Name: "work", Branch: "b"},
			`{"schema":1,"session":` + workJSON + `,"branch":"b","commit":"c0ffee","commits":[{"commit":"c0ffee","subject":"a\\\\b & \\u202e"}],"more":true}`},
		"no commits": {"commits work", manager.Reply{About: work(true), Commits: "no new commits"}, manager.Request{Op: manager.OpCommits, Name: "work"},
			`{"schema":1,"session":` + workJSON + `,"commits":[],"more":false}`},
		"allow": {"allow work pypi.org github.com:22", manager.Reply{About: work(true), Allow: []string{"api.openai.com", "pypi.org", "github.com:22"}},
			manager.Request{Op: manager.OpAllow, Name: "work", Allow: []string{"pypi.org", "github.com:22"}},
			`{"schema":1,"session":` + workJSON + `,"allow":["api.openai.com","pypi.org","github.com:22"]}`},
		"blocked": {"blocked work", manager.Reply{About: work(true), Blocked: []manager.Blocked{{Name: `evil\x1b.com`, Kind: "ech", Count: 3}}, BlockedLost: 7},
			manager.Request{Op: manager.OpBlocked, Name: "work"},
			`{"schema":1,"session":` + workJSON + `,"blocked":[{"name":"evil\\x1b.com","kind":"ech","count":3}],"unlisted":7}`},
		"nothing blocked": {"blocked work", manager.Reply{About: work(true)}, manager.Request{Op: manager.OpBlocked, Name: "work"},
			`{"schema":1,"session":` + workJSON + `,"blocked":[],"unlisted":0}`},
	} {
		t.Run(name, func(t *testing.T) {
			reply = tc.reply
			fields := append([]string{"sandbox"}, strings.Fields(tc.args)...)
			for _, args := range [][]string{append(fields[:len(fields):len(fields)], "--json"), append([]string{"sandbox", fields[1], "--json"}, fields[2:]...)} {
				before := len(f.requests())
				code, out, e := runCLI(t, args...)
				if code != 0 || e != "" {
					t.Fatalf("%q: %d, stderr %q", args, code, e)
				}
				if got := one(t, out); got != tc.want {
					t.Fatalf("%q\n got %s\nwant %s", args, got, tc.want)
				}
				if got := f.requests()[before:]; len(got) != 1 || !reflect.DeepEqual(got[0], tc.req) {
					t.Fatalf("%q: asked %+v", args, got)
				}
			}
		})
	}
}

// TestSandboxJSONErrors: an error is text on standard error with a code, and standard output
// stays empty.
func TestSandboxJSONErrors(t *testing.T) {
	_, pipe := sandboxHome(t)
	f := serveSandbox(t, pipe, func(manager.Request) *manager.Reply { return &manager.Reply{Error: "work: it did not work"} })
	for _, args := range []string{"ls", "start work", "stop work", "rm work", "diff work", "diff work --stat", "apply work --all --review x",
		"commits work", "allow work pypi.org", "blocked work"} {
		if code, out, e := runCLI(t, append(append([]string{"sandbox"}, strings.Fields(args)...), "--json")...); code != 1 || out != "" || !strings.Contains(e, "it did not work") {
			t.Errorf("%s: %d, stdout %q, stderr %q", args, code, out, e)
		}
	}
	before := len(f.requests())
	for _, args := range []string{"ls work", "ls --bogus", "start", "start a b", "stop", "rm", "diff", "diff a b", "diff a --bogus",
		"apply work --all", "apply work --path a", "apply work --review x", "apply work --review= --all", "commits", "commits a b", "allow", "allow work", "allow work pypi.org --bogus",
		"blocked", "blocked a b", "blocked a --bogus"} {
		if code, out, e := runCLI(t, append(append([]string{"sandbox"}, strings.Fields(args)...), "--json")...); code != 2 || out != "" || e == "" {
			t.Errorf("%s: %d, stdout %q, stderr %q", args, code, out, e)
		}
	}
	if got := f.requests()[before:]; len(got) != 0 {
		t.Errorf("a wrong command line reached the manager: %+v", got)
	}
	if code, _, e := runCLI(t, "sandbox", "apply", "work", "--all", "--json"); code != 2 || !strings.Contains(e, "--json needs --review") {
		t.Errorf("%d %q", code, e)
	}
}

// TestSandboxTextStaysTheSame: the commands that took no flags before --json came read their
// arguments as they did.
func TestSandboxTextStaysTheSame(t *testing.T) {
	_, pipe := sandboxHome(t)
	f := serveSandbox(t, pipe, func(req manager.Request) *manager.Reply {
		for _, a := range req.Allow {
			if strings.HasPrefix(a, "-") {
				return &manager.Reply{Error: "no such host"}
			}
		}
		return &manager.Reply{About: work(false), Removed: true}
	})
	for args, want := range map[string]struct {
		code int
		out  string
	}{
		"ls": {0, "no sessions\n"}, "ls more --bogus": {0, "no sessions\n"},
		"blocked --bogus":     {0, "nothing blocked\n"},
		"blocked a b":         {2, ""},
		"allow work pypi.org": {0, ""}, "allow work -h": {1, ""}, "allow work": {2, ""},
		"stop work": {0, ""}, "rm work": {0, ""},
		"apply work --all": {0, ""}, "commits work": {0, "\n"},
	} {
		if code, out, _ := runCLI(t, append([]string{"sandbox"}, strings.Fields(args)...)...); code != want.code || out != want.out {
			t.Errorf("%s: %d %q", args, code, out)
		}
	}
	for _, req := range f.requests() {
		if req.Op == manager.OpAllow && len(req.Allow) != 1 {
			t.Errorf("%+v", req)
		}
	}
}

// diffManager is fakeManager that also notes what was printed when the review was kept.
type diffManager struct {
	fakeManager
	out     *bytes.Buffer
	printed int
}

func (m *diffManager) Do(req *manager.Request, note func(string)) (manager.Reply, error) {
	if req.Op == manager.OpPrinted {
		m.printed = m.out.Len()
	} else if note != nil {
		note("reading the changes")
	}
	return m.fakeManager.Do(req, note)
}

// hostileItems is a review as the manager sends it, of names and text that a session made up.
func hostileItems() []manager.DiffItem {
	const name = "a\x1b[2J\u202e\xff\r\nb\\"
	d := review.TextDiff([]byte("old\n"), []byte("\x1b]0;x\x07\u202e\xc3(\u0085 <script> && \u200d\\n\r\n"))
	return []manager.DiffItem{
		{Path: review.Escape(name), Shown: review.Shorten(name, 200), Kind: "added", Refused: "path not allowed: " + review.Escape(name)},
		{Path: "Makefile", Shown: "Makefile", Kind: "modified", Risk: "build or test runner configuration", Added: d.Added, Removed: d.Removed, Text: d.Text, Conflict: true},
		{Path: "b.bin", Shown: "b.bin", Kind: "added", Binary: true, Unshown: true},
		{Path: "gone.txt", Shown: "gone.txt", Kind: "deleted", Removed: 1, Text: "-x\n"},
	}
}

func TestDiffJSON(t *testing.T) {
	var out, errOut bytes.Buffer
	m := &diffManager{out: &out, fakeManager: fakeManager{diff: manager.Reply{About: work(true), Items: hostileItems(), Review: reviewOne}}}
	if code, err := diffAsJSON(m, "work", false, &out, &errOut); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	// Never a console: a plain apply goes on writing what a person read (REQ-SBX-013).
	if len(m.got) != 2 || m.got[0].StatOnly || m.got[1].Op != manager.OpPrinted || m.got[1].Console || m.got[1].Review != reviewOne {
		t.Fatalf("%+v", m.got)
	}
	// Who has the ID can use it, and has all the rest.
	if m.printed != 0 || !strings.HasSuffix(out.String(), "\n  \"review\": \""+reviewOne+"\"\n}\n") {
		t.Fatalf("%d bytes were out before the review was kept\n%s", m.printed, out.String())
	}
	if errOut.String() != "reading the changes\n" {
		t.Fatalf("stderr %q", errOut.String())
	}
	for _, r := range out.String() {
		if r != '\n' && !unicode.IsPrint(r) || r == unicode.ReplacementChar {
			t.Fatalf("%U in\n%s", r, out.String())
		}
	}
	if !strings.Contains(out.String(), "<script> && ") {
		t.Errorf("not readable:\n%s", out.String())
	}
	var doc schema.SandboxDiff
	if err := json.Unmarshal([]byte(one(t, out.String())), &doc); err != nil {
		t.Fatal(err)
	}
	items := hostileItems()
	want := []schema.SandboxChange{
		{Path: `a\u001b[2J\u202e\xff\u000d\u000ab\\`, Kind: "added", Refused: items[0].Refused},
		{Path: "Makefile", Kind: "modified", Risk: items[1].Risk, Conflict: true, Added: 1, Removed: 1, Whole: true, Text: items[1].Text},
		{Path: "b.bin", Kind: "added", Binary: true},
		{Path: "gone.txt", Kind: "deleted", Removed: 1, Whole: true, Text: "-x\n"},
	}
	if !reflect.DeepEqual(doc.Changes, want) || doc.Session.Name != "work" || doc.Review != reviewOne {
		t.Fatalf("\n got %+v\nwant %+v", doc.Changes, want)
	}
}

func TestDiffJSONEmptyAndStat(t *testing.T) {
	for name, tc := range map[string]struct {
		stat bool
		r    manager.Reply
		want string
		asks int
	}{
		"no changes":   {false, manager.Reply{Review: reviewOne}, `{"schema":1,"session":` + workJSON + `,"changes":[],"review":"` + reviewOne + `"}`, 2},
		"--stat, none": {true, manager.Reply{}, `{"schema":1,"session":` + workJSON + `,"changes":[]}`, 1},
		"--stat": {true, manager.Reply{Items: []manager.DiffItem{{Path: "a", Kind: "added", Added: 2}}},
			`{"schema":1,"session":` + workJSON + `,"changes":[{"path":"a","kind":"added","conflict":false,"binary":false,"added":2,"removed":0,"whole":false}]}`, 1},
	} {
		tc.r.About = work(true)
		m := &fakeManager{diff: tc.r}
		var out, errOut bytes.Buffer
		code, err := diffAsJSON(m, "work", tc.stat, &out, &errOut)
		if code != 0 || err != nil || len(m.got) != tc.asks || m.got[0].StatOnly != tc.stat || errOut.Len() != 0 {
			t.Fatalf("%s: %d %v %+v %q", name, code, err, m.got, errOut.String())
		}
		if got := one(t, out.String()); got != tc.want {
			t.Errorf("%s\n got %s\nwant %s", name, got, tc.want)
		}
	}
}

// TestDiffJSONNotKept: a review that the manager did not keep has no document, and an output
// that ends early shows no ID.
func TestDiffJSONNotKept(t *testing.T) {
	reply := manager.Reply{About: work(true), Items: hostileItems(), Review: reviewOne}
	var out, errOut bytes.Buffer
	m := &fakeManager{diff: reply, printed: manager.Reply{Error: "work stopped"}, printedErr: errors.New("work stopped")}
	if code, err := diffAsJSON(m, "work", false, &out, &errOut); code != 1 || err == nil || out.Len() != 0 {
		t.Fatalf("%d %v %q", code, err, out.String())
	}
	if code, err := diffAsJSON(&fakeManager{diff: reply}, "work", false, &failingWriter{after: 100}, &errOut); code != 1 || err == nil {
		t.Fatalf("no error although the output ended: %d %v", code, err)
	}
}

// TestDiffJSONThroughThePipe: as large as a review gets, and then some.
func TestDiffJSONThroughThePipe(t *testing.T) {
	_, pipe := sandboxHome(t)
	text := strings.Repeat("+<a> \\\\ \\u202e \u00e9\u4e16\n", 1<<20)
	f := serveSandbox(t, pipe, func(req manager.Request) *manager.Reply {
		if req.Op == manager.OpPrinted {
			return &manager.Reply{}
		}
		return &manager.Reply{About: work(true), Items: []manager.DiffItem{{Path: "big.txt", Shown: "big.txt", Kind: "added", Added: 1 << 20, Text: text}}, Review: reviewOne}
	})
	code, out, e := runCLI(t, "sandbox", "diff", "work", "--json")
	if code != 0 || e != "" {
		t.Fatal(code, e)
	}
	var doc schema.SandboxDiff
	d := json.NewDecoder(strings.NewReader(out))
	d.DisallowUnknownFields()
	if err := d.Decode(&doc); err != nil || d.More() || len(doc.Changes) != 1 || doc.Changes[0].Text != text || doc.Review != reviewOne {
		t.Fatalf("%v: %d bytes, %d changes", err, len(out), len(doc.Changes))
	}
	if got := f.requests(); len(got) != 2 || got[1].Console || got[1].Review != reviewOne {
		t.Fatalf("%+v", got[1:])
	}
}

// TestApplyJSONNamesEachOutcome: code 1 with a document when a change was not applied, also if
// the manager then failed.
func TestApplyJSONNamesEachOutcome(t *testing.T) {
	_, pipe := sandboxHome(t)
	var reply manager.Reply
	serveSandbox(t, pipe, func(manager.Request) *manager.Reply { return &reply })
	long := strings.Repeat("d/", 150) + "x"
	partial := []manager.Outcome{
		{Path: "Makefile", Named: "Makefile", Error: "not applied: it can run code", Reason: manager.ReasonRisk},
		{Path: review.Shorten(long, 200), Named: long, Error: "changed on this computer", Reason: manager.ReasonConflict},
		{Path: `no\\such\u202e`, Named: "no\\such\u202e", Error: "not in this review", Reason: manager.ReasonNotInReview},
		{Path: "a.txt", Named: "a.txt"},
	}
	for name, tc := range map[string]struct {
		reply manager.Reply
		code  int
		ok    bool
		says  string
	}{
		"all":                       {manager.Reply{Outcomes: partial[3:]}, 0, true, ""},
		"some":                      {manager.Reply{Outcomes: partial}, 1, false, ""},
		"written, but not recorded": {manager.Reply{Outcomes: partial[3:], Error: "save the record: disk full"}, 1, false, "disk full"},
	} {
		t.Run(name, func(t *testing.T) {
			reply = tc.reply
			reply.About = work(true)
			code, out, e := runCLI(t, "sandbox", "apply", "work", "--review", reviewOne, "--all", "--json")
			if code != tc.code || !strings.Contains(e, tc.says) || (e != "") != (tc.says != "") {
				t.Fatalf("%d %q", code, e)
			}
			if strings.ContainsRune(out, '\u202e') {
				t.Fatalf("%s", out)
			}
			var doc schema.SandboxApply
			if err := json.Unmarshal([]byte(one(t, out)), &doc); err != nil || doc.OK != tc.ok || doc.Review != reviewOne || len(doc.Changes) != len(reply.Outcomes) {
				t.Fatalf("%v\n%s", err, out)
			}
			for i, o := range reply.Outcomes {
				if want := (schema.SandboxApplied{Path: o.Named, Applied: o.Error == "", Reason: string(o.Reason), Error: o.Error}); doc.Changes[i] != want {
					t.Errorf("got %+v, want %+v", doc.Changes[i], want)
				}
			}
		})
	}
}

// TestSandboxJSONWithTheRealManager: a kept session that does not run.
func TestSandboxJSONWithTheRealManager(t *testing.T) {
	dir, pipe := sandboxHome(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j, err := json.Marshal(manager.Record{Name: "work", Slot: 1, Dir: `C:\src\my <app>`, Kept: true, Mode: "dev", CPUs: 2, MemoryMB: 2048, Created: taskBegan})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "work.json"), j, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := task.NewStore(dir).Save(exited("work", 1, 0)); err != nil {
		t.Fatal(err)
	}
	ready, ended := make(chan struct{}), make(chan error, 1)
	go func() {
		ended <- manager.Run(context.Background(), pipe, idleHost{}, dir, slog.New(slog.DiscardHandler), func(*manager.Manager) { close(ready) })
	}()
	<-ready
	for args, code := range map[string]int{
		"ls": 0, "blocked work": 0, "allow work pypi.org": 0, "stop work": 0,
		"allow work http://x": 1, "diff work": 1, "commits work": 1, "apply work --all --review x": 1, "rm work": 1, "blocked other": 1,
	} {
		got, out, e := runCLI(t, append(append([]string{"sandbox"}, strings.Fields(args)...), "--json")...)
		if got != code || (out == "") != (code == 1) || (e == "") != (code == 0) {
			t.Errorf("%s: %d, stdout %q, stderr %q", args, got, out, e)
			continue
		}
		if code == 0 && !strings.Contains(one(t, out), strings.TrimSuffix(stoppedJSON, "}")+`,"task":{"session":"work","task":1,`) {
			t.Errorf("%s: %s", args, out)
		}
	}
	if code, out, _ := runCLI(t, "sandbox", "allow", "work", "github.com:22", "--json"); code != 0 || !strings.HasSuffix(one(t, out), `"allow":["pypi.org","github.com:22"]}`) {
		t.Errorf("%d %s", code, out)
	}
	if code, _, e := runCLI(t, "sandbox", "quit"); code != 0 {
		t.Fatal(e)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

// TestDocsSaveJSONAsItIs: the > of Windows PowerShell saves a program's output as UTF-16, which
// JSON readers refuse, so no example has it on a document.
func TestDocsSaveJSONAsItIs(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "docs", "*.md"))
	if err != nil || len(files) == 0 {
		t.Fatal(err, len(files))
	}
	for _, file := range append(files, filepath.Join("..", "..", "README.md")) {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i, block := range strings.Split(string(b), "```") {
			if i%2 == 0 || !strings.HasPrefix(block, "powershell\n") {
				continue
			}
			for _, line := range strings.Split(block, "\n") {
				if _, after, ok := strings.Cut(line, "--json"); ok && strings.Contains(after, ">") && !strings.HasPrefix(line, `cmd /c "`) {
					t.Errorf("%s: %s", filepath.Base(file), line)
				}
			}
		}
	}
}

// TestDocsHaveEachReason: scripts match on these words.
func TestDocsHaveEachReason(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "research", "settings.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, table, _ := strings.Cut(string(doc), "| `reason` | Meaning |")
	table, _, _ = strings.Cut(table, "`sandbox commits`")
	for _, r := range []string{"refused", "already-applied", "stale", "risk", "not-shown", "not-in-review", "conflict", "collision", "failed"} {
		if !strings.Contains(table, "`"+r+"`") {
			t.Errorf("no %s", r)
		}
	}
}
