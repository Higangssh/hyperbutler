//go:build windows

package manager

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/egress"
	"github.com/Higangssh/hyperbutler/internal/sandbox/review"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

var webAddr = netip.MustParseAddr("151.101.0.1")

// runMode is run in a mode that has a policy.
func (r *rig) runMode(name, mode string, allow ...string) string {
	r.t.Helper()
	return r.must(Request{Op: OpRun, Name: name, Kept: true, Dir: r.project, Mode: mode, Allow: allow}).Session.Name
}

// reach asks the session's policy as its network does: for the name, and for port 80 of it.
func (r *rig) reach(session, name string) {
	r.t.Helper()
	p := r.sess(session).policy
	if p.AllowQuery(name, 1) {
		p.Answer(name, []netip.Addr{webAddr})
		p.Inspect(netip.AddrPortFrom(webAddr, 80), []byte("GET / HTTP/1.1\r\nHost: "+name+"\r\n\r\n"))
	}
}

func (r *rig) facts(name string, n int) *task.Facts {
	r.t.Helper()
	rep := r.must(Request{Op: OpTaskRecord, Name: name, Task: n, WaitMS: 60_000})
	if rep.Task == nil || rep.Facts == nil || rep.Facts.Task != rep.Task.Task || n != 0 && rep.Task.Task != n {
		r.t.Fatalf("%+v", rep)
	}
	return rep.Facts
}

func names(l []task.NetName) string {
	var out []string
	for _, n := range l {
		out = append(out, fmt.Sprintf("%s %d%s %d", n.Name, n.Port, n.Kind, n.Count))
	}
	return strings.Join(out, ", ")
}

// TestRecord: what a task reached, what the session says it changed, and what the user then did,
// each with its own task, and the same after the manager has ended.
func TestRecord(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.runMode("work", "dev", "first.example")
		r.reach(n, "before.example")
		r.start(n, func(p *fakeProcess) int32 {
			r.reach(n, "first.example")
			r.reach(n, "evil\x1b[2J.example")
			p.sleep(time.Minute)
			r.reach(n, "second.example")
			r.guest(n, "a.txt", "ONE\n")
			r.guest(n, "new.txt", "new\n")
			return 3
		})
		time.Sleep(time.Second)
		live := r.facts(n, 0)
		if live.Complete || live.Changed != nil || names(live.Network.Allowed) != "first.example 0 1, first.example 80 1" {
			t.Fatalf("while it runs: %+v %+v", live, live.Network)
		}
		began := time.Now().UTC().Truncate(time.Second)
		r.must(Request{Op: OpAllow, Name: n, Allow: []string{"second.example"}})
		r.wait(n)
		f := r.facts(n, 1)
		if !f.Complete || f.Mode != "dev" || f.Others || f.DetailClaimed || !slices.Equal(f.Allow, []string{"first.example"}) {
			t.Errorf("%+v", f)
		}
		if got, want := names(f.Network.Allowed), "first.example 0 1, first.example 80 1, second.example 0 1, second.example 80 1"; got != want {
			t.Errorf("allowed %s", got)
		}
		if got, want := names(f.Network.Blocked), `evil\x1b[2j.example 0query 1`; got != want {
			t.Errorf("blocked %s", got)
		}
		if want := []task.AllowEvent{{At: began, Entries: []string{"second.example"}}}; !reflect.DeepEqual(f.Allows, want) {
			t.Errorf("%+v", f.Allows)
		}
		if c := f.Changed; c == nil || c.LeftOut != 0 || !slices.Contains(c.Files, task.ChangedFile{Path: "a.txt", Kind: "modified"}) || !slices.Contains(c.Files, task.ChangedFile{Path: "new.txt", Kind: "added"}) || len(c.Files) != 2 {
			t.Errorf("changed %+v", c)
		}
		r.reach(n, "first.example") // after its end
		id := r.diff(n, false, false)
		r.must(Request{Op: OpApplyReview, Name: n, Review: id, Paths: []string{"a.txt", "none"}})
		r.must(Request{Op: OpApplyReview, Name: n, Review: id, Paths: []string{"a.txt"}}) // done before: writes nothing
		f = r.facts(n, 0)
		sum := sha256.Sum256([]byte("ONE\n"))
		if want := []task.ApplyEvent{{At: stamp(), Review: id, Files: []task.AppliedFile{{Path: "a.txt", Kind: "modified", SHA256: hex.EncodeToString(sum[:])}}}}; !reflect.DeepEqual(f.Applies, want) {
			t.Errorf("%+v", f.Applies)
		}
		if got := f.Network.Allowed; len(got) != 4 || got[0].Count != 1 {
			t.Errorf("counted after the end: %+v", got)
		}

		// The next task has its own, and an earlier one in this VM may still use the network.
		r.start(n, func(p *fakeProcess) int32 {
			if err := os.Remove(filepath.Join(p.v.dir, "b.txt")); err != nil {
				t.Error(err)
			}
			return 0
		})
		r.wait(n)
		id = r.diff(n, false, false)
		r.must(Request{Op: OpApplyReview, Name: n, Review: id, Paths: []string{"b.txt"}})
		g := r.facts(n, 2)
		if !g.Others || len(g.Network.Allowed) != 0 || !slices.Equal(g.Allow, []string{"first.example", "second.example"}) || len(g.Allows) != 0 {
			t.Errorf("%+v", g)
		}
		if len(g.Applies) != 1 || !reflect.DeepEqual(g.Applies[0].Files, []task.AppliedFile{{Path: "b.txt", Kind: "deleted"}}) {
			t.Errorf("%+v", g.Applies)
		}

		k := r.killed(nil)
		for i, want := range []*task.Facts{f, g} {
			got := k.facts(n, i+1)
			a, _ := json.Marshal(got)
			b, _ := json.Marshal(want)
			if string(a) != string(b) {
				t.Errorf("task %d after a new manager:\n got %s\nwant %s", i+1, a, b)
			}
		}
		// It goes on with what was there.
		k.must(Request{Op: OpAllow, Name: n, Allow: []string{"third.example"}})
		if h := k.facts(n, 2); len(h.Allows) != 1 || len(h.Applies) != 1 || !h.Complete {
			t.Errorf("%+v", h)
		}
	})
}

