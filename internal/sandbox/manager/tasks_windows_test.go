//go:build windows

package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/sandbox/ctl"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/transport"
)

// taskTest runs f with a manager in a bubble whose clock runs ahead while everybody waits: the
// tests have the real limits, and hours pass at once.
func taskTest(t *testing.T, f func(t *testing.T, r *rig)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { f(t, newRig(t)) })
}

func (r *rig) sess(name string) *sess {
	r.t.Helper()
	s, err := r.m.find(name)
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

func (r *rig) vm(name string) *fakeVM {
	r.t.Helper()
	slot := r.sess(name).rec.Slot
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	return r.h.vms[slot]
}

// start starts program as a task without a limit in a session that runs.
func (r *rig) start(name string, program func(*fakeProcess) int32) *task.Record {
	r.t.Helper()
	return r.startLimit(name, 0, program)
}

func (r *rig) startLimit(name string, limit time.Duration, program func(*fakeProcess) int32) *task.Record {
	r.t.Helper()
	r.h.program = program
	rep := r.must(Request{Op: OpTaskStart, Name: name, Argv: []string{"agent", "do it"}, LimitSeconds: int64(limit / time.Second)})
	if rep.Task == nil || rep.Task.State == task.NotStarted {
		r.t.Fatalf("not started: %+v", rep.Task)
	}
	return rep.Task
}

func (r *rig) task(name string) *task.Record {
	r.t.Helper()
	return r.must(Request{Op: OpTaskGet, Name: name}).Task
}

// wait waits for the end of the session's newest task as `task wait` does, and until all of it
// is on disk.
func (r *rig) wait(name string) *task.Record {
	r.t.Helper()
	for range 100_000 {
		if t := r.must(Request{Op: OpTaskGet, Name: name, WaitMS: 60_000}).Task; t.State != task.Running {
			synctest.Wait()
			return t
		}
	}
	r.t.Fatal("the task does not end")
	return nil
}

// output reads all that is kept of the newest task's output, as `task logs --follow` does.
func (r *rig) output(name string) (start int64, _ []byte) {
	r.t.Helper()
	var out []byte
	for off := int64(0); ; {
		c := r.must(Request{Op: OpTaskOutput, Name: name, Offset: off, WaitMS: 60_000}).Output
		if len(c.Data) > task.MaxRead {
			r.t.Fatalf("%d bytes at once", len(c.Data))
		}
		if len(out) == 0 {
			start = c.At
		} else if c.At != off {
			r.t.Fatalf("asked for %d, got %d", off, c.At)
		}
		out = append(out, c.Data...)
		off = c.At + int64(len(c.Data))
		if c.Done && len(c.Data) == 0 {
			return start, out
		}
	}
}

// saved is what a next manager would find of a session's tasks.
func (r *rig) saved(name string) []*task.Record {
	r.t.Helper()
	recs, errs := task.NewStore(r.state).Load(name)
	if len(errs) != 0 {
		r.t.Fatal(errs)
	}
	return recs
}

func (r *rig) running(name string) bool {
	return info(r.sess(name)).Running
}

func is(t *testing.T, got *task.Record, s task.State, why task.Reason) {
	t.Helper()
	if got.State != s || got.Reason != why {
		t.Fatalf("%s %q, want %s %q: %+v", got.State, got.Reason, s, why, got)
	}
}

// hold opens a file so that nobody else can, as a virus scanner may, for d.
func hold(t *testing.T, path string, d time.Duration) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_ALWAYS, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(d)
		_ = windows.CloseHandle(h)
	}()
}

func TestTaskEndsWithItsCode(t *testing.T) {
	for _, code := range []int32{0, 7, 143, -5} {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			first := r.startLimit(n, time.Hour, func(p *fakeProcess) int32 {
				p.print("hello\r\n")
				p.sleep(90 * time.Second)
				p.print("bye")
				return code
			})
			is(t, first, task.Running, "")
			end := r.wait(n)
			is(t, end, task.Exited, "")
			if end.ExitCode == nil || *end.ExitCode != code || end.RanSeconds < 89 || end.RanSeconds > 91 || end.LimitSeconds != 3600 ||
				end.Task != 1 || end.Session != n || end.Ended.IsZero() || end.OutputBytes != 10 || end.OutputDropped != 0 || end.OutputGap {
				t.Fatalf("%+v", end)
			}
			if at, out := r.output(n); at != 0 || string(out) != "hello\r\nbye" {
				t.Fatalf("%d %q", at, out)
			}
			if recs := r.saved(n); len(recs) != 1 || recs[0].State != task.Exited || *recs[0].ExitCode != code || recs[0].OutputBytes != 10 {
				t.Fatalf("on disk: %+v", recs)
			}
			ls := r.must(Request{Op: OpList}).Sessions
			if !ls[0].Running || ls[0].Task == nil || ls[0].Task.State != task.Exited {
				t.Fatalf("%+v", ls)
			}
		})
	}
}

// TestStartReturnsAlike: what `run` and `start` get does not depend on how soon the task ends.
func TestStartReturnsAlike(t *testing.T) {
	for _, d := range []time.Duration{0, 500 * time.Millisecond, 1500 * time.Millisecond} {
		taskTest(t, func(t *testing.T, r *rig) {
			r.h.program = func(p *fakeProcess) int32 { p.sleep(d); return 1 }
			req := Request{Op: OpTaskRun, Dir: r.project, Mode: "open", Argv: []string{"agent"}}
			began := time.Now()
			rep := r.must(req)
			if rep.Session == nil || !rep.Session.Kept || rep.Files != 2 || rep.Task == nil || rep.Task.State == task.NotStarted {
				t.Fatalf("%+v", rep)
			}
			n := rep.Session.Name
			end := r.wait(n)
			if is(t, end, task.Exited, ""); *end.ExitCode != 1 {
				t.Fatalf("%+v", end)
			}
			rep = r.must(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}})
			if rep.Task.State == task.NotStarted || rep.Task.Task != 2 {
				t.Fatalf("%+v", rep.Task)
			}
			if took := time.Since(began) - d; took > time.Second {
				t.Fatalf("waited %s for the end of the task", took)
			}
		})
	}
}

// TestLongOutput: past 16 MiB the oldest output goes, and what is kept is exact.
func TestLongOutput(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		var all bytes.Buffer
		r.start(n, func(p *fakeProcess) int32 {
			for i := range 20 {
				piece := strings.Repeat(fmt.Sprintf("%07d\n", i), 1<<17)
				all.WriteString(piece)
				p.print(piece)
				p.sleep(time.Second)
			}
			return 0
		})
		end := r.wait(n)
		if end.OutputBytes != 20<<20 || end.OutputDropped != 4<<20 || end.OutputGap {
			t.Fatalf("%+v", end)
		}
		if at, out := r.output(n); at != 4<<20 || !bytes.Equal(out, all.Bytes()[at:]) {
			t.Fatalf("%d bytes from %d on", len(out), at)
		}
	})
}

// TestSlowDisk: a disk that takes nothing for 6 s costs neither output nor the connection.
func TestSlowDisk(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		hold(t, filepath.Join(r.state, n+".task-1.out-0"), 6*time.Second)
		var all strings.Builder
		r.start(n, func(p *fakeProcess) int32 {
			for i := range 100 {
				piece := strings.Repeat(fmt.Sprintf("%07d\n", i), 1<<12)
				all.WriteString(piece)
				p.print(piece)
				p.sleep(50 * time.Millisecond)
			}
			return 0
		})
		is(t, r.wait(n), task.Exited, "")
		if _, out := r.output(n); string(out) != all.String() {
			t.Fatalf("%d bytes of %d", len(out), all.Len())
		}
		if v := r.vm(n); v.seen().attached != 0 {
			t.Fatalf("connected again %d times", v.seen().attached)
		}
	})
}

