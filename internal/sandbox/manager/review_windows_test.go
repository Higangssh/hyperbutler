//go:build windows

package manager

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/sandbox/apply"
	"github.com/Higangssh/hyperbutler/internal/sandbox/session"
	"github.com/Higangssh/hyperbutler/internal/sandbox/wire"
)

// diff runs one diff through Serve, as the CLI does, and returns the review's ID.
func (r *rig) diff(name string, stat, console bool) string {
	r.t.Helper()
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { r.m.Serve(context.Background(), b); close(done) }()
	enc, dec := json.NewEncoder(a), json.NewDecoder(a)
	send := func(req Request) Reply {
		if err := enc.Encode(req); err != nil {
			r.t.Fatal(err)
		}
		var rep Reply
		if err := dec.Decode(&rep); err != nil || rep.Error != "" {
			r.t.Fatalf("%s: %v %s", req.Op, err, rep.Error)
		}
		return rep
	}
	rep := send(Request{Op: OpDiff, Name: name, StatOnly: stat})
	if !stat {
		send(Request{Op: OpPrinted, Name: name, Console: console, Review: rep.Review})
	}
	_ = a.Close()
	<-done
	return rep.Review
}

func (r *rig) guestFile(name, file string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.vm(name).dir, file))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// outcome is what an apply said about path.
func outcome(t *testing.T, rep Reply, path string) Outcome {
	t.Helper()
	for _, o := range rep.Outcomes {
		if o.Path == path {
			return o
		}
	}
	t.Fatalf("nothing said about %s: %+v", path, rep.Outcomes)
	return Outcome{}
}

// TestPlainApplyWritesTheConsolesReview: what a script reads into a pipe or lists never
// changes what a person's apply writes (REQ-SBX-013).
func TestPlainApplyWritesTheConsolesReview(t *testing.T) {
	for second, stat := range map[string]bool{"diff into a pipe": false, "diff --stat": true} {
		for how, req := range map[string]Request{"--all": {All: true}, "--path": {Paths: []string{"a.txt"}}} {
			t.Run(second+", "+how, func(t *testing.T) {
				r := newRig(t)
				n := r.run("work")
				r.guest(n, "a.txt", "reviewed\n")
				r.diff(n, false, true)
				r.guest(n, "a.txt", "swapped after the review\n")
				r.diff(n, stat, false)
				req.Op, req.Name = OpApply, n
				r.must(req)
				if got := r.read("a.txt"); got != "reviewed\n" {
					t.Fatalf("wrote %q", got)
				}
			})
		}
	}
}

// TestPipedReviewNeedsItsID: a plain apply does not take it, and says what to do.
func TestPipedReviewNeedsItsID(t *testing.T) {
	r := newRig(t)
	n := r.run("work")
	r.guest(n, "a.txt", "piped\n")
	id := r.diff(n, false, false)
	_, err := r.do(Request{Op: OpApply, Name: n, All: true})
	if err == nil || !strings.Contains(err.Error(), "--review") || !strings.Contains(err.Error(), "sandbox diff work") {
		t.Fatalf("%v", err)
	}
	// Whoever asks may not have read that diff, so the refusal does not hand its ID out.
	if strings.Contains(err.Error(), id) {
		t.Fatalf("the refusal names the ID: %v", err)
	}
	if got := r.read("a.txt"); got != "one\ntwo\n" {
		t.Fatalf("wrote %q", got)
	}
	r.guest(n, "a.txt", "swapped after the review\n")
	r.must(Request{Op: OpApplyReview, Name: n, Review: id, All: true})
	if got := r.read("a.txt"); got != "piped\n" {
		t.Fatalf("wrote %q", got)
	}
}

// TestReplacedIDWritesNothing: the newest review of each kind is kept, and an ID stands for
// its own review or for nothing.
func TestReplacedIDWritesNothing(t *testing.T) {
	for _, console := range []bool{true, false} {
		r := newRig(t)
		n := r.run("work")
		r.guest(n, "a.txt", "first\n")
		old := r.diff(n, false, console)
		r.guest(n, "a.txt", "second\n")
		other := r.diff(n, false, !console)
		r.guest(n, "a.txt", "third\n")
		r.diff(n, false, console)
		for _, id := range []string{old, "", strings.Repeat("0", 64), other[:63]} {
			_, err := r.do(Request{Op: OpApplyReview, Name: n, Review: id, All: true})
			if err == nil || !strings.Contains(err.Error(), "sandbox diff work") {
				t.Fatalf("console %v, ID %q: %v", console, id, err)
			}
		}
		if got := r.read("a.txt"); got != "one\ntwo\n" {
			t.Fatalf("wrote %q", got)
		}
		r.must(Request{Op: OpApplyReview, Name: n, Review: other, All: true})
		if got := r.read("a.txt"); got != "second\n" {
			t.Fatalf("wrote %q", got)
		}
	}
}