// TestRecordWithoutAnAnswer: what this computer saw is there however the task ends, and what
// nobody knows is absent and not empty.
func TestRecordWithoutAnAnswer(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.runMode("work", "dev", "first.example")
		program := func(p *fakeProcess) int32 { r.reach(n, "first.example"); return untilKilled(p) }
		r.startLimit(n, time.Minute, program)
		is(t, r.wait(n), task.TimeLimit, "")
		if f := r.facts(n, 0); !f.Complete || f.Changed != nil || len(f.Network.Allowed) != 2 {
			t.Errorf("after the limit: %+v", f)
		}
		r.must(Request{Op: OpStart, Name: n})
		r.start(n, program)
		time.Sleep(90 * time.Second)
		r.reach(n, "late.example")
		k := r.killed(nil)
		if f := k.facts(n, 0); f.Complete || f.Changed != nil || f.Others || len(f.Network.Allowed) != 2 || len(f.Network.Blocked) != 0 {
			t.Errorf("after a killed manager: %+v %+v", f, f.Network)
		}
		// A guest that takes the question and never answers it.
		k.must(Request{Op: OpStart, Name: n})
		k.vm(n).set(func(v *fakeVM) { v.stall = true })
		k.start(n, func(*fakeProcess) int32 { return 0 })
		if f := k.must(Request{Op: OpTaskRecord, Name: n, WaitMS: 1000}).Facts; f.Complete {
			t.Errorf("complete without the list: %+v", f)
		}
		time.Sleep(time.Minute) // what wire.Client gives a guest
		if f := k.facts(n, 0); !f.Complete || f.Changed != nil {
			t.Errorf("after a guest that did not answer: %+v", f)
		}
	})
}

