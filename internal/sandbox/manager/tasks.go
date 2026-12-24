//go:build windows

package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
	"github.com/Higangssh/hyperbutler/internal/sandbox/ctl"
	"github.com/Higangssh/hyperbutler/internal/sandbox/egress"
	"github.com/Higangssh/hyperbutler/internal/sandbox/review"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

// Background tasks (ADR 0014, phase 1). The manager is a task's only viewer: it starts the
// task's terminal in the guest, records what it prints, and enforces its time limit.

const (
	tookWait   = 30 * time.Second // until the session says that it took the command
	stopWait   = 15 * time.Second // until a task that was asked to stop has ended
	attachWait = 10 * time.Second // until a guest takes a new connection
	// A broken connection is made again after minRetry, then at growing intervals.
	minRetry = time.Second
	maxRetry = 30 * time.Second
	// silentLimit is how long the guest may not answer, in awake time. An attach, a probe and the
	// stop script wait as long: a late answer is one.
	silentLimit = 2 * time.Minute
	// probeEvery is how often a guest is asked for an answer while its task prints nothing. A
	// freeze right after some output is found after two of them and silentLimit.
	probeEvery = 30 * time.Second
	saveEvery  = time.Minute
	// maxTaskWait bounds one OpTaskGet or OpTaskOutput: the manager does not notice a client
	// that left, and does not end while it serves one.
	maxTaskWait = 25 * time.Second
	// maxDetail is in characters; the record takes 4 KiB.
	maxDetail = 1000
)

// taskList is a session's tasks. Its lock is not the session's, which a review can hold for
// minutes.
type taskList struct {
	mu  sync.Mutex
	all []*taskRun // by number; only the last one can be running
}

// get returns task n, or the newest one for 0, and nil if there is none.
func (l *taskList) get(n int) *taskRun {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n == 0 && len(l.all) > 0 {
		return l.all[len(l.all)-1]
	}
	for _, t := range l.all {
		if t.rec.Task == n {
			return t
		}
	}
	return nil
}

func (l *taskList) running() *taskRun {
	if t := l.get(0); t != nil && !t.hasEnded() {
		return t
	}
	return nil
}

func (l *taskList) records() []*task.Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]*task.Record, len(l.all))
	for i, t := range l.all {
		out[i] = t.record()
	}
	return out
}

func (l *taskList) add(t *taskRun) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, t)
}

func (l *taskList) drop(numbers []int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = slices.DeleteFunc(l.all, func(t *taskRun) bool { return slices.Contains(numbers, t.rec.Task) })
}

// ending says why the session's VM is about to end, for the task that runs in it.
func (l *taskList) ending(why task.Reason) {
	if t := l.running(); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.because(task.Interrupted, why)
	}
}

// stayed takes back what ending said: the VM runs on. A program that ended meanwhile, or ends
// later, then ended by itself.
func (l *taskList) stayed(why task.Reason) {
	if t := l.running(); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.why = slices.DeleteFunc(t.why, func(c cause) bool { return c.reason == why })
		if len(t.why) == 0 && t.again != nil {
			close(t.again)
			t.again = nil
		}
	}
}

// settle waits until the tasks write nothing more. Their VM is gone. A disk that takes nothing
// is not waited for.
func (l *taskList) settle() {
	l.mu.Lock()
	all := slices.Clone(l.all)
	l.mu.Unlock()
	for _, t := range all {
		t.hurry()
	}
	for _, t := range all {
		t.wg.Wait()
	}
}

