//go:build windows

package manager

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Higangssh/hyperbutler/internal/guid"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

// signOut ends the manager as a sign-out does, checks that all is on disk once Close returns,
// and says how long that took.
func signOut(t *testing.T, r *rig) time.Duration {
	t.Helper()
	began := time.Now()
	r.m.End(task.WindowsSessionEnded)
	r.m.Close()
	took := time.Since(began)
	recs, errs := task.NewStore(r.state).Load("")
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, rec := range recs {
		if is(t, rec, task.Interrupted, task.WindowsSessionEnded); rec.Ended.IsZero() || rec.OutputBytes != 1 || rec.OutputDropped != 0 {
			t.Errorf("%+v", rec)
		}
	}
	if len(recs) != MaxSlot {
		t.Errorf("%d tasks on disk", len(recs))
	}
	return took
}

// TestSignOut: all sessions go down side by side, and what their tasks ended of is on disk
// within the 20 s that Windows waits (REQ-SBX-011).
func TestSignOut(t *testing.T) {
	four := func(r *rig) {
		for _, n := range []string{"s1", "s2", "s3", "s4"} {
			r.start(r.run(n), func(p *fakeProcess) int32 { p.print("x"); return untilKilled(p) })
		}
		synctest.Wait()
	}
	for name, tc := range map[string]struct {
		guest  func(v *fakeVM)
		silent bool // the broker takes 15 s to say nothing
		within time.Duration
	}{
		"in order":            {func(*fakeVM) {}, false, time.Second},
		"guests that stay":    {func(v *fakeVM) { v.deaf = true }, false, closeGuest + time.Second},
		"guests that hang":    {func(v *fakeVM) { v.down = true }, false, closeGuest},
		"a broker that hangs": {func(v *fakeVM) { v.deaf = true }, true, closeWait + time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			taskTest(t, func(t *testing.T, r *rig) {
				four(r)
				for _, v := range r.h.vms {
					v.set(tc.guest)
				}
				if tc.silent {
					r.h.silent.Store(true)
					r.h.slow = 15 * time.Second
				}
				if d := signOut(t, r); d > tc.within {
					t.Errorf("it took %s", d)
				}
				for _, v := range r.h.vms {
					if tc.silent {
						v.once.Do(func() { close(v.gone) }) // by the broker, after the process
					} else if !isClosed(v.gone) {
						t.Error("a VM is left")
					}
				}
				time.Sleep(r.h.slow) // the requests end
				synctest.Wait()
				r.h.slow = 0
			})
		})
	}
	t.Run("during a diff", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			four(r)
			v := r.vm("s1")
			v.set(func(v *fakeVM) { v.stall = true })
			done := make(chan struct{})
			go func() { defer close(done); _, _ = r.do(Request{Op: OpDiff, Name: "s1"}) }()
			synctest.Wait()
			if d := signOut(t, r); d > time.Second {
				t.Fatalf("it waited %s for the diff", d)
			}
			<-done
		})
	})
}

// TestTaskAsTheManagerEnds: a task that starts just after Close has looked ends of the same.
func TestTaskAsTheManagerEnds(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.m.End(task.WindowsSessionEnded)
		r.m.End(task.ManagerEnded) // the first reason stays
		r.start(n, untilKilled)
		_ = r.vm(n).Terminate()
		is(t, r.wait(n), task.Interrupted, task.WindowsSessionEnded)
	})
}

// conn is a client's connection to Serve.
type conn struct {
	t  *testing.T
	c  net.Conn
	br *bufio.Reader
}

func (r *rig) conn() *conn {
	a, b := net.Pipe()
	go r.m.Serve(context.Background(), b)
	r.t.Cleanup(func() { _ = a.Close() })
	return &conn{t: r.t, c: a, br: bufio.NewReader(a)}
}

// ask returns false if the manager hangs up.
func (c *conn) ask(req Request) (Reply, bool) {
	c.t.Helper()
	j, err := json.Marshal(req)
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.c.Write(append(j, '\n')); err != nil {
		return Reply{}, false
	}
	for {
		line, err := c.br.ReadBytes('\n')
		if err != nil {
			return Reply{}, false
		}
		var r Reply
		if err := json.Unmarshal(line, &r); err != nil {
			c.t.Fatal(err)
		}
		if r.Progress == "" {
			return r, true
		}
	}
}

