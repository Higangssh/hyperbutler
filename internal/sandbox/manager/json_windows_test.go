//go:build windows

package manager

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/review"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

// TestReplySaysWhichSession: a document names the session, and stop says whether it is gone.
func TestReplySaysWhichSession(t *testing.T) {
	r := newRig(t)
	r.run("work")
	for _, req := range []Request{
		{Op: OpDiff, Console: true}, {Op: OpDiff, StatOnly: true}, {Op: OpApply, All: true}, {Op: OpBlocked}, {Op: OpStop}, {Op: OpBlocked}, {Op: OpStart},
		{Op: OpRemove}, {Op: OpRun, Dir: r.project, Mode: "dev"}, {Op: OpAllow, Allow: []string{"pypi.org"}}, {Op: OpAllow, Allow: []string{"Example.com:22"}}, {Op: OpStop},
	} {
		req.Name = "work"
		rep := r.must(req)
		switch req.Op {
		case OpStart, OpRun:
			if rep.About != nil || rep.Session == nil || !rep.Session.Running {
				t.Errorf("%s: %+v", req.Op, rep)
			}
			continue
		case OpAllow:
			if want := []string{"pypi.org", "Example.com:22"}; !slices.Equal(rep.Allow, want[:len(rep.Allow)]) || rep.Allow[len(rep.Allow)-1] != req.Allow[0] {
				t.Errorf("%q", rep.Allow)
			}
		}
		// An older client prints that Session has started.
		if rep.Session != nil || rep.About == nil || rep.About.Name != "work" || rep.About.Dir != r.project {
			t.Fatalf("%s: %+v", req.Op, rep)
		}
		ended := req.Op == OpStop || req.Op == OpRemove
		if gone := ended && !rep.About.Kept || req.Op == OpRemove; rep.Removed != gone || ended && rep.About.Running {
			t.Errorf("%s: removed %v, %+v", req.Op, rep.Removed, rep.About)
		}
	}
	if ls := r.must(Request{Op: OpList}); len(ls.Sessions) != 0 {
		t.Fatalf("%+v", ls.Sessions)
	}
}

// TestOutcomeReasons: a script can tell why a change was not applied, and which one, without
// reading the words.
func TestOutcomeReasons(t *testing.T) {
	r := newRig(t)
	n := r.run("work")
	long := strings.Repeat("a-long-directory-name/", 11) + "x.txt"
	const mixed = "p\u0430th.txt" // with a Cyrillic letter
	r.guest(n, "a.txt", "A\n")
	r.guest(n, "Makefile", "all:\n")
	r.guest(n, "bin.dat", "\x00\x01")
	r.guest(n, "new.txt", "new\n")
	r.guest(n, mixed, "x")
	r.guest(n, long, "\x00")
	id := r.diff(n, false, false)
	r.write("new.txt", "mine\n")
	apply := func(req Request) map[string]Reason {
		req.Op, req.Name, req.Review = OpApplyReview, n, id
		got := map[string]Reason{}
		for _, o := range r.must(req).Outcomes {
			if (o.Error == "") != (o.Reason == "") {
				t.Errorf("%+v", o)
			}
			got[o.Named] = o.Reason
		}
		return got
	}
	for _, tc := range []struct {
		req  Request
		want map[string]Reason
	}{
		{Request{All: true}, map[string]Reason{"a.txt": "", "Makefile": ReasonRisk, "bin.dat": ReasonNotShown, long: ReasonNotShown, "new.txt": ReasonConflict}},
		{Request{Paths: []string{"a.txt", "none", `x\y`, mixed, "bin.dat", long, "none"}}, map[string]Reason{
			"a.txt": ReasonApplied, "none": ReasonNotInReview, `x\y`: ReasonNotInReview, mixed: ReasonRefused, "bin.dat": "", long: ""}},
	} {
		if got := apply(tc.req); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%+v\n got %v\nwant %v", tc.req, got, tc.want)
		}
	}
	r.guest(n, "a.txt", "B\n")
	id = r.diff(n, false, false)
	r.guest(n, "a.txt", "C\n")
	r.diff(n, false, true)
	r.must(Request{Op: OpApply, Name: n, Paths: []string{"a.txt"}})
	if got := apply(Request{Paths: []string{"a.txt"}}); got["a.txt"] != ReasonStale {
		t.Errorf("%v", got)
	}
	// In the order asked, so that a document is the same each time.
	rep := r.must(Request{Op: OpApplyReview, Name: n, Review: id, Paths: []string{"z", "y", "x", "w", "v"}})
	order := ""
	for _, o := range rep.Outcomes {
		order += o.Named
	}
	if order != "zyxwv" {
		t.Errorf("%s", order)
	}
}