// taskRun is one task of a session: a running one, or one that ended and is kept.
type taskRun struct {
	m     *Manager
	s     *sess
	vm    *runningVM // nil for a task of an earlier manager
	key   string     // finds its processes in the guest
	quit  context.Context
	hurry context.CancelFunc // ends quit: the manager has no more time for the disk
	wg    sync.WaitGroup

	sent  chan struct{} // closed before the command goes out
	took  chan struct{} // closed when the session has taken the command
	dead  chan struct{} // closed when the program is known to have ended; see park
	ended chan struct{} // closed when rec has the end
	whole chan struct{} // closed when facts are complete, or will never be
	hit   chan struct{} // gets a value when the stop script found something; follow tries at once
	none  chan struct{} // closed when the stop script left nothing of a task whose terminal is lost

	saving sync.Mutex // held while the facts are written, and taken before mu

	mu  sync.Mutex
	rec task.Record // session, number, command and names do not change
	out *task.Output
	// facts is nil while it is only on disk (see forget). edits counts what is in it and may not
	// be on disk; what follows from the task running is not counted. tally counts for it, and is
	// nil in the open mode and after the end.
	facts *task.Facts
	edits int
	tally *egress.Tally
	// creds are those of the task's VM, and used what they had been used for before it.
	creds *attached
	used  []cred.Use
	// why is what ends the task's VM, if something does. The task ends of the first once the VM
	// is gone. again, if set, is closed when nothing ends it any more.
	why     []cause
	again   chan struct{}
	killing bool // the VM is being ended because of this task
	// silent is since when the task's connection is broken, and hung since when the guest does
	// not answer probe. heard says that the task has printed something since probe last looked.
	// Once forgot, the guest has said that it does not know the task's terminal, and silent is
	// since then.
	silent, hung  silence
	heard, forgot bool
	ran           time.Duration
	// stop is the last run of the stop script, and struck the last one that found something of
	// the task. After that one, the task did not end by itself.
	stop, struck *stopCall
}

// cause is something that ends a task with its VM.
type cause struct {
	state  task.State
	reason task.Reason
}

// silence is on while a guest does not answer, from when the task had run for since.
type silence struct {
	on    bool
	since time.Duration
}

func (s *silence) begin(ran time.Duration) {
	if !s.on {
		s.on, s.since = true, ran
	}
}

func (s *silence) tooLong(ran time.Duration) bool { return s.on && ran-s.since >= silentLimit }