// TestBrokenConnection: nothing is lost or repeated while the guest still has all that was
// printed, and otherwise the record says that something may be.
func TestBrokenConnection(t *testing.T) {
	line := "\rworking..." // repeats, so an overlap proves nothing
	for name, tc := range map[string]struct {
		before, away int
		gap          bool
	}{
		"below 64 KiB":              {100, 200, false},
		"above 64 KiB":              {10_000, 100, true},
		"64 KiB while disconnected": {10, 10_000, true},
	} {
		t.Run(name, func(t *testing.T) {
			taskTest(t, func(t *testing.T, r *rig) {
				n := r.run("work")
				r.start(n, func(p *fakeProcess) int32 {
					p.print("start" + strings.Repeat(line, tc.before))
					p.t.drop()
					p.print(strings.Repeat(line, tc.away))
					p.sleep(time.Minute)
					p.t.drop()
					p.sleep(time.Minute)
					p.print("end")
					return 3
				})
				end := r.wait(n)
				if is(t, end, task.Exited, ""); *end.ExitCode != 3 || end.OutputGap != tc.gap {
					t.Fatalf("%+v", end)
				}
				_, out := r.output(n)
				if want := "start" + strings.Repeat(line, tc.before+tc.away) + "end"; !tc.gap && string(out) != want {
					t.Fatalf("%d bytes, want %d", len(out), len(want))
				}
				if !strings.HasPrefix(string(out), "start") || !strings.HasSuffix(string(out), line+"end") {
					t.Fatal("the start or the end is missing")
				}
				if v := r.vm(n); v.seen().attached != 2 {
					t.Fatalf("connected again %d times", v.seen().attached)
				}
				if got := len(r.vm(n).seen().started); got != 1 {
					t.Fatalf("the command was sent %d times", got)
				}
			})
		})
	}
}

// TestLostTerminal: a terminal that the guest does not know any more ends the task, not the VM.
func TestLostTerminal(t *testing.T) {
	t.Run("the exit code was lost", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			v := r.vm(n)
			v.terminals.loseExit = true
			r.start(n, func(p *fakeProcess) int32 { p.print("x"); p.sleep(time.Minute); return 0 })
			end := r.wait(n)
			if is(t, end, task.Exited, ""); *end.ExitCode != -1 || end.OutputBytes != 1 {
				t.Fatalf("%+v", end)
			}
			if !r.running(n) || v.seen().asked != 0 || !v.seen().cut.IsZero() {
				t.Fatal("the VM went with it")
			}
		})
	})
	t.Run("sbxd was killed", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.start(n, untilKilled)
			v := r.vm(n)
			p := v.terminals.get("task-1")
			v.terminals.forget("task-1")
			is(t, r.wait(n), task.Interrupted, task.TerminalLost)
			<-p.ended
			if !r.running(n) || v.seen().open != 0 {
				t.Fatalf("running %v, %d terminals", r.running(n), v.seen().open)
			}
		})
	})
	t.Run("the stop script cannot run", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.h.stopper = func(*fakeVM) int32 { return 127 }
			r.start(n, untilKilled)
			v := r.vm(n)
			v.set(func(v *fakeVM) { v.deaf = true })
			v.terminals.forget("task-1")
			lost := time.Now()
			// The guest answers all the time, so nothing may say that it does not.
			time.Sleep(silentLimit + 10*time.Second)
			now := r.task(n)
			if is(t, now, task.Running, ""); !strings.Contains(now.Detail, "lost the task's terminal") || strings.Contains(now.Detail, "not answer") {
				t.Fatalf("%+v", now)
			}
			is(t, r.wait(n), task.Interrupted, task.TerminalLost)
			if d := v.seen().cut.Sub(lost); d < silentLimit || d > silentLimit+5*time.Second || r.running(n) {
				t.Fatalf("cut after %s", d)
			}
		})
	})
	t.Run("the limit passes meanwhile", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.h.stopper = func(*fakeVM) int32 { return task.StopLeft }
			began := time.Now()
			r.startLimit(n, time.Minute, untilKilled)
			v := r.vm(n)
			v.set(func(v *fakeVM) { v.deaf = true })
			v.terminals.forget("task-1")
			limited(t, r, n, v, time.Minute, began)
		})
	})
	t.Run("the stop script needs two runs", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			var runs atomic.Int32
			r.h.stopper = func(v *fakeVM) int32 {
				if runs.Add(1) == 1 {
					stopScript(v)
					return task.StopLeft
				}
				return stopScript(v)
			}
			r.start(n, untilKilled)
			r.vm(n).terminals.forget("task-1")
			is(t, r.wait(n), task.Interrupted, task.TerminalLost)
			if runs.Load() != 2 || !r.running(n) {
				t.Fatalf("%d runs, running %v", runs.Load(), r.running(n))
			}
		})
	})
}

// failingStop starts a `sandbox stop` that fails after endWait: neither the guest nor the
// broker does it.
func (r *rig) failingStop(name string) (failed <-chan error) {
	r.t.Helper()
	r.vm(name).set(func(v *fakeVM) { v.deaf = true })
	r.h.silent.Store(true)
	r.t.Cleanup(func() { r.h.silent.Store(false) })
	done := make(chan error, 1)
	go func() {
		_, err := r.do(Request{Op: OpStop, Name: name})
		done <- err
	}()
	synctest.Wait()
	return done
}

// TestLostTerminalDuringAFailingStop: the stop script runs once meanwhile, and what it did is
// not forgotten when the session stays.
func TestLostTerminalDuringAFailingStop(t *testing.T) {
	for name, broken := range map[string]bool{"it ends the program": false, "it cannot run at first": true} {
		t.Run(name, func(t *testing.T) {
			taskTest(t, func(t *testing.T, r *rig) {
				n := r.run("work")
				var cannot atomic.Bool
				cannot.Store(broken)
				r.h.stopper = func(v *fakeVM) int32 {
					if cannot.Load() {
						return 127
					}
					return stopScript(v)
				}
				r.start(n, untilKilled)
				failed := r.failingStop(n)
				v := r.vm(n)
				v.terminals.forget("task-1")
				time.Sleep(endWait - time.Second)
				is(t, r.task(n), task.Running, "")
				if got := len(v.seen().started); got != 2 {
					t.Fatalf("%d terminals started", got)
				}
				cannot.Store(false)
				if err := <-failed; err == nil {
					t.Fatal("stopped")
				}
				is(t, r.wait(n), task.Interrupted, task.TerminalLost)
				if !r.running(n) || !v.seen().cut.IsZero() {
					t.Fatal("the VM went with it")
				}
			})
		})
	}
}