// TestCollisionIsNoFailedWrite: names that Windows takes for one have their own reason, since
// another try does not help.
func TestCollisionIsNoFailedWrite(t *testing.T) {
	r := newRig(t)
	r.write("case.txt", "old\n")
	n := r.run("work")
	// The session changes the case of a name and the text: a change to each of two names.
	dir := r.vm(n).dir
	if err := os.Rename(filepath.Join(dir, "case.txt"), filepath.Join(dir, "Case.txt")); err != nil {
		t.Fatal(err)
	}
	r.guest(n, "Case.txt", "new\n")
	// Meanwhile somebody here makes a file that differs from the session's in case.
	r.guest(n, "here.txt", "theirs\n")
	r.write("Here.txt", "mine\n")
	id := r.diff(n, false, false)
	want := map[string]Reason{"case.txt": ReasonCollision, "Case.txt": ReasonCollision, "here.txt": ReasonCollision}
	for _, req := range []Request{{All: true}, {Paths: []string{"case.txt", "Case.txt", "here.txt"}}} {
		req.Op, req.Name, req.Review = OpApplyReview, n, id
		got := map[string]Reason{}
		for _, o := range r.must(req).Outcomes {
			got[o.Named] = o.Reason
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	if a, b := r.read("case.txt"), r.read("Here.txt"); a != "old\n" || b != "mine\n" {
		t.Errorf("wrote %q and %q", a, b)
	}
}

// TestNeedsANewerManager: a client that needs more than the manager says does not ask it.
func TestNeedsANewerManager(t *testing.T) {
	mine, theirs := net.Pipe()
	defer func() { _, _ = mine.Close(), theirs.Close() }()
	c := &Client{c: mine, br: bufio.NewReader(mine), protocol: 1, busy: []string{"fix"}}
	for _, req := range []*Request{{Op: OpStop, Needs: 2}, {Op: OpApplyReview, Needs: 2}} {
		if _, err := c.Do(req, nil); err == nil || !strings.Contains(err.Error(), "--json, only without it") || !strings.Contains(err.Error(), "first: fix") {
			t.Errorf("%s: %v", req.Op, err)
		}
	}
	c.protocol = 3
	if _, err := c.Do(&Request{Op: OpRun, Needs: NeedsCredentials}, nil); err == nil || !strings.Contains(err.Error(), "does not know credentials") {
		t.Errorf("%v", err)
	}
	// Such a manager would take an MCP client's request for the user's own (REQ-SBX-016). Nothing
	// reads the other end, so a request that is sent makes this time out.
	_ = mine.SetDeadline(time.Now().Add(5 * time.Second))
	for _, p := range []int{0, 1, 4} {
		c.protocol = p
		for _, op := range clientOps {
			if _, err := c.Do(&Request{Op: op, MCP: &Caller{Server: serverA}}, nil); err == nil || !strings.Contains(err.Error(), "does not know") {
				t.Errorf("protocol %d, %s: %v", p, op, err)
			}
		}
	}
	c.protocol = 0
	if _, err := c.Do(&Request{Op: OpApplyReview, Needs: 2}, nil); err == nil || !strings.Contains(err.Error(), "does not know this command") {
		t.Errorf("%v", err)
	}
}

// TestCommitsList: the commits come with their whole names and with subjects that cannot pass
// for anything else, and the text is what it was.
func TestCommitsList(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	r := newRig(t)
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=a", "-c", "user.email=a@example.com", "-c", "commit.gpgsign=false", "-c", "i18n.commitEncoding=UTF-8"}, args...)...)
		cmd.Env = append(gitEnv(), "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	n := r.run("work") // before there is a history, which the fake guest does not take
	s, err := r.m.find(n)
	if err != nil {
		t.Fatal(err)
	}
	s.rec.Git = true
	git(r.project, "init", "-q")
	git(r.project, "add", ".")
	git(r.project, "commit", "-q", "-m", "first")
	guest := filepath.Join(t.TempDir(), "guest")
	git(r.project, "clone", "-q", "--no-hardlinks", r.project, guest)

	send := func(subjects ...string) {
		t.Helper()
		for _, m := range subjects {
			git(guest, "commit", "-q", "--allow-empty", "-m", m)
		}
		f := filepath.Join(t.TempDir(), "b")
		git(guest, "bundle", "create", "-q", f, "HEAD")
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		r.h.vms[s.rec.Slot].bundle = b
	}
	if rep := r.must(Request{Op: OpCommits, Name: n}); rep.Branch != "" || rep.Commit != "" || rep.Log != nil || rep.LogMore || rep.Commits != "no new commits" {
		t.Fatalf("%+v", rep)
	}
	subjects := []string{"fix \u202e\x1b[2J\\ <b>", strings.Repeat("0", 40) + " a commit", "two\nlines"}
	send(subjects...)
	// A task that has ended, as an earlier manager left it.
	done := &taskRun{m: r.m, s: s, rec: task.Record{Session: n, Task: 1, State: task.Exited}, ended: isOver(), whole: isOver()}
	done.quit, done.hurry = context.WithCancel(context.Background())
	s.tasks.add(done)
	rep := r.must(Request{Op: OpCommits, Name: n})
	if f := r.facts(n, 1).Fetches; len(f) != 1 || f[0].Branch != "sandbox/work" || f[0].Commit != rep.Commit || f[0].At.IsZero() {
		t.Fatalf("%+v", f)
	}
	if rep.Branch != "sandbox/work" || rep.Commit != git(guest, "rev-parse", "HEAD") || rep.LogMore || len(rep.Log) != 3 || rep.About == nil {
		t.Fatalf("%+v", rep)
	}
	var text strings.Builder
	for i, c := range rep.Log {
		if want := review.Escape(strings.ReplaceAll(subjects[2-i], "\n", " ")); c.Subject != want || c.Commit != git(guest, "rev-parse", fmt.Sprintf("HEAD~%d", i)) {
			t.Errorf("%d: %+v, want %q", i, c, want)
		}
		fmt.Fprintf(&text, "%s %s\n", git(r.project, "rev-parse", "--short", c.Commit), c.Subject)
	}
	if rep.Commits != text.String() {
		t.Errorf("got %q, want %q", rep.Commits, text.String())
	}
	var many []string
	for i := range maxLog - 3 {
		many = append(many, fmt.Sprint("number ", i))
	}
	send(many...)
	if rep := r.must(Request{Op: OpCommits, Name: n}); len(rep.Log) != maxLog || rep.LogMore || strings.Count(rep.Commits, "\n") != maxLog {
		t.Fatalf("%d commits, more %v", len(rep.Log), rep.LogMore)
	}
	send("one more")
	if rep := r.must(Request{Op: OpCommits, Name: n}); len(rep.Log) != maxLog || !rep.LogMore || strings.Count(rep.Commits, "\n") != maxLog || rep.Log[0].Subject != "one more" {
		t.Fatalf("%d commits, more %v", len(rep.Log), rep.LogMore)
	}
	// Commits that the project's own branch has got meanwhile are not listed, and that is all.
	git(r.project, "merge", "-q", "--ff-only", "sandbox/work")
	if rep := r.must(Request{Op: OpCommits, Name: n, Branch: "again"}); rep.Branch != "again" || rep.Commit == "" || len(rep.Log) != 0 || rep.LogMore || rep.Commits != "\n" {
		t.Fatalf("%+v", rep)
	}
}

func isOver() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// FuzzReadLog: the subjects are the session's. The text is what it was before the commits were
// read from it: each line without the whole name, escaped.
func FuzzReadLog(f *testing.F) {
	id := strings.Repeat("0123456789", 4)
	f.Add("0123456 " + id + " fix\n0123456 " + id + " \n")
	f.Add("")
	f.Add("\n\n")
	f.Add("gpg: Good signature\n0123456 " + id + " a\x1b\\\u202e\xff\r\n")
	f.Add("fffffff " + id + " a\n" + strings.Repeat("0 "+id+" "+id+"\n", maxLog+2))
	f.Fuzz(func(t *testing.T, out string) {
		text, commits, more := readLog(out)
		if len(commits) > maxLog || more && len(commits) != maxLog {
			t.Fatalf("%d commits, more %v", len(commits), more)
		}
		lines := strings.SplitAfter(text, "\n")
		if lines[len(lines)-1] != "" {
			t.Fatalf("%q", text)
		}
		i := 0
		in := strings.Split(out, "\n")
		for n, line := range lines[:len(lines)-1] {
			line = strings.TrimSuffix(line, "\n")
			if line == review.Escape(in[n]) {
				continue // no commit
			}
			c := commits[i]
			i++
			short, _, _ := strings.Cut(line, " ")
			if len(c.Commit) != 40 && len(c.Commit) != 64 || !strings.HasPrefix(c.Commit, short) || line != short+" "+c.Subject || review.Escape(short+" "+c.Commit)+" "+c.Subject != review.Escape(in[n]) {
				t.Fatalf("%q from %q: %+v", line, in[n], c)
			}
		}
		if i != len(commits) || bytes.ContainsAny([]byte(strings.ReplaceAll(text, "\n", "")), "\x00\x1b\r\x7f") {
			t.Fatalf("%q: %+v", text, commits)
		}
	})
}