// TestQuitIfIdle: the manager does not end under a session, under one that is just starting, or
// under another client, and takes no request once it has agreed to end.
func TestQuitIfIdle(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		r.h.booting = make(chan struct{})
		booted := make(chan bool, 1)
		first := r.conn()
		go func() {
			rep, ok := first.ask(Request{Op: OpRun, Name: "work", Kept: true, Dir: r.project, Mode: "open"})
			_ = first.c.Close()
			booted <- ok && rep.Session != nil
		}()
		time.Sleep(time.Minute) // a slow boot
		c := r.conn()
		if rep, ok := c.ask(Request{Op: OpPing}); !ok || rep.Protocol != Protocol || rep.JobBound {
			t.Fatalf("%+v", rep)
		}
		if rep, ok := c.ask(Request{Op: OpQuitIfIdle}); !ok || rep.Error == "" || len(rep.Sessions) != 0 {
			t.Fatalf("while a session starts: %+v", rep)
		}
		close(r.h.booting)
		if !<-booted {
			t.Fatal("the session did not start")
		}
		synctest.Wait()
		if rep, ok := c.ask(Request{Op: OpQuitIfIdle}); !ok || !strings.Contains(rep.Error, "work") || len(rep.Sessions) != 1 || rep.Sessions[0].Name != "work" {
			t.Fatalf("while a session runs: %+v", rep)
		}
		if rep, ok := c.ask(Request{Op: OpList}); !ok || len(rep.Sessions) != 1 {
			t.Fatalf("after a refusal: %+v", rep)
		}
		r.must(Request{Op: OpStop, Name: "work"})
		synctest.Wait()
		waits, c := r.conn(), r.conn()
		synctest.Wait()
		if rep, ok := c.ask(Request{Op: OpQuitIfIdle}); !ok || rep.Error == "" {
			t.Fatalf("while another client is there: %+v", rep)
		}
		_ = waits.c.Close()
		synctest.Wait()
		late := r.conn()
		_ = late.c.Close()
		synctest.Wait()
		if rep, ok := c.ask(Request{Op: OpQuitIfIdle}); !ok || rep.Error != "" {
			t.Fatalf("idle: %+v", rep)
		}
		if rep, ok := r.conn().ask(Request{Op: OpRun, Name: "late", Kept: true, Dir: r.project, Mode: "open"}); ok {
			t.Fatalf("a request after the end: %+v", rep)
		}
	})
}

// TestPolicySetWhileASessionRuns: nothing new starts, and what runs goes on (REQ-POL-004).
func TestPolicySetWhileASessionRuns(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.must(Request{Op: OpStop, Name: r.run("stopped")})
		r.start(n, untilKilled)
		r.h.disabled.Store(true)
		boots := r.h.boots
		for _, req := range []Request{
			{Op: OpRun, Name: "new", Dir: r.project, Mode: "open"},
			{Op: OpStart, Name: "stopped"},
			{Op: OpTaskRun, Name: "new", Dir: r.project, Mode: "open", Argv: []string{"agent"}},
			{Op: OpTaskStart, Name: n, Argv: []string{"agent"}},
		} {
			if _, err := r.do(req); err == nil || !strings.Contains(err.Error(), "policy") {
				t.Fatalf("%s: %v", req.Op, err)
			}
		}
		if len(r.must(Request{Op: OpList}).Sessions) != 2 || r.h.boots != boots {
			t.Fatal("something was made")
		}
		is(t, r.task(n), task.Running, "")
		r.must(Request{Op: OpTaskStop, Name: n})
		if _, err := r.do(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}}); err == nil {
			t.Fatal("the next task started")
		}
	})
}

