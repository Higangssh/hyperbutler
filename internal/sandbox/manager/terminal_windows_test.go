//go:build windows

package manager

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/ctl"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

// fakeTerminals are sbxd's (guest/cmd/sbxd/ctl_linux.go): a terminal outlives its connection,
// keeps the last 64 KiB for the next viewer, lets go of one that is stuck for 5 s, and is
// forgotten once its exit code was sent.
type fakeTerminals struct {
	mu       sync.Mutex
	m        map[string]*fakeTerminal
	started  []ctl.TermRequest
	attached int
	// mute keeps the wrapper from saying that it runs, and loseExit loses a task's exit code.
	mute, loseExit bool
	// hangUp ends the connection that asks for a task's terminal and starts nothing, and late
	// is how long a new terminal has no viewer.
	hangUp bool
	late   time.Duration
}

type fakeTerminal struct {
	id    string
	ended chan struct{} // the process has
	kill  chan struct{} // closed by the stop script

	mu           sync.Mutex
	screen       []byte
	viewer, told net.Conn
	exited       bool
	code         int32
}

// fakeProcess is a task's program.
type fakeProcess struct {
	v    *fakeVM
	t    *fakeTerminal
	argv []string
}

func (p *fakeProcess) print(s string) { p.t.print([]byte(s)) }

// sleep reports false when the stop script or the VM's end cut it short.
func (p *fakeProcess) sleep(d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-p.t.kill:
	case <-p.v.gone:
	}
	return false
}

// untilKilled is a program that never ends by itself.
func untilKilled(p *fakeProcess) int32 {
	p.sleep(1000 * time.Hour)
	return 143
}

// seen is what a test looks at of a VM that runs.
type seen struct {
	cut      time.Time
	asked    int
	released bool
	open     int // terminals
	attached int
	started  []ctl.TermRequest
}

func (v *fakeVM) seen() seen {
	v.mu.Lock()
	defer v.mu.Unlock()
	ts := &v.terminals
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return seen{v.cut, v.asked, v.released, len(ts.m), ts.attached, slices.Clone(ts.started)}
}

func (ts *fakeTerminals) get(id string) *fakeTerminal {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.m[id]
}

// forget is what is left after sbxd was killed: the process runs on, and nobody knows it.
func (ts *fakeTerminals) forget(id string) {
	ts.mu.Lock()
	t := ts.m[id]
	delete(ts.m, id)
	ts.mu.Unlock()
	t.drop()
}

func (ts *fakeTerminals) serve(v *fakeVM, c net.Conn, data []byte) {
	var req ctl.TermRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return
	}
	if ts.hangUp && strings.HasPrefix(req.ID, "task-") {
		return
	}
	t, err := ts.find(v, &req)
	if err != nil {
		_ = ctl.WriteFrame(c, ctl.TypeError, []byte(err.Error()))
		return
	}
	if req.ID != "" {
		time.Sleep(ts.late)
	}
	if !t.attach(c) {
		_, _ = io.Copy(io.Discard, c)
	}
	t.mu.Lock()
	if t.viewer == c {
		t.viewer = nil
	}
	told := t.told == c
	t.mu.Unlock()
	if told {
		ts.mu.Lock()
		if ts.m[t.id] == t {
			delete(ts.m, t.id)
		}
		ts.mu.Unlock()
	}
}

func (ts *fakeTerminals) find(v *fakeVM, req *ctl.TermRequest) (*fakeTerminal, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if req.Attach != "" {
		if t := ts.m[req.Attach]; t != nil {
			ts.attached++
			return t, nil
		}
		return nil, fmt.Errorf("no terminal %q", req.Attach)
	}
	if req.ID == "" || ts.m[req.ID] != nil {
		return nil, fmt.Errorf("a terminal needs a new id, not %q", req.ID)
	}
	if req.ID == v.host.refuse {
		return nil, fmt.Errorf("no %s here", req.ID)
	}
	if len(ts.m) >= ctl.MaxTerminals {
		return nil, fmt.Errorf("this session already has %d terminals", ctl.MaxTerminals)
	}
	t := &fakeTerminal{id: req.ID, ended: make(chan struct{}), kill: make(chan struct{})}
	if ts.m == nil {
		ts.m = map[string]*fakeTerminal{}
	}
	ts.m[req.ID] = t
	ts.started = append(ts.started, *req)
	argv, program, stopper := req.Argv, v.host.program, v.host.stopper
	if strings.HasPrefix(t.id, "task-") {
		v.processes.Store(t, nil)
	}
	go func() {
		code := int32(0)
		lose := false
		switch {
		case strings.HasPrefix(t.id, "task-"):
			if !ts.mute {
				t.print([]byte{task.Took})
			}
			if program != nil {
				code = program(&fakeProcess{v: v, t: t, argv: argv[4:]})
			}
			lose = ts.loseExit
		case strings.HasPrefix(t.id, "stop-"):
			if stopper == nil {
				stopper = stopScript
			}
			code = stopper(v)
		default:
			<-v.gone
		}
		close(t.ended)
		if isClosed(v.gone) {
			return // and nothing is said any more
		}
		if lose {
			ts.forget(t.id)
			return
		}
		t.finish(code)
	}()
	return t, nil
}

// stopScript is task.StopRequest's script, for every program that a task started.
func stopScript(v *fakeVM) int32 {
	code := int32(task.StopNone)
	giveUp := time.After(10 * time.Second)
	v.processes.Range(func(k, _ any) bool {
		t := k.(*fakeTerminal)
		select {
		case <-t.ended:
			return true
		default:
		}
		code = task.StopEnded
		select {
		case <-t.kill:
		default:
			close(t.kill)
		}
		select {
		case <-t.ended:
		case <-v.gone:
		case <-giveUp:
			code = task.StopLeft
		}
		return true
	})
	return code
}

func (t *fakeTerminal) print(p []byte) {
	for len(p) > 0 {
		n := min(len(p), ctl.MaxData)
		t.mu.Lock()
		t.screen = append(t.screen, p[:n]...)
		t.screen = t.screen[max(0, len(t.screen)-ctl.MaxData):]
		if t.viewer != nil && !write(t.viewer, ctl.TypeOutput, p[:n]) {
			t.viewer = nil
		}
		t.mu.Unlock()
		p = p[n:]
	}
}

func write(c net.Conn, ty ctl.Type, p []byte) bool {
	_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := ctl.WriteFrame(c, ty, p)
	_ = c.SetWriteDeadline(time.Time{})
	if err != nil {
		_ = c.Close()
	}
	return err == nil
}

// attach reports whether the terminal has ended and c knows it.
func (t *fakeTerminal) attach(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.screen) > 0 && !write(c, ctl.TypeOutput, t.screen) {
		return false
	}
	if t.exited {
		if write(c, ctl.TypeExit, ctl.Exit(t.code)) {
			t.told = c
		}
		return true
	}
	if t.viewer != nil {
		_ = t.viewer.Close()
	}
	t.viewer = c
	return false
}

func (t *fakeTerminal) finish(code int32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.exited, t.code = true, code
	if t.viewer != nil && write(t.viewer, ctl.TypeExit, ctl.Exit(code)) {
		t.told = t.viewer
	}
	t.viewer = nil
}

// drop breaks the viewer's connection.
func (t *fakeTerminal) drop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.viewer != nil {
		_ = t.viewer.Close()
		t.viewer = nil
	}
}