// stopCall is one run of the stop script. code and err are set once done is closed.
type stopCall struct {
	asked bool // by `task stop`
	done  chan struct{}
	code  int32
	err   error
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func (t *taskRun) hasEnded() bool { return isClosed(t.ended) }

// record returns the record as it is now.
func (t *taskRun) record() *task.Record {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.recordLocked()
}

func (t *taskRun) recordLocked() *task.Record {
	r := t.rec
	if t.vm != nil {
		r.OutputBytes, r.OutputDropped = t.out.Counts()
	}
	return &r
}

// because adds a cause for the end of the task's VM. The caller holds t.mu.
func (t *taskRun) because(s task.State, r task.Reason) { t.why = append(t.why, cause{s, r}) }

// end records the task's end. The caller holds t.mu, and only follow gets here.
func (t *taskRun) end(s task.State, r task.Reason, code *int32, detail string) {
	t.rec.State, t.rec.Reason, t.rec.ExitCode, t.rec.Detail = s, r, code, detail
	t.rec.Ended = stamp()
	t.closeFacts()
	close(t.ended)
}

// checkTask checks what the client asks for, before anything is made for it.
func checkTask(req *Request) error {
	if l := req.LimitSeconds; l != 0 && (l < int64(task.MinLimit/time.Second) || l > int64(task.MaxLimit/time.Second)) {
		return fmt.Errorf("a time limit of %d seconds; it is from 1m to 168h, or 0 for none", l)
	}
	_, _, err := task.Request(1, req.Argv, req.Env)
	return err
}

// checkJob refuses a task that the end of some other program could end, unless the client
// accepts that. A warning would not do: that program may be one whose messages nobody reads.
func (m *Manager) checkJob(req *Request) error {
	if req.AcceptJobBound || !m.host.JobBound() {
		return nil
	}
	if req.MCP != nil {
		return errors.New("the sandbox manager runs inside a job object of the program that started it, whose end can end the task; the user has to stop every running session and then run `hyperbutler sandbox ls` once in an ordinary terminal")
	}
	first := ""
	for _, s := range m.list().Sessions {
		if s.Running {
			first += "`hyperbutler sandbox stop " + s.Name + "`, then "
		}
	}
	return fmt.Errorf("the sandbox manager runs inside a job object of the program that started it, whose end can end the task; run %s`hyperbutler sandbox ls` in an ordinary terminal, and then this again, or accept it with --accept-job-bound", first)
}

// startTask makes a task and sends its command from another goroutine. The caller holds s.mu
// and has found s.vm.
func (m *Manager) startTask(s *sess, req *Request) (*taskRun, error) {
	name := s.rec.Name
	if t := s.tasks.running(); t != nil {
		return nil, fmt.Errorf("%s/%d still runs, and a session runs one task at a time; `hyperbutler sandbox task stop %s` ends it", name, t.rec.Task, name)
	}
	n, err := m.tasks.Next(name)
	if err != nil {
		return nil, err
	}
	env, err := s.creds.variables(req.Argv, req.Env, task.MaxEnv)
	if err != nil {
		return nil, err
	}
	start, key, err := task.Request(n, req.Argv, env)
	if err != nil {
		return nil, err
	}
	out, err := m.tasks.CreateOutput(name, n)
	if err != nil {
		return nil, err
	}
	t := &taskRun{
		m: m, s: s, vm: s.vm, key: key, out: out,
		sent: make(chan struct{}), took: make(chan struct{}), dead: make(chan struct{}), ended: make(chan struct{}),
		whole: make(chan struct{}), hit: make(chan struct{}, 1), none: make(chan struct{}),
		rec: task.Record{
			Session: name, Task: n, State: task.Running,
			Command: task.RedactCommand(req.Argv), EnvNames: task.EnvNames(req.Env),
			Started: stamp(), LimitSeconds: req.LimitSeconds,
		},
	}
	t.quit, t.hurry = context.WithCancel(context.Background())
	t.openFacts()
	// On disk before the command goes out: whatever happens next, the task is known.
	err = t.saveFacts()
	if err == nil {
		err = m.tasks.Save(t.record())
	}
	if err != nil {
		if t.tally != nil {
			t.tally.Stop()
		}
		t.hurry()
		_ = out.Close(t.quit)
		return nil, fmt.Errorf("save the task's record: %w", err)
	}
	s.tasks.add(t)
	t.wg.Go(func() { t.follow(start) })
	t.wg.Go(t.watch)
	t.wg.Go(t.probe)
	t.wg.Go(t.keep)
	if req.LimitSeconds > 0 && !req.AllowSleep {
		t.wg.Go(t.keepAwake)
	}
	if why := m.ending(); why != "" {
		s.tasks.ending(why) // Close may have looked before the task was there
	}
	return t, nil
}

// taken waits until the session has taken the task's command, or has refused it.
func (t *taskRun) taken(ctx context.Context, r Reply) (Reply, error) {
	ref := fmt.Sprintf("%s/%d", t.rec.Session, t.rec.Task)
	sent, late := t.sent, (<-chan time.Time)(nil)
	var err error
	for wait := true; wait; {
		select {
		case <-t.took:
			wait = false
		case <-t.ended:
			if wait = false; !isClosed(t.took) && t.record().State != task.NotStarted {
				err = fmt.Errorf("%s ended before the session said whether it took the command", ref)
			}
		case <-sent:
			sent, late = nil, time.After(tookWait)
		case <-late:
			wait = false
			err = fmt.Errorf("the session did not say within %s whether it took the command, so %s may run; `hyperbutler sandbox task ls %s` shows it, `hyperbutler sandbox stop %s` ends it with its session", tookWait, ref, t.rec.Session, t.rec.Session)
		case <-ctx.Done():
			wait, err = false, ctx.Err()
		}
	}
	r.Task = t.record()
	return r, err
}

// taskRun makes a session and starts a task in it, in one request: a client that leaves in
// between does not leave a session without its task.
func (m *Manager) taskRun(ctx context.Context, req *Request, progress func(string)) (Reply, error) {
	if err := checkTask(req); err != nil {
		return Reply{}, err
	}
	if err := m.checkJob(req); err != nil {
		return Reply{}, err
	}
	req.Kept = true
	var t *taskRun
	r, err := m.run(ctx, req, progress, func(s *sess) (err error) {
		progress("starting the command")
		t, err = m.startTask(s, req)
		return err
	})
	if err != nil {
		return Reply{}, err
	}
	return t.taken(ctx, r)
}

func (m *Manager) taskStart(ctx context.Context, s *sess, req *Request) (Reply, error) {
	if err := checkTask(req); err != nil {
		return Reply{}, err
	}
	if err := m.checkJob(req); err != nil {
		return Reply{}, err
	}
	s.waitWhole(ctx)
	s.mu.Lock()
	if s.vm == nil || s.vm.ended() {
		s.mu.Unlock()
		return Reply{}, fmt.Errorf("%s is stopped; `hyperbutler sandbox start %s` runs it", s.rec.Name, s.rec.Name)
	}
	t, err := m.startTask(s, req)
	s.mu.Unlock()
	if err != nil {
		return Reply{}, err
	}
	return t.taken(ctx, Reply{})
}

func (m *Manager) taskList(name string) (Reply, error) {
	var from []*sess
	if name != "" {
		s, err := m.find(name)
		if err != nil {
			return Reply{}, err
		}
		from = []*sess{s}
	} else {
		m.mu.Lock()
		for _, s := range m.sessions {
			from = append(from, s)
		}
		m.mu.Unlock()
		slices.SortFunc(from, func(a, b *sess) int { return strings.Compare(a.rec.Name, b.rec.Name) })
	}
	var r Reply
	for _, s := range from {
		r.Tasks = append(r.Tasks, s.tasks.records()...)
	}
	return r, nil
}

// task finds one of the session's tasks, the newest for 0.
func (s *sess) task(n int) (*taskRun, error) {
	if t := s.tasks.get(n); t != nil {
		return t, nil
	}
	if n == 0 {
		return nil, fmt.Errorf("%s has no task", s.rec.Name)
	}
	return nil, fmt.Errorf("%s has no task %d", s.rec.Name, n)
}

func taskWait(req *Request) time.Duration {
	return time.Duration(min(max(req.WaitMS, 0), maxTaskWait.Milliseconds())) * time.Millisecond
}

// get returns the task's record, after its end if that comes within wait.
func (t *taskRun) get(ctx context.Context, wait time.Duration) Reply {
	select {
	case <-t.ended:
	case <-ctx.Done():
	case <-time.After(wait):
	}
	return Reply{Task: t.record()}
}

// read returns a piece of the output from off on, once there is one if that is within wait.
func (t *taskRun) read(ctx context.Context, off int64, wait time.Duration) (Reply, error) {
	t.mu.Lock()
	if t.out == nil {
		o, err := t.m.tasks.OpenOutput(t.rec.Session, t.rec.Task)
		if err != nil {
			t.mu.Unlock()
			return Reply{}, err
		}
		t.out = o
	}
	out := t.out
	t.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	out.Wait(ctx, off)
	c, err := out.Read(off)
	if err != nil {
		return Reply{}, err
	}
	o := OutputChunk(c)
	return Reply{Output: &o}, nil
}

// halt ends the task's program and leaves the session. The guest is asked, so it can fail. It
// returns once the program has ended: the record can take longer (park), and says so.
func (t *taskRun) halt(ctx context.Context) (Reply, error) {
	if c := t.runStop(true); c != nil {
		err := fmt.Errorf("it did not end within %s", stopWait)
		late, done := time.After(stopWait), c.done
		for wait := true; wait; {
			select {
			case <-t.ended:
				wait = false
			case <-t.dead:
				wait = false
			case <-done:
				done = nil
				if c.err != nil {
					wait, err = false, c.err
				}
			case <-late:
				wait = false
			case <-ctx.Done():
				wait, err = false, ctx.Err()
			}
		}
		if t.vm.over.Err() != nil {
			<-t.ended // with its VM
		}
		if !t.hasEnded() && !isClosed(t.dead) {
			return Reply{Task: t.record()}, fmt.Errorf("%s/%d may still run: %w; `hyperbutler sandbox stop %s` ends it with its session", t.rec.Session, t.rec.Task, err, t.rec.Session)
		}
	}
	return Reply{Task: t.record()}, nil
}

// refusal is the guest's TypeError in answer to a request. Its text is escaped.
type refusal struct{ text string }

func (e *refusal) Error() string { return e.text }

func refused(err error) bool {
	var r *refusal
	return errors.As(err, &r)
}

var errNotSent = errors.New("the session does not answer")

// terminal runs one connection to a terminal, which req starts or attaches to, and returns the
// exit code that ends it. The guest has dial to take the connection and then wait to answer.
// sent is called before the request goes out: an error without errNotSent leaves open whether
// it arrived. output gets each piece, and whether it is the connection's first.
func (vm *runningVM) terminal(req ctl.TermRequest, dial, wait time.Duration, sent func(), output func(p []byte, first bool)) (int32, error) {
	j, err := json.Marshal(req)
	if err != nil {
		return 0, err
	}
	c, err := vm.Dialer(ctl.Port, dial).DialContext(vm.over)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errNotSent, err)
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(vm.over, func() { _ = c.Close() })
	defer stop()
	silent := time.AfterFunc(wait, func() { _ = c.Close() })
	defer silent.Stop()
	sent()
	if err := ctl.WriteFrame(c, ctl.TypeTerm, j); err != nil {
		return 0, err
	}
	for first := true; ; first = false {
		ty, data, err := ctl.ReadFrame(c)
		if err != nil {
			return 0, err
		}
		silent.Stop()
		switch {
		case ty == ctl.TypeOutput:
			output(data, first)
		case ty == ctl.TypeExit:
			return ctl.ParseExit(data)
		case ty == ctl.TypeError && first:
			return 0, &refusal{review.Shorten(string(data), maxDetail)}
		default:
			return 0, fmt.Errorf("frame type %d", ty)
		}
	}
}