// TestJobBound: a manager that another program's end can end takes no task unasked.
func TestJobBound(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		r.h.bound.Store(true)
		if !r.must(Request{Op: OpPing}).JobBound {
			t.Fatal("ping does not say so")
		}
		run := Request{Op: OpTaskRun, Name: "new", Dir: r.project, Mode: "open", Argv: []string{"agent"}}
		if _, err := r.do(run); err == nil || !strings.Contains(err.Error(), "--accept-job-bound") || strings.Contains(err.Error(), "sandbox stop") {
			t.Fatalf("%v", err)
		}
		n := r.run("work")
		start := Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}}
		if _, err := r.do(start); err == nil || !strings.Contains(err.Error(), "`hyperbutler sandbox stop work`") {
			t.Fatalf("%v", err)
		}
		if len(r.must(Request{Op: OpTaskList}).Tasks) != 0 || len(r.must(Request{Op: OpList}).Sessions) != 1 {
			t.Fatal("something was made")
		}
		r.h.program = untilKilled
		run.AcceptJobBound, start.AcceptJobBound = true, true
		is(t, r.must(run).Task, task.Running, "")
		is(t, r.must(start).Task, task.Running, "")
	})
}

// TestKeepAwake: the PC is kept awake for as long as a task runs that has a limit.
func TestKeepAwake(t *testing.T) {
	for _, tc := range []struct {
		limit int64
		sleep bool
		want  int32
	}{{3600, false, 1}, {3600, true, 0}, {0, false, 0}, {0, true, 0}} {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.h.program = untilKilled
			for range 2 {
				r.must(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}, LimitSeconds: tc.limit, AllowSleep: tc.sleep})
				synctest.Wait()
				if got := r.h.awake.Load(); got != tc.want {
					t.Fatalf("%+v: %d power requests", tc, got)
				}
				r.must(Request{Op: OpTaskStop, Name: n})
				synctest.Wait()
				if got := r.h.awake.Load(); got != 0 {
					t.Fatalf("%+v: %d power requests after the end", tc, got)
				}
			}
		})
	}
}

// process is a manager that runs as Run does, on a real pipe.
type process struct {
	pipe  string
	err   error
	ended chan struct{}
}

func testPipe(t *testing.T) string {
	t.Helper()
	g, err := guid.NewV4()
	if err != nil {
		t.Fatal(err)
	}
	return PipeName("test_" + g.String())
}

func (r *rig) process(pipe string) *process {
	p := &process{pipe: pipe, ended: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(p.ended)
		p.err = Run(ctx, pipe, r.h, r.state, slog.New(slog.DiscardHandler), func(*Manager) {})
	}()
	r.t.Cleanup(func() { cancel(); <-p.ended })
	return p
}

// client is what a command gets from Connect; started counts the managers it started.
func (r *rig) client(pipe string, free bool, started *int) *Client {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Connect(ctx, pipe, free, func() error { *started++; r.process(pipe); return nil })
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = c.Close() })
	return c
}

func (r *rig) ask(pipe string, req Request) Reply {
	r.t.Helper()
	none := 0
	c := r.client(pipe, false, &none)
	defer func() { _ = c.Close() }()
	rep, err := c.Do(&req, nil)
	if err != nil || none != 0 {
		r.t.Fatalf("%s: %v, %d managers started", req.Op, err, none)
	}
	return rep
}

