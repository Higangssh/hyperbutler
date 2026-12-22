package main

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
)

type failingWriter struct{ after int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.after -= len(p); w.after < 0 {
		return 0, errors.New("the pipe is being closed")
	}
	return len(p), nil
}

// TestPrintDiffReportsAFailedWrite: sandboxDiff tells the manager to keep the review only
// after printDiff succeeded.
func TestPrintDiffReportsAFailedWrite(t *testing.T) {
	items := []manager.DiffItem{
		{Path: "a.txt", Shown: "a.txt", Kind: "modified", Added: 1, Text: strings.Repeat("+x\n", 10000)},
		{Path: "b.bin", Shown: "b.bin", Kind: "added", Binary: true, Unshown: true},
	}
	var out bytes.Buffer
	if err := printDiff(&out, items); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "`--path b.bin` takes it") {
		t.Fatalf("%s", out.String()[out.Len()-200:])
	}
	for _, after := range []int{0, 5000, out.Len() - 1} {
		if err := printDiff(&failingWriter{after: after}, items); err == nil {
			t.Errorf("no error although the output ended after %d bytes", after)
		}
	}
	if err := printDiff(&failingWriter{}, nil); err == nil {
		t.Error("no error for an unprinted `no changes`")
	}
}

// fakeManager answers a diff and what follows it.
type fakeManager struct {
	diff, printed manager.Reply
	diffErr       error
	printedErr    error
	got           []manager.Request
}

func (m *fakeManager) Do(req *manager.Request, _ func(string)) (manager.Reply, error) {
	m.got = append(m.got, *req)
	if req.Op == manager.OpPrinted {
		return m.printed, m.printedErr
	}
	return m.diff, m.diffErr
}

// TestDiffSaysWhereItWasPrinted: the manager learns whether a console took the diff, and the
// ID goes to standard error only once the manager keeps the review (REQ-SBX-013).
func TestDiffSaysWhereItWasPrinted(t *testing.T) {
	id := strings.Repeat("ab", 32)
	items := []manager.DiffItem{{Path: "a.txt", Shown: "a.txt", Kind: "added", Added: 1, Text: "+x\n"}}
	for _, console := range []bool{true, false} {
		m := &fakeManager{diff: manager.Reply{Items: items, Review: id}}
		var out, errOut bytes.Buffer
		if code, err := showDiff(m, "work", false, console, &out, &errOut); code != 0 || err != nil {
			t.Fatal(code, err)
		}
		if len(m.got) != 2 || m.got[1].Op != manager.OpPrinted || m.got[1].Console != console || m.got[1].Review != id {
			t.Fatalf("%+v", m.got)
		}
		if !strings.HasPrefix(errOut.String(), "review "+id+"\n") || strings.Contains(out.String(), id) {
			t.Fatalf("stdout %q, stderr %q", out.String(), errOut.String())
		}
		if hint := strings.Contains(errOut.String(), "sandbox apply work --review "+id+" --all"); hint == console {
			t.Fatalf("console %v: %q", console, errOut.String())
		}
	}
	for name, m := range map[string]*fakeManager{
		"refused": {diff: manager.Reply{Items: items, Review: id}, printed: manager.Reply{Error: "stopped"}, printedErr: errors.New("stopped")},
		"gone":    {diff: manager.Reply{Items: items, Review: id}, printedErr: errors.New("the pipe is being closed")},
	} {
		var out, errOut bytes.Buffer
		if code, err := showDiff(m, "work", false, true, &out, &errOut); code != 1 || err == nil || strings.Contains(errOut.String(), id) {
			t.Fatalf("%s: %d %v %q", name, code, err, errOut.String())
		}
	}
	m := &fakeManager{diff: manager.Reply{Items: items}}
	var out, errOut bytes.Buffer
	if code, err := showDiff(m, "work", true, true, &out, &errOut); code != 0 || err != nil || len(m.got) != 1 {
		t.Fatalf("--stat: %d %v %+v", code, err, m.got)
	}
}

// TestDiffWithAnOlderManager: one that still runs after an update knows no IDs, and would
// take a diff into a pipe for what a plain apply writes, so it is not told of one.
func TestDiffWithAnOlderManager(t *testing.T) {
	for _, console := range []bool{true, false} {
		m := &fakeManager{printedErr: errors.New("the pipe is being closed")}
		var out, errOut bytes.Buffer
		if code, err := showDiff(m, "work", false, console, &out, &errOut); code != 0 || err != nil {
			t.Fatal(code, err)
		}
		if told := len(m.got) == 2; told != console || !strings.Contains(errOut.String(), "older") {
			t.Fatalf("console %v: %+v %q", console, m.got, errOut.String())
		}
	}
}

// TestApplyArguments: an empty --review is a script's missing ID, never a plain apply.
func TestApplyArguments(t *testing.T) {
	for _, bad := range []string{"work", "work --review=x", "work --review= --all", "--all", "work other --all"} {
		if _, _, err := applyRequest(strings.Fields(bad), io.Discard); err == nil {
			t.Errorf("took %q", bad)
		}
	}
	for args, want := range map[string]manager.Request{
		"work --all":                     {Op: manager.OpApply, Name: "work", All: true},
		"work --path a --path b":         {Op: manager.OpApply, Name: "work", Paths: []string{"a", "b"}},
		"work --review x --all":          {Op: manager.OpApplyReview, Name: "work", Review: "x", All: true},
		"--review x --path a --all work": {Op: manager.OpApplyReview, Name: "work", Review: "x", All: true, Paths: []string{"a"}},
	} {
		req, _, err := applyRequest(strings.Fields(args), io.Discard)
		if err != nil || !reflect.DeepEqual(*req, want) {
			t.Errorf("%q: %+v %v", args, req, err)
		}
	}
}

func TestShowApplied(t *testing.T) {
	for name, c := range map[string]struct {
		all         []manager.Outcome
		out, errOut string
		code        int
	}{
		"applied": {[]manager.Outcome{{Path: "a"}}, "applied: a\n", "", 0},
		"refused": {[]manager.Outcome{{Path: "a"}, {Path: "b", Error: "why"}}, "applied: a\nnot applied: b: why\n", "", 1},
		// Silence would read as success.
		"again": {nil, "", "nothing to apply: the review has no change that is not applied yet\n", 0},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errOut strings.Builder
			if code := showApplied(c.all, &out, &errOut); code != c.code || out.String() != c.out || errOut.String() != c.errOut {
				t.Errorf("code %d, %q, %q", code, out.String(), errOut.String())
			}
		})
	}
}