// follow sends the command and reads what the task prints until it ends, connecting again
// when the connection breaks. Nothing slower is done here: the guest drops a viewer that is
// stuck for 5 s. The command goes out once, whatever happens: running it twice costs money.
func (t *taskRun) follow(start ctl.TermRequest) {
	var seen task.Replay
	pause := minRetry
	output := func(p []byte, first bool) {
		pause = minRetry
		t.print(&seen, p, first)
	}
	for req, dial, wait := start, tookWait, tookWait; ; {
		code, err := t.vm.terminal(req, dial, wait, func() {
			if req.Attach == "" {
				close(t.sent)
			}
		}, output)
		switch {
		case err == nil:
			t.exited(code)
			return
		case req.Attach == "" && (refused(err) || errors.Is(err, errNotSent)):
			t.mu.Lock()
			t.facts.DetailClaimed = refused(err)
			t.end(task.NotStarted, "", nil, review.Shorten(err.Error(), maxDetail))
			t.mu.Unlock()
			return
		}
		if refused(err) {
			t.lost()
			return
		}
		t.mu.Lock()
		t.silent.begin(t.ran)
		t.mu.Unlock()
		// Not the start's ID and size: the request to attach has neither.
		req, dial, wait = ctl.TermRequest{Attach: start.ID}, attachWait, silentLimit
		select {
		case <-t.vm.over.Done():
			t.mu.Lock()
			t.gone()
			t.mu.Unlock()
			return
		case <-t.hit:
		case <-time.After(pause):
		}
		pause = min(2*pause, maxRetry)
	}
}