// TestTaskStopDuringAFailingStop: a program that has ended does not "still run" because its
// session is being stopped.
func TestTaskStopDuringAFailingStop(t *testing.T) {
	for name, tc := range map[string]struct {
		program func(*fakeProcess) int32
		lose    bool
		state   task.State
		why     task.Reason
	}{
		"task stop ends it":    {untilKilled, false, task.Stopped, ""},
		"it ended before":      {func(p *fakeProcess) int32 { p.sleep(5 * time.Second); return 7 }, false, task.Exited, ""},
		"its terminal is lost": {untilKilled, true, task.Interrupted, task.TerminalLost},
	} {
		t.Run(name, func(t *testing.T) {
			taskTest(t, func(t *testing.T, r *rig) {
				n := r.run("work")
				r.start(n, tc.program)
				failed := r.failingStop(n)
				if tc.lose {
					r.vm(n).terminals.forget("task-1")
				}
				time.Sleep(10 * time.Second)
				began := time.Now()
				now := r.must(Request{Op: OpTaskStop, Name: n}).Task
				if is(t, now, task.Running, ""); !strings.Contains(now.Detail, "the program has ended") || time.Since(began) > stopWait {
					t.Fatalf("after %s: %+v", time.Since(began), now)
				}
				if err := <-failed; err == nil {
					t.Fatal("stopped")
				}
				synctest.Wait()
				end := r.task(n)
				if is(t, end, tc.state, tc.why); end.Detail != "" || end.ExitCode != nil && *end.ExitCode != 7 {
					t.Fatalf("%+v", end)
				}
			})
		})
	}
}

// TestTaskStopEndsWhatWasLeft: a program that `task stop` ended does not "still run" because
// the task's connection cannot tell.
func TestTaskStopEndsWhatWasLeft(t *testing.T) {
	// leaves makes the stop script end nothing until the returned value is false.
	leaves := func(r *rig) *atomic.Bool {
		var left atomic.Bool
		left.Store(true)
		r.h.stopper = func(v *fakeVM) int32 {
			if left.Load() {
				return task.StopLeft
			}
			return stopScript(v)
		}
		return &left
	}
	ran := func(t *testing.T, end *task.Record, want int64) {
		t.Helper()
		if end.RanSeconds < want-2 || end.RanSeconds > want+2 || end.Detail != "" || end.ExitCode != nil {
			t.Fatalf("%+v", end)
		}
	}
	t.Run("its terminal is lost during a failing stop", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			left := leaves(r)
			r.start(n, untilKilled)
			failed := r.failingStop(n)
			v := r.vm(n)
			v.terminals.forget("task-1")
			time.Sleep(10 * time.Second)
			left.Store(false)
			began := time.Now()
			now := r.must(Request{Op: OpTaskStop, Name: n}).Task
			if is(t, now, task.Running, ""); !strings.Contains(now.Detail, "the program has ended") || time.Since(began) >= stopWait {
				t.Fatalf("after %s: %+v", time.Since(began), now)
			}
			if err := <-failed; err == nil {
				t.Fatal("stopped")
			}
			synctest.Wait()
			end := r.task(n)
			is(t, end, task.Stopped, "")
			ran(t, end, 10)
			if got := len(v.seen().started); got != 3 || !r.running(n) {
				t.Fatalf("%d terminals started, running %v", got, r.running(n))
			}
		})
	})
	t.Run("its terminal is lost", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			left := leaves(r)
			r.start(n, untilKilled)
			v := r.vm(n)
			v.terminals.forget("task-1")
			time.Sleep(40 * time.Second) // the next try is more than stopWait away
			left.Store(false)
			before := len(v.seen().started)
			end := r.must(Request{Op: OpTaskStop, Name: n}).Task
			is(t, end, task.Stopped, "")
			ran(t, end, 40)
			time.Sleep(time.Minute)
			if got := len(v.seen().started); got != before+1 || !r.running(n) {
				t.Fatalf("%d terminals started after %d, running %v", got, before, r.running(n))
			}
		})
	})
	t.Run("its connection is broken", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.start(n, untilKilled)
			v := r.vm(n)
			v.set(func(v *fakeVM) { v.down = true })
			v.terminals.get("task-1").drop()
			time.Sleep(82 * time.Second) // the next try is more than stopWait away
			v.set(func(v *fakeVM) { v.down = false })
			end := r.must(Request{Op: OpTaskStop, Name: n}).Task
			is(t, end, task.Stopped, "")
			ran(t, end, 82)
		})
	})
}

func TestTaskStop(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.start(n, untilKilled)
		r.guest(n, "a.txt", "work\n")
		rep := r.must(Request{Op: OpTaskStop, Name: n, Task: 1})
		is(t, rep.Task, task.Stopped, "")
		synctest.Wait()
		if v := r.vm(n); !r.running(n) || v.seen().open != 0 {
			t.Fatal("the session went with it, or a terminal is left")
		}
		if rep := r.must(Request{Op: OpDiff, Name: n}); item(rep, "a.txt") == nil {
			t.Fatal("the changes cannot be read")
		}
		// Again, on a task that has ended.
		is(t, r.must(Request{Op: OpTaskStop, Name: n}).Task, task.Stopped, "")
		if got := len(r.vm(n).seen().started); got != 2 {
			t.Fatalf("%d terminals started", got)
		}
	})
}

// TestTaskStopFails: a program that hides from the script goes on, and so does its task. If it
// then ends by itself, it was not stopped.
func TestTaskStopFails(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.h.stopper = func(*fakeVM) int32 { return task.StopNone }
		r.start(n, func(p *fakeProcess) int32 { p.sleep(time.Hour); return 5 })
		began := time.Now()
		_, err := r.do(Request{Op: OpTaskStop, Name: n})
		if err == nil || !strings.Contains(err.Error(), "sandbox stop "+n) || time.Since(began) != stopWait {
			t.Fatalf("%v after %s", err, time.Since(began))
		}
		is(t, r.task(n), task.Running, "")
		end := r.wait(n)
		if is(t, end, task.Exited, ""); *end.ExitCode != 5 {
			t.Fatalf("%+v", end)
		}
	})
}

// TestTaskStopLosesItsConnection: the stop script's own connection breaks too. Its exit code
// is fetched all the same, or its terminal would count as one of eight for good.
func TestTaskStopLosesItsConnection(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		v := r.vm(n)
		r.h.stopper = func(v *fakeVM) int32 {
			time.Sleep(time.Second)
			v.terminals.get("stop-1").drop()
			return stopScript(v)
		}
		r.start(n, untilKilled)
		is(t, r.must(Request{Op: OpTaskStop, Name: n}).Task, task.Stopped, "")
		time.Sleep(time.Minute)
		if v.seen().open != 0 || v.seen().attached != 1 {
			t.Fatalf("%+v", v.seen())
		}
	})
}

// TestNoRoomForATerminal: with all eight terminals open, start and stop fail and say why.
func TestNoRoomForATerminal(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		shell := func() {
			c, _, err := r.m.Term(context.Background(), &Request{Op: OpTerm, Name: n})
			if err != nil {
				t.Fatal(err)
			}
			_ = c.Close()
			synctest.Wait()
		}
		for range ctl.MaxTerminals - 1 {
			shell()
		}
		r.start(n, untilKilled)
		_, err := r.do(Request{Op: OpTaskStop, Name: n})
		if err == nil || !strings.Contains(err.Error(), "already has 8 terminals") || !strings.Contains(err.Error(), "sandbox stop "+n) {
			t.Fatalf("%v", err)
		}
		is(t, r.task(n), task.Running, "")
		close(r.vm(n).terminals.get("task-1").kill)
		is(t, r.wait(n), task.Exited, "")
		shell()
		rep := r.must(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}})
		is(t, rep.Task, task.NotStarted, "")
		if !strings.Contains(rep.Task.Detail, "already has 8 terminals") {
			t.Fatalf("%+v", rep.Task)
		}
		synctest.Wait()
		if recs := r.saved(n); len(recs) != 2 || recs[1].State != task.NotStarted {
			t.Fatalf("on disk: %+v", recs)
		}
	})
}