// TestConnectStartsOne: a command without a manager starts one, and the next uses it.
func TestConnectStartsOne(t *testing.T) {
	r, pipe, started := newRig(t), testPipe(t), 0
	for range 3 {
		if _, err := r.client(pipe, true, &started).Do(&Request{Op: OpTaskList}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if started != 1 {
		t.Fatalf("%d managers", started)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := Connect(ctx, testPipe(t), true, func() error { return nil }); err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Fatalf("%v", err)
	}
	no := errors.New("no")
	if _, err := Connect(context.Background(), testPipe(t), true, func() error { return no }); !errors.Is(err, no) {
		t.Fatalf("%v", err)
	}
}

// lateContext is over when a try to connect asks about it after the manager was started: during
// that try, not between two.
type lateContext struct {
	context.Context
	started bool
	done    chan struct{}
}

func (c *lateContext) Done() <-chan struct{} { return c.done }

func (c *lateContext) Err() error {
	if !c.started {
		return nil
	}
	if !isClosed(c.done) {
		close(c.done)
	}
	return context.DeadlineExceeded
}

// TestConnectEndsDuringATry: what the user reads does not depend on the moment the time is up.
func TestConnectEndsDuringATry(t *testing.T) {
	ctx := &lateContext{Context: context.Background(), done: make(chan struct{})}
	_, err := Connect(ctx, testPipe(t), true, func() error { ctx.started = true; return nil })
	if err == nil || err.Error() != "the sandbox manager did not start" {
		t.Fatalf("%v", err)
	}
}

// TestSecondManagerTouchesNothing: two commands at once can start two managers. The one that is
// too late must not take the other's running task for one that a dead manager left.
func TestSecondManagerTouchesNothing(t *testing.T) {
	r, pipe, started := newRig(t), testPipe(t), 0
	r.h.program = untilKilled
	if _, err := r.client(pipe, true, &started).Do(&Request{Op: OpTaskRun, Name: "work", Dir: r.project, Mode: "open", Argv: []string{"agent"}}, nil); err != nil {
		t.Fatal(err)
	}
	second := r.process(pipe)
	if <-second.ended; second.err == nil {
		t.Fatal("two managers on one pipe")
	}
	time.Sleep(300 * time.Millisecond) // a manager saves in the background
	is(t, r.saved("work")[0], task.Running, "")
}

// TestThePipeGoesLast: who asked the manager to quit, an upgrade or an uninstall, goes on when
// the pipe is gone. The VMs and the records must be done then.
func TestThePipeGoesLast(t *testing.T) {
	r, pipe, started := newRig(t), testPipe(t), 0
	r.h.program = untilKilled
	if _, err := r.client(pipe, true, &started).Do(&Request{Op: OpTaskRun, Name: "work", Dir: r.project, Mode: "open", Argv: []string{"agent"}}, nil); err != nil {
		t.Fatal(err)
	}
	v := r.h.vms[1]
	v.set(func(v *fakeVM) { v.deaf = true })
	go func() { time.Sleep(500 * time.Millisecond); _ = v.Terminate() }() // it takes a moment to shut down
	r.ask(pipe, Request{Op: OpQuit})
	for {
		c, err := Dial(context.Background(), pipe)
		if errors.Is(err, ErrNotRunning) {
			break
		}
		if err == nil {
			_ = c.Close()
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !isClosed(v.gone) {
		t.Fatal("the VM still runs")
	}
	is(t, r.saved("work")[0], task.Interrupted, task.ManagerEnded)
	// The session is still there for the next manager.
	if ls := r.client(pipe, true, &started); started != 2 {
		t.Fatalf("%d managers", started)
	} else if rep, err := ls.Do(&Request{Op: OpList}, nil); err != nil || len(rep.Sessions) != 1 || rep.Sessions[0].Running {
		t.Fatalf("%+v %v", rep, err)
	}
}

// TestReplaceAJobBoundManager: a command from outside the job replaces it, if it is idle.
func TestReplaceAJobBoundManager(t *testing.T) {
	r, pipe, started := newRig(t), testPipe(t), 0
	r.h.bound.Store(true)
	first := r.process(pipe)
	waitPipe(t, pipe)
	_ = r.client(pipe, false, &started).Close() // from inside
	if started != 0 {
		t.Fatal("replaced from inside the job")
	}
	r.ask(pipe, Request{Op: OpRun, Name: "work", Kept: true, Dir: r.project, Mode: "open"})
	c := r.client(pipe, true, &started)
	if rep, err := c.Do(&Request{Op: OpTaskList}, nil); err != nil || started != 0 {
		t.Fatalf("under a session: %+v %v, %d started", rep, err, started)
	}
	_ = c.Close()
	r.ask(pipe, Request{Op: OpStop, Name: "work"})
	// Still bound here, as it is if that program's job is in another one: no endless circle.
	if _, err := r.client(pipe, true, &started).Do(&Request{Op: OpList}, nil); err != nil || started != 1 {
		t.Fatalf("%v, %d started", err, started)
	}
	if <-first.ended; first.err != nil {
		t.Fatal(first.err)
	}
}

// TestKeepTheManagerItStarted: a manager that this command started and that is bound all the
// same will be so again. The command uses it, or none would ever come to serve.
func TestKeepTheManagerItStarted(t *testing.T) {
	r, pipe, started := newRig(t), testPipe(t), 0
	r.h.bound.Store(true)
	if _, err := r.client(pipe, true, &started).Do(&Request{Op: OpList}, nil); err != nil || started != 1 {
		t.Fatalf("%v, %d started", err, started)
	}
}

func waitPipe(t *testing.T, pipe string) {
	t.Helper()
	for range 500 {
		if c, err := Dial(context.Background(), pipe); err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no manager")
}

// oldManager is the manager of v0.4: one request per connection, no protocol number, and a quit
// that asks nothing. It returns what it was asked.
func oldManager(t *testing.T, pipe string, sessions ...Info) (asked func() []Op) {
	t.Helper()
	l, err := listen(pipe)
	if err != nil {
		t.Fatal(err)
	}
	var ops []Op
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var req Request
			if json.NewDecoder(c).Decode(&req) == nil {
				ops = append(ops, req.Op)
				rep := Reply{}
				if req.Op == OpList {
					rep.Sessions = sessions
				}
				_ = json.NewEncoder(c).Encode(rep)
			}
			_ = c.Close()
			if req.Op == OpQuit {
				_ = l.Close()
			}
		}
	}()
	stop := func() []Op { _ = l.Close(); <-ended; return ops }
	t.Cleanup(func() { stop() })
	return stop
}

// TestOldManager: the manager of v0.4 is replaced when no session runs in it. Until then it
// goes on serving what it knows, or nobody could stop its sessions.
func TestOldManager(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		r, pipe, started := newRig(t), testPipe(t), 0
		asked := oldManager(t, pipe, Info{Name: "stopped"})
		if _, err := r.client(pipe, true, &started).Do(&Request{Op: OpTaskList}, nil); err != nil || started != 1 {
			t.Fatalf("%v, %d started", err, started)
		}
		if ops := asked(); !slices.Equal(ops, []Op{OpPing, OpList, OpQuit}) {
			t.Fatal(ops)
		}
	})
	t.Run("busy", func(t *testing.T) {
		r, pipe, started := newRig(t), testPipe(t), 0
		asked := oldManager(t, pipe, Info{Name: "stopped"}, Info{Name: "fix", Running: true}, Info{Name: "work", Running: true})
		c := r.client(pipe, true, &started)
		if _, err := c.Do(&Request{Op: OpTaskList}, nil); err == nil || !strings.Contains(err.Error(), "older hyperbutler") || !strings.Contains(err.Error(), "fix, work") {
			t.Fatalf("%v", err)
		}
		_ = c.Close()
		if _, err := r.client(pipe, true, &started).Do(&Request{Op: OpStop, Name: "fix"}, nil); err != nil {
			t.Fatal(err)
		}
		if ops := asked(); started != 0 || slices.Contains(ops, OpQuit) || slices.Contains(ops, OpTaskList) || !slices.Contains(ops, OpStop) {
			t.Fatalf("%v, %d started", ops, started)
		}
	})
}

// TestEveryNewRequestIsKnownToBe: a request that the manager of v0.4 does not know must not
// reach it.
func TestEveryNewRequestIsKnownToBe(t *testing.T) {
	old := []Op{OpRun, OpStart, OpStop, OpRemove, OpList, OpDiff, OpPrinted, OpApply, OpCommits, OpAllow, OpBlocked, OpTerm, OpPing, OpQuit}
	for _, op := range old {
		if op.needs() != 0 {
			t.Errorf("%s", op)
		}
	}
	for _, op := range []Op{OpApplyReview, OpQuitIfIdle, OpTaskRun, OpTaskStart, OpTaskList, OpTaskGet, OpTaskOutput, OpTaskStop} {
		if op.needs() != 1 {
			t.Errorf("%s", op)
		}
	}
}