func TestRecordInTheOpenMode(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.h.refuse = "task-1"
		if rep := r.must(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}}); rep.Task.State != task.NotStarted {
			t.Fatalf("%+v", rep.Task)
		}
		if f := r.facts(n, 0); f.Network != nil || f.Mode != "open" || !f.DetailClaimed {
			t.Errorf("%+v", f)
		}
	})
}

// TestADiffAndTheListTakeTurns: `diff` right after `task wait`, in a workspace that takes long to
// read. Neither fails because the guest read for the other one first.
func TestADiffAndTheListTakeTurns(t *testing.T) {
	const slow = 40 * time.Second
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.vm(n).set(func(v *fakeVM) { v.slow = slow })
		r.start(n, func(p *fakeProcess) int32 {
			p.sleep(time.Hour)
			r.guest(n, "a.txt", "new\n")
			return 0
		})
		r.wait(n)
		began := time.Now()
		if rep, err := r.do(Request{Op: OpDiff, Name: n}); err != nil || time.Since(began) > 2*slow {
			t.Fatalf("after %s: %v %+v", time.Since(began), err, rep)
		}
		if f := r.facts(n, 0); !f.Complete || f.Changed == nil || len(f.Changed.Files) != 1 {
			t.Fatalf("%+v", f)
		}
		// The other way round: the task ends while a diff reads.
		r.start(n, func(p *fakeProcess) int32 { p.sleep(time.Minute); return 0 })
		time.Sleep(50 * time.Second)
		if _, err := r.do(Request{Op: OpDiff, Name: n}); err != nil {
			t.Fatal(err)
		}
		r.wait(n)
		time.Sleep(slow)
		if f := r.facts(n, 0); !f.Complete || f.Changed == nil {
			t.Fatalf("%+v", f)
		}
	})
}

// TestFactsAreNotKeptInMemory: they are on disk once a task is over, also after an apply.
func TestFactsAreNotKeptInMemory(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.runMode("work", "dev")
		r.start(n, func(*fakeProcess) int32 { return 0 })
		r.wait(n)
		run := r.sess(n).tasks.get(0)
		look := func(allows int) {
			t.Helper()
			synctest.Wait()
			for range 2 {
				run.mu.Lock()
				kept := run.facts != nil
				run.mu.Unlock()
				if kept {
					t.Error("in memory")
				}
				if f := r.facts(n, 0); len(f.Allows) != allows || !f.Complete {
					t.Errorf("%+v", f)
				}
			}
		}
		look(0)
		r.must(Request{Op: OpAllow, Name: n, Allow: []string{"a.example"}})
		look(1)
		r.must(Request{Op: OpAllow, Name: n, Allow: []string{"b.example"}})
		look(2)
	})
}

// TestTheNextTaskWaitsForTheList: the changes of one task are not taken for the last one's.
func TestTheNextTaskWaitsForTheList(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.vm(n).set(func(v *fakeVM) { v.stall = true })
		r.start(n, func(*fakeProcess) int32 { return 0 })
		r.must(Request{Op: OpTaskGet, Name: n, WaitMS: 1000})
		began := time.Now()
		go func() {
			time.Sleep(wholeWait / 2)
			r.vm(n).set(func(v *fakeVM) { v.stall = false })
		}()
		r.start(n, func(p *fakeProcess) int32 { r.guest(n, "a.txt", "second\n"); return 0 })
		if d := time.Since(began); d != wholeWait {
			t.Errorf("waited %s", d)
		}
		r.wait(n)
		time.Sleep(listWait)
		if f := r.facts(n, 1); !f.Complete || f.Changed != nil {
			t.Errorf("%+v", f)
		}
		if f := r.facts(n, 2); f.Changed == nil || len(f.Changed.Files) != 1 {
			t.Errorf("%+v", f)
		}
	})
}