func TestIDsEndWithTheVM(t *testing.T) {
	for _, console := range []bool{true, false} {
		r := newRig(t)
		n := r.run("work")
		r.guest(n, "a.txt", "x\n")
		id := r.diff(n, false, console)
		r.must(Request{Op: OpStop, Name: n})
		r.must(Request{Op: OpStart, Name: n})
		if _, err := r.do(Request{Op: OpApplyReview, Name: n, Review: id, All: true}); err == nil {
			t.Fatal("applied a review of a VM that ended")
		}
	}
}

// TestIDStaysThroughAnApply: a review can be applied in parts.
func TestIDStaysThroughAnApply(t *testing.T) {
	r := newRig(t)
	n := r.run("work")
	r.guest(n, "a.txt", "A\n")
	r.guest(n, "b.txt", "B\n")
	id := r.diff(n, false, false)
	r.must(Request{Op: OpApplyReview, Name: n, Review: id, Paths: []string{"a.txt"}})
	if r.read("a.txt") != "A\n" || r.read("b.txt") != "keep\n" {
		t.Fatal("the wrong files after --path")
	}
	// What is done is done: --all takes the rest, and naming it again does not write it over
	// what the user did since.
	r.write("a.txt", "one\ntwo\n")
	out := r.must(Request{Op: OpApplyReview, Name: n, Review: id, All: true})
	if len(out.Outcomes) != 1 || outcome(t, out, "b.txt").Error != "" {
		t.Fatalf("%+v", out.Outcomes)
	}
	out = r.must(Request{Op: OpApplyReview, Name: n, Review: id, Paths: []string{"a.txt"}})
	if !strings.Contains(outcome(t, out, "a.txt").Error, "applied already") || r.read("a.txt") != "one\ntwo\n" {
		t.Fatalf("%+v", out.Outcomes)
	}
}

// TestApplyMakesTheOtherReviewStale: after an apply, the other review's change of the same
// file was read against a base that is gone. It is never written, even if the project's file
// is back at that base. The rest of that review still applies.
func TestApplyMakesTheOtherReviewStale(t *testing.T) {
	for _, console := range []bool{true, false} {
		r := newRig(t)
		n := r.run("work")
		byKind := func(console bool, id string) Request {
			if console {
				return Request{Op: OpApply, Name: n}
			}
			return Request{Op: OpApplyReview, Name: n, Review: id}
		}
		r.guest(n, "a.txt", "older\n")
		r.guest(n, "b.txt", "B\n")
		r.guest(n, "new.txt", "older\n")
		other := byKind(!console, r.diff(n, false, !console))
		r.guest(n, "a.txt", "newer\n")
		r.guest(n, "new.txt", "newer\n")
		first := byKind(console, r.diff(n, false, console))
		first.Paths = []string{"a.txt", "new.txt"}
		for _, o := range r.must(first).Outcomes {
			if o.Error != "" {
				t.Fatalf("%+v", o)
			}
		}
		r.write("a.txt", "one\ntwo\n") // the base both were read against
		if err := os.Remove(filepath.Join(r.project, "new.txt")); err != nil {
			t.Fatal(err)
		}
		for _, how := range []Request{{Paths: []string{"a.txt", "new.txt"}}, {All: true}} {
			other.Paths, other.All = how.Paths, how.All
			out := r.must(other)
			for _, p := range []string{"a.txt", "new.txt"} {
				if o := outcome(t, out, p); !strings.Contains(o.Error, "sandbox diff work") {
					t.Fatalf("%+v", o)
				}
			}
			if other.All && outcome(t, out, "b.txt").Error != "" {
				t.Fatalf("%+v", out.Outcomes)
			}
		}
		if r.read("a.txt") != "one\ntwo\n" || r.read("b.txt") != "B\n" {
			t.Fatal("the wrong files after the second apply")
		}
		if _, err := os.Stat(filepath.Join(r.project, "new.txt")); !os.IsNotExist(err) {
			t.Fatalf("wrote new.txt: %v", err)
		}
	}
}

// TestApplyWhileAnotherDiffPrints: a diff read before an apply and printed after it is as
// stale as one kept before.
func TestApplyWhileAnotherDiffPrints(t *testing.T) {
	r := newRig(t)
	n := r.run("work")
	r.guest(n, "a.txt", "first\n")
	r.diff(n, false, true)
	r.guest(n, "a.txt", "second\n")
	s, err := r.m.find(n)
	if err != nil {
		t.Fatal(err)
	}
	_, keep, err := r.m.diff(context.Background(), s, &Request{})
	if err != nil {
		t.Fatal(err)
	}
	r.must(Request{Op: OpApply, Name: n, All: true})
	if err := keep(true); err != nil {
		t.Fatal(err)
	}
	r.write("a.txt", "one\ntwo\n")
	out := r.must(Request{Op: OpApply, Name: n, Paths: []string{"a.txt"}})
	if outcome(t, out, "a.txt").Error == "" || r.read("a.txt") != "one\ntwo\n" {
		t.Fatalf("%+v", out.Outcomes)
	}
}