// limited checks when a task's VM went that ignored its limit.
func limited(t *testing.T, r *rig, n string, v *fakeVM, limit time.Duration, began time.Time) {
	t.Helper()
	is(t, r.wait(n), task.TimeLimit, "")
	if d := v.seen().cut.Sub(began) - limit; v.seen().cut.IsZero() || d < -time.Second || d > 5*time.Second {
		t.Fatalf("the network was cut %s after the limit", d)
	}
	if d := time.Since(began) - limit; d > 60*time.Second+maxTaskWait {
		t.Fatalf("the VM was gone %s after the limit", d)
	}
	if r.running(n) || !r.h.disks[r.sess(n).rec.Slot] {
		t.Fatal("the VM is still there, or the disk is not")
	}
}

// TestLimit: a guest that says it shuts down and does not is ended by the host (REQ-SBX-012).
func TestLimit(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		v := r.vm(n)
		v.set(func(v *fakeVM) { v.deaf = true })
		began := time.Now()
		r.startLimit(n, time.Minute, untilKilled)
		r.guest(n, "a.txt", "work\n")
		limited(t, r, n, v, time.Minute, began)
		r.must(Request{Op: OpStart, Name: n})
		if rep := r.must(Request{Op: OpDiff, Name: n}); item(rep, "a.txt") == nil {
			t.Fatal("the work is gone")
		}
		if v := r.vm(n); len(v.seen().started) != 0 {
			t.Fatal("the task was started again")
		}
	})
}

// TestLimitAndStopDuringADiff: a review that the guest holds up holds up neither.
func TestLimitAndStopDuringADiff(t *testing.T) {
	stalled := func(r *rig, n string) (*fakeVM, chan error) {
		v := r.vm(n)
		v.set(func(v *fakeVM) { v.stall = true })
		done := make(chan error, 1)
		go func() {
			_, err := r.do(Request{Op: OpDiff, Name: n})
			done <- err
		}()
		synctest.Wait()
		return v, done
	}
	t.Run("limit", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			began := time.Now()
			r.startLimit(n, time.Minute, untilKilled)
			time.Sleep(55 * time.Second) // the review gives up after a minute without an answer
			v, done := stalled(r, n)
			v.set(func(v *fakeVM) { v.deaf = true })
			limited(t, r, n, v, time.Minute, began)
			if err := <-done; err == nil || time.Since(began) > 3*time.Minute {
				t.Fatalf("%v after %s", err, time.Since(began))
			}
		})
	})
	t.Run("stop", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.start(n, untilKilled)
			_, done := stalled(r, n)
			began := time.Now()
			if ls := r.must(Request{Op: OpTaskList}).Tasks; len(ls) != 1 {
				t.Fatalf("%+v", ls)
			}
			is(t, r.must(Request{Op: OpTaskStop, Name: n}).Task, task.Stopped, "")
			if time.Since(began) > time.Second || len(done) != 0 {
				t.Fatalf("it waited %s for the diff", time.Since(began))
			}
			_ = r.vm(n).Terminate() // or the diff takes ten minutes
			<-done
		})
	})
}

// TestLimitWithASilentBroker: the network is cut at once. The VM is kept, and asked for, until
// the broker answers, and only then does the task read as ended. The other session goes on.
func TestLimitWithASilentBroker(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n, other := r.run("work"), r.run("other")
		r.start(other, untilKilled)
		v := r.vm(n)
		v.set(func(v *fakeVM) { v.deaf = true })
		began := time.Now()
		// The guest reports the program's end while the VM is still there.
		r.startLimit(n, time.Minute, func(p *fakeProcess) int32 { p.sleep(90 * time.Second); return 0 })
		r.h.silent.Store(true)
		time.Sleep(3*time.Minute + 500*time.Millisecond)
		if d := v.seen().cut.Sub(began) - time.Minute; v.seen().cut.IsZero() || d > 5*time.Second {
			t.Fatalf("the network was cut %s after the limit", d)
		}
		now := r.task(n)
		if is(t, now, task.Running, ""); !strings.Contains(now.Detail, "limit") || !strings.Contains(now.Detail, "network is cut") {
			t.Fatalf("%+v", now)
		}
		if v.seen().asked < 90 || v.seen().released || !r.running(n) {
			t.Fatalf("asked %d times, let go: %v", v.seen().asked, v.seen().released)
		}
		if _, err := r.do(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}}); err == nil {
			t.Fatal("started another task in a VM that is being ended")
		}
		r.h.silent.Store(false)
		time.Sleep(2 * time.Second)
		if end := r.task(n); end.Detail != "" {
			t.Fatalf("%+v", end)
		} else {
			is(t, end, task.TimeLimit, "")
		}
		if is(t, r.task(other), task.Running, ""); !r.running(other) || !r.vm(other).cut.IsZero() {
			t.Fatal("the other session went too")
		}
	})
}

// TestStopWithASilentBroker: stop fails, and keeps the VM for the next one.
func TestStopWithASilentBroker(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		v := r.vm(n)
		v.set(func(v *fakeVM) { v.deaf = true })
		r.start(n, untilKilled)
		r.h.silent.Store(true)
		began := time.Now()
		if _, err := r.do(Request{Op: OpStop, Name: n}); err == nil || v.seen().released || !r.running(n) || time.Since(began) != endWait {
			t.Fatalf("%v after %s, let go: %v", err, time.Since(began), v.seen().released)
		}
		is(t, r.task(n), task.Running, "")
		r.h.silent.Store(false)
		r.must(Request{Op: OpStop, Name: n})
		is(t, r.task(n), task.Interrupted, task.SessionStopped)
	})
}