// TestRecordThatCannotBeRead: it is left as it is, and the user is told that what they did is done.
func TestRecordThatCannotBeRead(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.runMode("work", "dev")
		r.start(n, func(*fakeProcess) int32 { r.guest(n, "a.txt", "new\n"); return 0 })
		r.wait(n)
		var path string
		k := r.killed(func(dir string) {
			path = filepath.Join(dir, n+".task-1.facts")
			if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := k.do(Request{Op: OpTaskRecord, Name: n}); err == nil || !strings.Contains(err.Error(), "work/1") {
			t.Errorf("%v", err)
		}
		k.must(Request{Op: OpStart, Name: n})
		id := k.diff(n, false, false)
		rep, err := k.do(Request{Op: OpApplyReview, Name: n, Review: id, All: true})
		if err == nil || !strings.Contains(err.Error(), "it is done") || len(rep.Outcomes) != 1 || rep.Outcomes[0].Error != "" || k.read("a.txt") != "new\n" {
			t.Errorf("%v %+v", err, rep)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "{" {
			t.Errorf("%q %v", b, err)
		}
		// None at all, as after a crash of the first build that had tasks: little is known.
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if f := k.facts(n, 0); f.Complete || f.Network != nil || f.Allow != nil || !f.Others || f.Mode != "dev" || f.DetailClaimed {
			t.Errorf("%+v", f)
		}
		// Why an old task was not started may be the session's word.
		k.vm(n).set(func(v *fakeVM) { v.down = true })
		is(t, k.must(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}}).Task, task.NotStarted, "")
		k.vm(n).set(func(v *fakeVM) { v.down = false })
		if f := k.facts(n, 2); f.DetailClaimed {
			t.Errorf("%+v", f)
		}
		synctest.Wait() // it has saved
		l := k.killed(func(dir string) { path = filepath.Join(dir, n+".task-2.facts") })
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if f := l.facts(n, 2); !f.DetailClaimed {
			t.Errorf("%+v", f)
		}
	})
}

// TestTerminalsShareTheNetwork: the record says when the traffic may be somebody else's.
func TestTerminalsShareTheNetwork(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.runMode("work", "dev")
		r.start(n, func(p *fakeProcess) int32 { p.sleep(time.Hour); return 0 })
		if r.facts(n, 0).Others {
			t.Error("before a terminal")
		}
		r.sess(n).terms.Add(1)
		if !r.facts(n, 0).Others {
			t.Error("with a terminal")
		}
		r.must(Request{Op: OpStop, Name: n})
		r.must(Request{Op: OpStart, Name: n})
		r.start(n, func(*fakeProcess) int32 { return 0 })
		r.wait(n)
		if !r.facts(n, 1).Others || r.facts(n, 2).Others {
			t.Error("a new VM starts anew")
		}
	})
}

// TestNoNameStopsTheRecord: whatever characters a guest puts in a path or a question, the facts
// can be saved and read. Otherwise it could keep its record from being kept.
func TestNoNameStopsTheRecord(t *testing.T) {
	p, err := egress.New(egress.Locked, nil, egress.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const block = 0x400
	for from := rune(0); from <= 0x10ffff; from += block {
		f := &task.Facts{Session: "a", Task: 1, Mode: "locked", Network: &task.Network{}, Changed: &task.Changed{}}
		y := p.Tally()
		var all strings.Builder
		for r := from; r < from+block; r++ {
			all.WriteString(string(r))
			if r%16 == 15 {
				p.AllowQuery(all.String(), 1)
				f.Changed.Add(review.Escape(all.String()), "added")
				all.Reset()
			}
		}
		p.AllowQuery("\xff\xfe", 1)
		p.AllowQuery("", 1)
		for _, b := range y.Traffic().Blocked {
			f.Network.Blocked = append(f.Network.Blocked, task.NetName{Name: b.Name, Kind: b.Kind, Count: b.Count, First: b.First, Last: b.Last})
		}
		b, err := f.Encode()
		if err == nil {
			_, err = task.ParseFacts(b)
		}
		if err != nil || len(f.Network.Blocked) == 0 || f.Changed.LeftOut != 0 {
			t.Fatalf("from %#x: %v", from, err)
		}
	}
}