// print records what the terminal printed. The first piece on a connection repeats what the
// terminal printed before. That holds for the start's connection too: the guest shows what it
// kept until then, and a full frame does not say whether that was all.
func (t *taskRun) print(seen *task.Replay, p []byte, first bool) {
	gap := false
	if first {
		var skip int
		skip, gap = seen.Skip(p)
		p = p[skip:]
	}
	seen.Add(p)
	t.mu.Lock()
	t.silent, t.hung, t.heard = silence{}, silence{}, true
	t.rec.OutputGap = t.rec.OutputGap || gap
	if len(p) > 0 && !isClosed(t.took) {
		close(t.took)
		if p[0] == task.Took {
			p = p[1:]
		}
	}
	t.mu.Unlock()
	t.out.Append(p)
}

// programEnded notes that the task's program has ended. No limit applies from then on. The
// caller holds t.mu and calls park next.
func (t *taskRun) programEnded() {
	close(t.dead)
	if len(t.why) > 0 && !t.killing {
		t.rec.Detail = "the program has ended while its session was being stopped; the task ends when that is done"
	}
}

// park waits while the task's VM is being ended, until it is gone or stays: a program that ends
// meanwhile may have ended because of that. It returns early once news is closed. The caller
// holds t.mu, which park lets go of while it waits. Only follow gets here.
func (t *taskRun) park(news <-chan struct{}) {
	for len(t.why) > 0 && t.vm.over.Err() == nil && !isClosed(news) {
		again := make(chan struct{})
		t.again = again
		t.mu.Unlock()
		select {
		case <-t.vm.over.Done():
		case <-again:
		case <-news:
		}
		t.mu.Lock()
	}
}