// TestAfterAStopThatFailed: a session that a failed stop left running ends its tasks as if
// nobody had asked for that stop.
func TestAfterAStopThatFailed(t *testing.T) {
	// failed starts a task and stops its session while neither the guest nor the broker does it.
	failed := func(t *testing.T, r *rig, limit time.Duration, program func(*fakeProcess) int32) (string, *fakeVM) {
		t.Helper()
		n := r.run("work")
		v := r.vm(n)
		v.set(func(v *fakeVM) { v.deaf = true })
		r.startLimit(n, limit, program)
		r.h.silent.Store(true)
		if _, err := r.do(Request{Op: OpStop, Name: n}); err == nil {
			t.Fatal("stopped")
		}
		is(t, r.task(n), task.Running, "")
		return n, v
	}
	t.Run("task stop", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n, _ := failed(t, r, 0, untilKilled)
			is(t, r.must(Request{Op: OpTaskStop, Name: n}).Task, task.Stopped, "")
		})
	})
	t.Run("the program ends", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n, _ := failed(t, r, time.Hour, func(p *fakeProcess) int32 { p.sleep(5 * time.Minute); return 0 })
			time.Sleep(4 * time.Minute)
			end := r.task(n)
			if is(t, end, task.Exited, ""); *end.ExitCode != 0 {
				t.Fatalf("%+v", end)
			}
			if synctest.Wait(); r.h.awake.Load() != 0 {
				t.Fatal("the PC is still kept awake")
			}
			if rec := r.start(n, untilKilled); rec.Task != 2 {
				t.Fatalf("%+v", rec)
			}
		})
	})
	t.Run("the program ends during the stop", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.vm(n).set(func(v *fakeVM) { v.deaf = true })
			r.start(n, func(p *fakeProcess) int32 { p.sleep(30 * time.Second); return 7 })
			r.h.silent.Store(true)
			if _, err := r.do(Request{Op: OpStop, Name: n}); err == nil {
				t.Fatal("stopped")
			}
			synctest.Wait()
			end := r.task(n)
			if is(t, end, task.Exited, ""); *end.ExitCode != 7 {
				t.Fatalf("%+v", end)
			}
		})
	})
	t.Run("the program ends during the stop, then the limit passes", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.startLimit(n, time.Minute, func(p *fakeProcess) int32 { p.sleep(30 * time.Second); return 7 })
			if err := <-r.failingStop(n); err == nil {
				t.Fatal("stopped")
			}
			r.h.silent.Store(false)
			end := r.wait(n)
			if is(t, end, task.Exited, ""); *end.ExitCode != 7 || end.RanSeconds < 29 || end.RanSeconds > 31 {
				t.Fatalf("%+v", end)
			}
			if v := r.vm(n); !r.running(n) || !v.seen().cut.IsZero() {
				t.Fatal("the VM went with it")
			}
		})
	})
	for name, limit := range map[string]time.Duration{"the limit passes": 10 * time.Minute, "the limit passes during the stop": time.Minute} {
		t.Run(name, func(t *testing.T) {
			taskTest(t, func(t *testing.T, r *rig) {
				began := time.Now()
				n, v := failed(t, r, limit, untilKilled)
				r.h.silent.Store(false)
				limited(t, r, n, v, limit, began)
			})
		})
	}
	t.Run("the VM ends", func(t *testing.T) {
		taskTest(t, func(t *testing.T, r *rig) {
			n, v := failed(t, r, 0, untilKilled)
			r.h.silent.Store(false)
			_ = v.Terminate()
			is(t, r.wait(n), task.Interrupted, task.VMEnded)
		})
	})
}

// TestLimitCountsAwakeTime: a PC that sleeps for eight hours uses up a second of the limit.
func TestLimitCountsAwakeTime(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		var slept, looks atomic.Int64
		r.m.now = func() time.Time { looks.Add(1); return time.Now().Add(time.Duration(slept.Load())) }
		n := r.run("work")
		v := r.vm(n)
		began := time.Now()
		r.startLimit(n, time.Hour, untilKilled)
		time.Sleep(30*time.Minute + 500*time.Millisecond)
		slept.Store(int64(8 * time.Hour))
		time.Sleep(29 * time.Minute)
		if got := r.task(n); got.State != task.Running || got.RanSeconds < 59*60-1 || got.RanSeconds > 59*60+5 {
			t.Fatalf("%+v", got)
		}
		limited(t, r, n, v, time.Hour, began)
		if looks.Load() < 3500 {
			t.Fatalf("looked at the clock %d times", looks.Load())
		}
	})
}

// TestUnreachable: a guest that does not answer for two minutes is ended, and one that answers
// again in time is not.
func TestUnreachable(t *testing.T) {
	for _, d := range []time.Duration{time.Minute, time.Hour} {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.start(n, func(p *fakeProcess) int32 { p.sleep(10 * time.Minute); return 0 })
			v := r.vm(n)
			v.set(func(v *fakeVM) { v.down = true })
			v.terminals.get("task-1").drop()
			began := time.Now()
			go func() {
				select {
				case <-time.After(d):
				case <-v.gone:
				}
				v.set(func(v *fakeVM) { v.down = false })
			}()
			end := r.wait(n)
			if d < silentLimit {
				is(t, end, task.Exited, "")
				return
			}
			is(t, end, task.Interrupted, task.Unreachable)
			if d := v.seen().cut.Sub(began); d < silentLimit || d > silentLimit+5*time.Second || r.running(n) {
				t.Fatalf("cut after %s", d)
			}
		})
	}
}

// TestUnreachableWhileThePCSleeps: a guest that cannot be reached in the moments that Modern
// Standby lets programs run has not been silent for two minutes. One that stays away once the
// PC is awake has.
func TestUnreachableWhileThePCSleeps(t *testing.T) {
	for _, back := range []bool{true, false} {
		taskTest(t, func(t *testing.T, r *rig) {
			var slept atomic.Int64
			r.m.now = func() time.Time { return time.Now().Add(time.Duration(slept.Load())) }
			n := r.run("work")
			r.start(n, untilKilled)
			v := r.vm(n)
			v.set(func(v *fakeVM) { v.down = true })
			v.terminals.get("task-1").drop()
			for range 960 { // eight hours
				slept.Add(int64(27 * time.Second))
				time.Sleep(3 * time.Second)
			}
			is(t, r.task(n), task.Running, "")
			if !v.seen().cut.IsZero() || !r.running(n) {
				t.Fatal("the VM was ended in the PC's sleep")
			}
			v.set(func(v *fakeVM) { v.down = !back })
			time.Sleep(silentLimit + 5*time.Second)
			if back {
				is(t, r.task(n), task.Running, "")
				return
			}
			is(t, r.wait(n), task.Interrupted, task.Unreachable)
		})
	}
}

// TestHungGuest: a guest can stop answering and leave the task's connection open. It counts as
// silent then, and a program that only prints nothing does not. The connections of its bad time
// stay dead, so only a new question finds out that it answers again.
func TestHungGuest(t *testing.T) {
	for _, d := range []time.Duration{0, 80 * time.Second, time.Hour} {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.start(n, func(p *fakeProcess) int32 { p.sleep(20 * time.Minute); return 0 })
			v := r.vm(n)
			time.Sleep(5 * time.Minute)
			v.set(func(v *fakeVM) { v.hung = d > 0 })
			began := time.Now()
			go func() {
				select {
				case <-time.After(d):
				case <-v.gone:
				}
				v.set(func(v *fakeVM) { v.hung = false })
			}()
			end := r.wait(n)
			if d < silentLimit {
				if is(t, end, task.Exited, ""); v.seen().attached != 0 || end.OutputGap {
					t.Fatalf("connected again %d times: %+v", v.seen().attached, end)
				}
				return
			}
			is(t, end, task.Interrupted, task.Unreachable)
			if d := v.seen().cut.Sub(began); d < silentLimit-time.Second || d > silentLimit+2*probeEvery+5*time.Second || r.running(n) {
				t.Fatalf("cut after %s", d)
			}
		})
	}
}

// TestSlowGuest: a guest that takes long to answer does answer, whether it is asked about a
// quiet task, for the terminal of a broken connection, or to end what is left of a task whose
// terminal it lost. One that takes for ever is ended within about three minutes, also if it
// froze right after the task had printed.
func TestSlowGuest(t *testing.T) {
	for _, terminal := range []string{"kept", "dropped", "lost"} {
		for _, lag := range []time.Duration{15 * time.Second, 40 * time.Second, 110 * time.Second, 1000 * time.Hour} {
			t.Run(fmt.Sprintf("%s, %s", lag, terminal), func(t *testing.T) {
				taskTest(t, func(t *testing.T, r *rig) {
					n := r.run("work")
					r.start(n, func(p *fakeProcess) int32 {
						p.sleep(5*time.Minute + time.Second)
						p.print("x")
						p.sleep(20 * time.Minute)
						return 0
					})
					v := r.vm(n)
					time.Sleep(5*time.Minute + 2*time.Second)
					v.set(func(v *fakeVM) { v.lag = lag })
					switch terminal {
					case "dropped":
						v.terminals.get("task-1").drop()
					case "lost":
						v.terminals.forget("task-1")
					}
					began := time.Now()
					end := r.wait(n)
					if lag < silentLimit && terminal == "lost" {
						is(t, end, task.Interrupted, task.TerminalLost)
						if v := v.seen(); !v.cut.IsZero() || len(v.started) != 2 || v.open != 0 || !r.running(n) {
							t.Fatalf("cut %s, %d terminals started, %d open, running %v", v.cut, len(v.started), v.open, r.running(n))
						}
						return
					}
					if lag < silentLimit {
						if is(t, end, task.Exited, ""); *end.ExitCode != 0 || end.OutputBytes != 1 || !r.running(n) {
							t.Fatalf("%+v", end)
						}
						return
					}
					is(t, end, task.Interrupted, task.Unreachable)
					most := silentLimit + 5*time.Second
					if terminal == "kept" {
						most += 2 * probeEvery
					}
					if d := v.seen().cut.Sub(began); d < silentLimit-time.Second || d > most || r.running(n) {
						t.Fatalf("cut after %s", d)
					}
				})
			})
		}
	}
}