// TestReadFirstPrintedLast: of two consoles, the one whose diff was read first can be the last
// to print it. It does not take the place of what the other one showed.
func TestReadFirstPrintedLast(t *testing.T) {
	for _, same := range []bool{false, true} {
		r := newRig(t)
		n := r.run("work")
		s, err := r.m.find(n)
		if err != nil {
			t.Fatal(err)
		}
		read := func() func(bool) error {
			_, keep, err := r.m.diff(context.Background(), s, &Request{})
			if err != nil {
				t.Fatal(err)
			}
			return keep
		}
		r.guest(n, "a.txt", "first\n")
		first := read()
		if !same {
			r.guest(n, "a.txt", "second\n")
		}
		second := read()
		if err := second(true); err != nil {
			t.Fatal(err)
		}
		// The same changes are the same review, whoever printed them last.
		if err := first(true); same != (err == nil) || err != nil && !strings.Contains(err.Error(), "sandbox diff work") {
			t.Fatalf("the same changes %v: %v", same, err)
		}
		want := r.guestFile(n, "a.txt")
		r.must(Request{Op: OpApply, Name: n, All: true})
		if got := r.read("a.txt"); got != want {
			t.Fatalf("wrote %q", got)
		}
	}
}

// TestDeletionInBothReviews: a deletion both reviews hold is done once.
func TestDeletionInBothReviews(t *testing.T) {
	r := newRig(t)
	n := r.run("work")
	s, err := r.m.find(n)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.h.vms[s.rec.Slot].dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	r.diff(n, false, true)
	id := r.diff(n, false, false)
	r.must(Request{Op: OpApply, Name: n, All: true})
	r.write("b.txt", "keep\n")
	if out := r.must(Request{Op: OpApplyReview, Name: n, Review: id, All: true}); len(out.Outcomes) != 0 {
		t.Fatalf("%+v", out.Outcomes)
	}
	out := r.must(Request{Op: OpApplyReview, Name: n, Review: id, Paths: []string{"b.txt"}})
	if !strings.Contains(outcome(t, out, "b.txt").Error, "applied already") || r.read("b.txt") != "keep\n" {
		t.Fatalf("%+v", out.Outcomes)
	}
}

// TestReviewID: one ID for one set of changes, and another as soon as anything differs that
// decides what an apply does, however the guest picks its names.
func TestReviewID(t *testing.T) {
	sum := func(s string) *[sha256.Size]byte { h := sha256.Sum256([]byte(s)); return &h }
	mk := func(path string, kind wire.Kind, content string, base *[sha256.Size]byte) session.Item {
		return session.Item{Path: path, Kind: kind, Sum: *sum(content), Change: apply.Change{Path: path, Data: []byte(content), Base: base}}
	}
	whole := map[string]bool{"a": true, "b": true}
	refused, risky := mk("a", wire.Added, "x", nil), mk("a", wire.Added, "x", nil)
	refused.Refused, risky.Risk = "bc", "bc"
	moved := mk("ab", wire.Added, "x", nil)
	moved.Refused = "c"
	ids := map[string]string{}
	for name, c := range map[string]struct {
		items []session.Item
		shown map[string]bool
	}{
		"empty":        {},
		"one":          {[]session.Item{mk("a", wire.Added, "x", nil)}, whole},
		"path":         {[]session.Item{mk("b", wire.Added, "x", nil)}, whole},
		"kind":         {[]session.Item{mk("a", wire.Modified, "x", nil)}, whole},
		"content":      {[]session.Item{mk("a", wire.Added, "y", nil)}, whole},
		"base":         {[]session.Item{mk("a", wire.Added, "x", sum("z"))}, whole},
		"zero base":    {[]session.Item{mk("a", wire.Added, "x", &[sha256.Size]byte{})}, whole},
		"refused":      {[]session.Item{refused}, whole},
		"risk":         {[]session.Item{risky}, whole},
		"not whole":    {[]session.Item{mk("a", wire.Added, "x", nil)}, nil},
		"two":          {[]session.Item{mk("a", wire.Added, "x", nil), mk("b", wire.Added, "x", nil)}, whole},
		"joined names": {[]session.Item{mk("ab", wire.Added, "x", nil)}, whole},
		"moved border": {[]session.Item{moved}, whole},
	} {
		id := reviewID(c.items, c.shown)
		if len(id) != 64 || id != reviewID(c.items, c.shown) {
			t.Errorf("%s: %q", name, id)
		}
		if other, ok := ids[id]; ok {
			t.Errorf("%s and %s have one ID", name, other)
		}
		ids[id] = name
	}
}