// exited ends the task with its program.
func (t *taskRun) exited(code int32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.programEnded()
	t.park(nil)
	c := t.stop
	switch {
	case len(t.why) > 0:
		t.end(t.why[0].state, t.why[0].reason, nil, "")
	case c != nil && c.asked && (!isClosed(c.done) || c.err == nil && c.code != task.StopNone):
		t.end(task.Stopped, "", nil, "")
	default:
		t.end(task.Exited, "", &code, "")
	}
}

// gone ends the task after its VM. The caller holds t.mu.
func (t *taskRun) gone() {
	t.because(task.Interrupted, task.VMEnded)
	t.end(t.why[0].state, t.why[0].reason, nil, "")
}

// lost decides about a task whose terminal the guest does not know any more: sbxd was killed,
// or the exit code went missing. The VM stays, with the user's other terminals. If the stop
// script could not tell or not end the task, lost runs it again, until watch ends the VM; while
// something else is ending that, it waits instead. A run for `task stop` counts as well.
func (t *taskRun) lost() {
	t.mu.Lock()
	defer t.mu.Unlock()
	// The guest has answered. It has silentLimit from now on to end what is left.
	t.forgot, t.silent = true, silence{on: true, since: t.ran}
	for pause := minRetry; !isClosed(t.none) && t.vm.over.Err() == nil; pause = min(2*pause, maxRetry) {
		t.mu.Unlock()
		<-t.runStop(false).done // not nil: only this goroutine ends the task
		t.mu.Lock()
		t.park(t.none)
		t.mu.Unlock()
		select {
		case <-t.vm.over.Done():
		case <-t.none:
		case <-time.After(pause):
		}
		t.mu.Lock()
	}
	known := isClosed(t.none)
	if known {
		t.programEnded()
		t.park(nil)
	}
	switch {
	case len(t.why) > 0 || !known:
		t.gone()
	case t.stop.asked || t.struck != nil && t.struck.asked:
		t.end(task.Stopped, "", nil, "")
	case t.struck == nil:
		unknown, detail := int32(-1), ""
		if !isClosed(t.took) {
			// Not not-started, which invites a second run: a short command can have ended, and
			// all that the session said about it can have been lost.
			detail = "the connection broke before the session said whether it took the command, which may never have run; nothing of it runs now"
		}
		t.end(task.Exited, "", &unknown, detail)
	default:
		t.end(task.Interrupted, task.TerminalLost, nil, "")
	}
}

// runStop runs the stop script, or joins the run in progress. It returns nil if the task or its
// program has ended.
func (t *taskRun) runStop(asked bool) *stopCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hasEnded() || isClosed(t.dead) {
		return nil
	}
	c := t.stop
	if c == nil || isClosed(c.done) {
		c = &stopCall{done: make(chan struct{})}
		t.stop = c
		t.wg.Go(func() {
			c.code, c.err = t.stopScript()
			t.mu.Lock()
			defer t.mu.Unlock()
			if c.err == nil && (c.code == task.StopEnded || c.code == task.StopLeft) {
				t.struck = c
				select {
				case t.hit <- struct{}{}:
				default:
				}
			}
			if c.err == nil && (c.code == task.StopEnded || c.code == task.StopNone) && t.forgot && !isClosed(t.none) {
				close(t.none)
			}
			close(c.done)
		})
	}
	c.asked = c.asked || asked
	return c
}

// stopScript runs the stop script in the guest and follows it to its exit code, also after
// the task has ended: until somebody has the code, the terminal counts as one of the
// session's few.
func (t *taskRun) stopScript() (int32, error) {
	start := task.StopRequest(t.rec.Task, t.key)
	req := start
	var no error // the guest's answer to start
	for pause := minRetry; ; pause = min(2*pause, maxRetry) {
		code, err := t.vm.terminal(req, tookWait, silentLimit, func() {}, func([]byte, bool) {})
		switch {
		case err == nil:
			return code, nil
		case refused(err) && req.Attach == "":
			// No room, or an earlier run is still there.
			no, req = err, ctl.TermRequest{Attach: start.ID}
			continue
		case refused(err) && no != nil:
			return 0, no
		case refused(err):
			req = start // it never ran, or its code was lost; a second run does no harm
		case !errors.Is(err, errNotSent):
			no, req = nil, ctl.TermRequest{Attach: start.ID}
		}
		select {
		case <-t.vm.over.Done():
			return 0, err
		case <-time.After(pause):
		}
	}
}