// TestMuchOutputBeforeTheFirstFrame: a program can print more than the guest keeps before the
// guest shows its terminal. The record says that some may be missing.
func TestMuchOutputBeforeTheFirstFrame(t *testing.T) {
	for size, gap := range map[int]bool{ctl.MaxData - 2: false, 2 * ctl.MaxData: true} {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.vm(n).terminals.late = time.Second
			r.start(n, func(p *fakeProcess) int32 {
				p.print(strings.Repeat("x", size))
				p.sleep(time.Minute)
				return 0
			})
			end := r.wait(n)
			if end.OutputGap != gap || !gap && end.OutputBytes != int64(size) {
				t.Fatalf("%d bytes: %+v", size, end)
			}
		})
	}
}

// killed copies the manager's folder as a killed one would leave it, and starts a manager on
// the copy.
func (r *rig) killed(change func(dir string)) *rig {
	r.t.Helper()
	k := &rig{t: r.t, h: r.h, project: r.project, state: r.t.TempDir()}
	if err := os.CopyFS(k.state, os.DirFS(r.state)); err != nil {
		r.t.Fatal(err)
	}
	r.m.Close()
	if change != nil {
		change(k.state)
	}
	k.reload()
	r.t.Cleanup(func() { k.m.Close() })
	return k
}

// TestManagerKilled: the next manager says so, starts nothing again, and has the work.
func TestManagerKilled(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.start(n, func(p *fakeProcess) int32 { p.print("before"); return 4 })
		r.wait(n)
		r.start(n, func(p *fakeProcess) int32 {
			p.print("saved with the record")
			p.sleep(90 * time.Second)
			p.print(" and after it")
			return untilKilled(p)
		})
		r.guest(n, "a.txt", "work\n")
		time.Sleep(100 * time.Second)
		k := r.killed(nil)
		synctest.Wait()
		ls := k.must(Request{Op: OpTaskList, Name: n}).Tasks
		if len(ls) != 2 {
			t.Fatalf("%+v", ls)
		}
		is(t, ls[0], task.Exited, "")
		is(t, ls[1], task.Interrupted, task.ManagerEnded)
		if want := int64(len("saved with the record and after it")); !ls[1].Ended.IsZero() || ls[1].OutputBytes != want || ls[1].OutputDropped != 0 || ls[1].RanSeconds < 59 {
			t.Fatalf("%+v", ls[1])
		}
		if saved := k.saved(n); saved[1].State != task.Interrupted {
			t.Fatalf("on disk: %+v", saved[1])
		}
		if _, out := k.output(n); string(out) != "saved with the record and after it" {
			t.Fatalf("%q", out)
		}
		boots := r.h.boots
		k.must(Request{Op: OpStart, Name: n})
		if v := k.vm(n); r.h.boots != boots+1 || len(v.seen().started) != 0 {
			t.Fatal("the next manager started something by itself")
		}
		if rep := k.must(Request{Op: OpDiff, Name: n}); item(rep, "a.txt") == nil {
			t.Fatal("the work is gone")
		}
		if rec := k.start(n, func(*fakeProcess) int32 { return 0 }); rec.Task != 3 {
			t.Fatalf("task %d", rec.Task)
		}
	})
}

// TestStrayTaskFiles: files of a session that is gone go, unless they may belong to one whose
// record cannot be read.
func TestStrayTaskFiles(t *testing.T) {
	for _, broken := range []bool{false, true} {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run("work")
			r.start(n, func(p *fakeProcess) int32 { p.print("x"); return 0 })
			r.wait(n)
			k := r.killed(func(dir string) {
				if broken {
					if err := os.WriteFile(filepath.Join(dir, n+".json"), []byte("{"), 0o600); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Remove(filepath.Join(dir, n+".json")); err != nil {
					t.Fatal(err)
				}
			})
			left, err := filepath.Glob(filepath.Join(k.state, "*.task-*"))
			if want := map[bool]int{true: 3, false: 0}[broken]; err != nil || len(left) != want {
				t.Fatalf("broken record %v: %v, %v", broken, left, err)
			}
			if ls := k.must(Request{Op: OpTaskList}).Tasks; len(ls) != 0 {
				t.Fatalf("%+v", ls)
			}
		})
	}
}

func TestOneTaskAtATime(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.start(n, untilKilled)
		if _, err := r.do(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}}); err == nil || !strings.Contains(err.Error(), n+"/1 still runs") {
			t.Fatalf("%v", err)
		}
		if got := len(r.vm(n).seen().started); got != 1 {
			t.Fatalf("%d terminals", got)
		}
		r.must(Request{Op: OpTaskStop, Name: n})
		if rec := r.start(n, untilKilled); rec.Task != 2 {
			t.Fatalf("%+v", rec)
		}
		is(t, r.must(Request{Op: OpTaskGet, Name: n, Task: 1}).Task, task.Stopped, "")
		is(t, r.task(n), task.Running, "")
	})
}

// TestTasksKeepNoSecret: no value of a variable, and no argument that looks like a token, gets
// into a file or a reply; and nothing is left after rm.
func TestTasksKeepNoSecret(t *testing.T) {
	const value, token = "the-value-of-the-variable", "ghp_" + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	taskTest(t, func(t *testing.T, r *rig) {
		var log bytes.Buffer
		r.m.log = slog.New(slog.NewTextHandler(&log, nil))
		r.h.program = func(p *fakeProcess) int32 { p.print("x"); p.sleep(time.Hour); return 0 }
		rep := r.must(Request{Op: OpTaskRun, Name: "work", Dir: r.project, Mode: "open",
			Argv: []string{"agent", "--token", "hunter2-hunter2", token}, Env: []string{"MY_NAME=" + value}})
		if !slices.Equal(rep.Task.EnvNames, []string{"MY_NAME"}) || rep.Task.Command[0] != "agent" {
			t.Fatalf("%+v", rep.Task)
		}
		sent := r.vm("work").seen().started[0]
		if !slices.Contains(sent.Env, "MY_NAME="+value) || !slices.Contains(sent.Argv, token) {
			t.Fatalf("the session did not get them: %+v", sent)
		}
		look := func() {
			t.Helper()
			synctest.Wait()
			ents, err := os.ReadDir(r.state)
			if err != nil {
				t.Fatal(err)
			}
			facts, err := json.Marshal(r.facts("work", 0))
			if err != nil {
				t.Fatal(err)
			}
			said := fmt.Sprintf("%+v %+v %s %s", *r.task("work"), rep, log.String(), facts)
			for _, e := range ents {
				b, err := os.ReadFile(filepath.Join(r.state, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				said += string(b)
			}
			for _, secret := range []string{value, token, "hunter2", r.sess("work").tasks.get(0).key} {
				if strings.Contains(said, secret) {
					t.Fatalf("%q is in a file, a reply or the log", secret)
				}
			}
		}
		look()
		time.Sleep(2 * time.Minute)
		r.must(Request{Op: OpTaskStop, Name: "work"})
		look()
		r.must(Request{Op: OpRemove, Name: "work", Discard: true})
		if ents, err := os.ReadDir(r.state); err != nil || len(ents) != 0 {
			t.Fatalf("left after rm: %v %v", ents, err)
		}
	})
}

// TestTheVMGoesFirst: what ended under a task is in its record.
func TestTheVMGoesFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		end func(t *testing.T, r *rig, n string)
		why task.Reason
	}{
		"stop":    {func(_ *testing.T, r *rig, n string) { r.must(Request{Op: OpStop, Name: n}) }, task.SessionStopped},
		"crash":   {func(_ *testing.T, r *rig, n string) { _ = r.vm(n).Terminate() }, task.VMEnded},
		"manager": {func(_ *testing.T, r *rig, _ string) { r.m.Close() }, task.ManagerEnded},
		"manager, silent broker": {func(_ *testing.T, r *rig, n string) {
			r.vm(n).set(func(v *fakeVM) { v.deaf = true })
			r.h.silent.Store(true)
			r.m.Close()
		}, task.ManagerEnded},
	} {
		t.Run(name, func(t *testing.T) {
			taskTest(t, func(t *testing.T, r *rig) {
				n := r.run("work")
				r.start(n, func(p *fakeProcess) int32 { p.print("x"); return untilKilled(p) })
				synctest.Wait()
				tc.end(t, r, n)
				end := r.wait(n)
				if is(t, end, task.Interrupted, tc.why); end.Ended.IsZero() || end.ExitCode != nil {
					t.Fatalf("%+v", end)
				}
				if recs := r.saved(n); recs[0].State != task.Interrupted || recs[0].OutputBytes != 1 {
					t.Fatalf("on disk: %+v", recs[0])
				}
				if r.running(n) {
					t.Fatal("still running")
				}
			})
		})
	}
}

// TestRemoveWhileATaskRuns: what deletes a session, rm or the stop of an unnamed one, does not
// do it under a task unasked.
func TestRemoveWhileATaskRuns(t *testing.T) {
	for name, op := range map[string]Op{"work": OpRemove, "": OpStop} {
		taskTest(t, func(t *testing.T, r *rig) {
			n := r.run(name)
			r.start(n, func(p *fakeProcess) int32 { p.print("x"); return untilKilled(p) })
			if _, err := r.do(Request{Op: op, Name: n}); err == nil || !strings.Contains(err.Error(), "still runs") || !strings.Contains(err.Error(), "--discard") {
				t.Fatalf("%v", err)
			}
			is(t, r.task(n), task.Running, "")
			r.must(Request{Op: op, Name: n, Discard: true})
			if ents, err := os.ReadDir(r.state); err != nil || len(ents) != 0 || len(r.h.disks) != 0 {
				t.Fatalf("left: %v %v, disks %v", ents, err, r.h.disks)
			}
		})
	}
}

// TestSavedLater: a record that somebody holds open at the task's end is saved a minute later.
func TestSavedLater(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.start(n, func(p *fakeProcess) int32 { p.sleep(10 * time.Second); return 0 })
		time.Sleep(5 * time.Second)
		hold(t, filepath.Join(r.state, n+".task-1.task"), 30*time.Second)
		is(t, r.wait(n), task.Exited, "")
		time.Sleep(2 * time.Minute)
		if recs := r.saved(n); recs[0].State != task.Exited {
			t.Fatalf("on disk: %+v", recs[0])
		}
	})
}

// TestSavedBeforeItIsSent: a task that cannot be recorded is not started, and what `run` made
// for it is gone.
func TestSavedBeforeItIsSent(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		// A folder in the place of the file: no write gets past it.
		if err := os.MkdirAll(filepath.Join(r.state, "work.task-1.tmp", "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := r.do(Request{Op: OpTaskRun, Name: "work", Dir: r.project, Mode: "open", Argv: []string{"agent"}}); err == nil {
			t.Fatal("started")
		}
		if ls := r.must(Request{Op: OpList}).Sessions; len(ls) != 0 || len(r.h.disks) != 0 {
			t.Fatalf("%+v, disks %v", ls, r.h.disks)
		}
	})
}

// TestNobodySaysItStarted: without the wrapper's byte the client is told that nobody knows, and
// the task stays, so it can be ended.
func TestNobodySaysItStarted(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		v := r.vm(n)
		v.terminals.mute = true
		r.h.program = untilKilled
		began := time.Now()
		rep, err := r.do(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}})
		if err == nil || !strings.Contains(err.Error(), "did not say") || time.Since(began) != tookWait {
			t.Fatalf("%v after %s", err, time.Since(began))
		}
		is(t, rep.Task, task.Running, "")
		is(t, r.wait(n), task.Interrupted, task.Unreachable)
		if got := len(v.seen().started); got != 1 {
			t.Fatalf("sent %d times", got)
		}
	})
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.vm(n).set(func(v *fakeVM) { v.down = true })
		rep := r.must(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}})
		is(t, rep.Task, task.NotStarted, "")
		r.vm(n).set(func(v *fakeVM) { v.down = false })
	})
}

// TestTheRequestGotLost: the connection breaks before the session says anything, and it knows
// no such terminal. The command may have run and ended, so it does not read as not started,
// which would invite a second run. The record says what is known.
func TestTheRequestGotLost(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		v := r.vm(n)
		v.terminals.hangUp = true
		rep, err := r.do(Request{Op: OpTaskStart, Name: n, Argv: []string{"agent"}})
		if err == nil || !strings.Contains(err.Error(), "before the session said") {
			t.Fatalf("%v", err)
		}
		if is(t, rep.Task, task.Exited, ""); *rep.Task.ExitCode != -1 || !strings.Contains(rep.Task.Detail, "may never have run") {
			t.Fatalf("%+v", rep.Task)
		}
		synctest.Wait()
		if s := v.seen().started; len(s) != 1 || s[0].ID != "stop-1" {
			t.Fatalf("%+v", s)
		}
		if recs := r.saved(n); recs[0].Detail != rep.Task.Detail {
			t.Fatalf("on disk: %+v", recs[0])
		}
	})
}

// TestRunNamesItsOwnTask: if another client starts a task as soon as `run`'s own was refused,
// `run` still answers for its own.
func TestRunNamesItsOwnTask(t *testing.T) {
	r := newRig(t)
	r.h.refuse = "task-1"
	var others sync.WaitGroup
	defer others.Wait()
	ended := make(chan struct{})
	defer close(ended)
	req := Request{Op: OpTaskRun, Name: "work", Dir: r.project, Mode: "open", Argv: []string{"agent"}}
	rep, err := r.m.Handle(context.Background(), &req, func(p string) {
		if p != "starting the command" {
			return
		}
		others.Go(func() { // it waits for the session's lock, and has it next
			if _, err := r.do(Request{Op: OpTaskStart, Name: "work", Argv: []string{"agent"}}); err != nil {
				t.Error(err)
			}
		})
		time.Sleep(100 * time.Millisecond)
		for range 3 { // from now on, whoever looks for a session waits in a queue
			others.Go(func() {
				for !isClosed(ended) {
					r.m.mu.Lock()
					time.Sleep(50 * time.Millisecond)
					r.m.mu.Unlock()
				}
			})
		}
		time.Sleep(10 * time.Millisecond)
	})
	if err != nil || rep.Task.Task != 1 || rep.Task.State != task.NotStarted {
		t.Fatalf("%v: %+v", err, rep.Task)
	}
}