// watch looks at the clock once a second, for the time limit and for a guest that does not
// answer. An end of the program that was seen before the limit passed wins.
func (t *taskRun) watch() {
	clock := task.NewClock(t.m.now)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-t.ended:
			return
		case <-tick.C:
		}
		t.mu.Lock()
		if isClosed(t.dead) {
			t.mu.Unlock()
			return
		}
		var slept bool
		if t.ran, slept = clock.Tick(); slept {
			// The two minutes are in a row: a guest may need a while after a sleep, and a night
			// can be a thousand short wakes.
			t.silent.since, t.hung.since = t.ran, t.ran
		}
		t.rec.RanSeconds = int64(t.ran / time.Second)
		limit := time.Duration(t.rec.LimitSeconds) * time.Second
		switch {
		case t.hasEnded() || t.killing:
		case limit > 0 && t.ran >= limit:
			t.kill(task.TimeLimit, "", "the time limit passed and the session's network is cut; its VM is being ended")
		case t.silent.tooLong(t.ran) && t.forgot:
			t.kill(task.Interrupted, task.TerminalLost, "the session has lost the task's terminal and could not end what may be left of the task, so its network is cut; its VM is being ended")
		case t.silent.tooLong(t.ran) || t.hung.tooLong(t.ran):
			t.kill(task.Interrupted, task.Unreachable, "the session does not answer and its network is cut; its VM is being ended")
		}
		t.mu.Unlock()
	}
}

// probe asks a guest whose task prints nothing for a terminal that does not exist. A guest that
// hangs can leave the task's connection open, so only a missing answer tells it from a program
// that is quiet. The next question does not wait for the answer to the last one, whose
// connection can be dead. silentLimit bounds how many are open: sbxd takes 12 connections.
func (t *taskRun) probe() {
	failed := make(chan struct{}, 1)
	for wait := probeEvery; ; {
		select {
		case <-t.ended:
			return
		case <-failed:
			wait = attachWait
			continue
		case <-time.After(wait):
		}
		wait = probeEvery
		t.mu.Lock()
		heard := t.heard
		t.heard = false
		if !heard {
			t.hung.begin(t.ran)
		}
		t.mu.Unlock()
		if heard {
			continue
		}
		t.wg.Go(func() {
			_, err := t.vm.terminal(ctl.TermRequest{Attach: "probe"}, attachWait, silentLimit, func() {}, func([]byte, bool) {})
			if refused(err) {
				t.mu.Lock()
				t.hung = silence{}
				t.mu.Unlock()
				return
			}
			select {
			case failed <- struct{}{}:
			default:
			}
		})
	}
}

// keepAwake keeps the PC awake until the task has ended.
func (t *taskRun) keepAwake() {
	release, err := t.m.host.KeepAwake(fmt.Sprintf("hyperbutler: the sandbox task %s/%d runs", t.rec.Session, t.rec.Task))
	if err != nil {
		t.m.log.Warn("the PC may go to sleep while a task runs", "session", t.rec.Session, "task", t.rec.Task, "err", err)
		return
	}
	defer release()
	<-t.ended
}

// kill ends the task with its VM. It asks nothing of the guest that matters, and does not wait
// for the session's lock. The network goes first: it is in this process, so from then on the
// task can send nothing, whether or not the broker answers. The caller holds t.mu.
func (t *taskRun) kill(s task.State, r task.Reason, detail string) {
	t.killing = true
	t.because(s, r)
	t.rec.Detail = detail
	t.m.log.Info("ending a session's VM", "session", t.rec.Session, "task", t.rec.Task, "why", detail)
	t.wg.Go(func() {
		t.vm.CutNetwork()
		_ = t.m.shutDown(t.vm.over, t.rec.Session, t.vm)
		for t.vm.over.Err() == nil {
			select {
			case <-t.vm.over.Done():
			case <-time.After(askAgain):
				_ = t.vm.Terminate()
			}
		}
	})
}