func TestTaskRequestsThatAreRefused(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		many := slices.Repeat([]string{"x"}, 300)
		for name, req := range map[string]Request{
			"no command":           {Op: OpTaskStart, Name: n},
			"no command, new":      {Op: OpTaskRun, Name: "new", Dir: r.project, Mode: "open"},
			"many arguments":       {Op: OpTaskStart, Name: n, Argv: many},
			"many arguments, new":  {Op: OpTaskRun, Name: "new", Dir: r.project, Mode: "open", Argv: many},
			"a short limit":        {Op: OpTaskStart, Name: n, Argv: []string{"x"}, LimitSeconds: 59},
			"a long limit":         {Op: OpTaskStart, Name: n, Argv: []string{"x"}, LimitSeconds: 168*3600 + 1},
			"a negative limit":     {Op: OpTaskStart, Name: n, Argv: []string{"x"}, LimitSeconds: -1},
			"no such session":      {Op: OpTaskStart, Name: "new", Argv: []string{"x"}},
			"no such session, ls":  {Op: OpTaskList, Name: "new"},
			"no task yet":          {Op: OpTaskGet, Name: n},
			"no such task, stop":   {Op: OpTaskStop, Name: n, Task: 7},
			"no such task, output": {Op: OpTaskOutput, Name: n, Task: 7},
		} {
			if _, err := r.do(req); err == nil {
				t.Errorf("%s: taken", name)
			}
		}
		if ls := r.must(Request{Op: OpList}).Sessions; len(ls) != 1 || len(r.vm(n).seen().started) != 0 {
			t.Fatalf("%+v", ls)
		}
		r.must(Request{Op: OpStop, Name: n})
		if _, err := r.do(Request{Op: OpTaskStart, Name: n, Argv: []string{"x"}}); err == nil || !strings.Contains(err.Error(), "sandbox start "+n) {
			t.Fatalf("%v", err)
		}
	})
}

// TestTaskWaitsAreBounded: the manager does not end while it serves a client, and does not see
// that one left.
func TestTaskWaitsAreBounded(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		r.start(n, untilKilled)
		for _, op := range []Op{OpTaskGet, OpTaskOutput} {
			for ms, want := range map[int64]time.Duration{-1: 0, 0: 0, 2000: 2 * time.Second, 1 << 62: maxTaskWait} {
				began := time.Now()
				r.must(Request{Op: op, Name: n, WaitMS: ms})
				if d := time.Since(began); d != want {
					t.Errorf("%s: %d ms took %s", op, ms, d)
				}
			}
		}
	})
}

// TestOldTasksGo: a session keeps its newest ten ended tasks, in the list and on disk.
func TestOldTasksGo(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		n := r.run("work")
		for range 12 {
			r.start(n, func(p *fakeProcess) int32 { p.print("x"); return 0 })
			r.wait(n)
		}
		ls := r.must(Request{Op: OpTaskList}).Tasks
		if len(ls) != 10 || ls[0].Task != 3 || ls[9].Task != 12 || len(r.saved(n)) != 10 {
			t.Fatalf("%d tasks, %d on disk", len(ls), len(r.saved(n)))
		}
	})
}

// TestTasksInOtherMessages: attach to a session that has only a task names the logs, and the
// refusal of a fifth session names those that wait for a review.
func TestTasksInOtherMessages(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		for _, n := range []string{"s1", "s2", "s3", "s4"} {
			r.run(n)
		}
		r.start("s2", untilKilled)
		r.start("s3", func(*fakeProcess) int32 { return 0 })
		r.wait("s3")
		if _, _, err := r.m.Term(context.Background(), &Request{Op: OpTerm, Name: "s2", Attach: "main"}); err == nil || !strings.Contains(err.Error(), "task logs s2") {
			t.Fatalf("%v", err)
		}
		if _, err := r.do(Request{Op: OpRun, Name: "s5", Kept: true, Dir: r.project, Mode: "open"}); err == nil || !strings.HasSuffix(err.Error(), "have ended: s3") {
			t.Fatalf("%v", err)
		}
		// No viewer but the manager's.
		if _, _, err := r.m.Term(context.Background(), &Request{Op: OpTerm, Name: "s2", Attach: "task-1"}); err == nil {
			t.Fatal("attached to a task")
		}
	})
}

// FuzzTerminal gives the manager any bytes as a guest's answer.
func FuzzTerminal(f *testing.F) {
	var b bytes.Buffer
	_ = ctl.WriteFrame(&b, ctl.TypeOutput, []byte(".hello"))
	_ = ctl.WriteFrame(&b, ctl.TypeExit, ctl.Exit(3))
	f.Add(b.Bytes())
	b.Reset()
	_ = ctl.WriteFrame(&b, ctl.TypeError, []byte("no\x1b[2J \u202e terminal\n"))
	f.Add(b.Bytes())
	f.Add([]byte{0, 0, 0, 5, 7, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, answer []byte) {
		vm := &runningVM{VM: answerVM(answer)}
		vm.over, vm.letGo = context.WithCancel(context.Background())
		defer vm.letGo()
		got, pieces := 0, 0
		_, err := vm.terminal(ctl.TermRequest{ID: "task-1"}, time.Minute, time.Minute, func() {}, func(p []byte, first bool) {
			if first != (pieces == 0) {
				t.Fatal("which piece is the first?")
			}
			pieces++
			got += len(p)
		})
		if got > len(answer) {
			t.Fatalf("%d bytes from %d", got, len(answer))
		}
		if refused(err) {
			// It goes into a record, whose check knows what is fit to print.
			dir := t.TempDir()
			if err := task.NewStore(dir).Save(&task.Record{Session: "x", Task: 1, State: task.NotStarted, Detail: err.Error(), Command: []string{"x"}, Started: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// answerVM is a VM whose every port says the same, whatever it is asked.
type answerVM []byte

func (v answerVM) Dialer(uint32, time.Duration) transport.Dialer {
	return transport.DialerFunc(func(context.Context) (net.Conn, error) {
		return &answerConn{Reader: bytes.NewReader(v)}, nil
	})
}
func (answerVM) Gone() <-chan struct{} { return nil }
func (answerVM) CutNetwork()           {}
func (answerVM) Terminate() error      { return errors.New("no") }
func (answerVM) Close() error          { return nil }

type answerConn struct {
	net.Conn
	*bytes.Reader
}

func (c *answerConn) Read(p []byte) (int, error)  { return c.Reader.Read(p) }
func (c *answerConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *answerConn) Close() error                { return nil }

// TestStartRightAfterTheVMEnded: a script that starts a session as soon as its VM is gone gets
// a new VM, not the one that ended.
func TestStartRightAfterTheVMEnded(t *testing.T) {
	r := newRig(t)
	n := r.run("work")
	for i := range 20 {
		_ = r.vm(n).Terminate()
		r.must(Request{Op: OpStart, Name: n})
		if r.h.boots != i+2 {
			t.Fatalf("%d boots after %d ends", r.h.boots, i+1)
		}
	}
}