// keep saves the record once a minute and at the end, and ends the recording.
func (t *taskRun) keep() {
	tick := time.NewTicker(saveEvery)
	for !t.hasEnded() {
		select {
		case <-t.ended:
		case <-tick.C:
			t.save()
		}
	}
	tick.Stop()
	flushed := make(chan struct{})
	t.wg.Go(func() {
		defer close(flushed)
		if err := t.out.Close(t.quit); err != nil {
			t.m.log.Warn("a task's output", "session", t.rec.Session, "task", t.rec.Task, "err", err)
		}
	})
	t.wg.Go(t.finishFacts)
	t.saveEnd(flushed)
}

// save saves the record, and the facts if they are in memory.
func (t *taskRun) save() bool {
	err := errors.Join(t.m.tasks.Save(t.record()), t.saveFacts())
	if err != nil {
		t.m.log.Warn("save a task's record", "session", t.rec.Session, "task", t.rec.Task, "err", err)
	}
	return err == nil
}

// saveEnd saves the end at once, and again when the facts are complete and when all output that
// the disk takes is on it. What cannot be saved is tried again every minute, for as long as the
// manager runs.
func (t *taskRun) saveEnd(flushed <-chan struct{}) {
	tick := time.NewTicker(saveEvery)
	defer tick.Stop()
	for {
		outDone, factsDone := isClosed(flushed), isClosed(t.whole)
		if t.save() && outDone && factsDone {
			break
		}
		more, whole := flushed, (<-chan struct{})(t.whole)
		if outDone {
			more = nil
		}
		if factsDone {
			whole = nil
		}
		select {
		case <-more:
		case <-whole:
		case <-tick.C:
		case <-t.quit.Done():
			<-flushed
			<-t.whole
			t.save()
			return
		}
	}
	removed, err := t.m.tasks.Trim(t.rec.Session)
	if err != nil {
		t.m.log.Warn("remove a session's oldest tasks", "session", t.rec.Session, "err", err)
	}
	t.s.tasks.drop(removed)
}

// loadTasks brings back the tasks of an earlier manager. One that still ran has ended with that
// manager, and is never started again. Files whose session is gone are removed, unless some
// session's record could not be read: they may be that one's.
func (m *Manager) loadTasks() {
	recs, errs := m.tasks.Load("")
	for _, err := range errs {
		m.log.Warn("a task's record could not be read", "err", err)
	}
	over := make(chan struct{})
	close(over)
	for _, r := range recs {
		s := m.sessions[r.Session]
		if s == nil {
			continue
		}
		t := &taskRun{m: m, s: s, rec: *r, sent: over, took: over, ended: over, whole: over}
		t.quit, t.hurry = context.WithCancel(context.Background())
		s.tasks.add(t)
		if r.State == task.Running {
			t.rec.State, t.rec.Reason, t.rec.Detail = task.Interrupted, task.ManagerEnded, ""
			if o, err := m.tasks.OpenOutput(r.Session, r.Task); err == nil {
				// The record is up to a minute older than the output.
				total, dropped := o.Counts()
				t.rec.OutputBytes = max(r.OutputBytes, total)
				t.rec.OutputDropped = t.rec.OutputBytes - (total - dropped)
			}
			t.wg.Go(func() { t.saveEnd(over) })
		}
	}
	if m.unreadable > 0 {
		return
	}
	gone, err := m.tasks.Strays(func(name string) bool { return m.sessions[name] != nil })
	if err != nil {
		m.log.Warn("look for leftover task files", "err", err)
	}
	for _, name := range gone {
		if err := m.tasks.RemoveSession(name); err != nil {
			m.log.Warn("remove leftover task files", "session", name, "err", err)
		}
	}
}

// removeTasks removes the files of a session's tasks, which nothing writes any more. A virus
// scanner or a reader can hold one open for a moment.
func (m *Manager) removeTasks(name string) error {
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		err := m.tasks.RemoveSession(name)
		if err == nil || time.Now().After(end) {
			return err
		}
	}
}
