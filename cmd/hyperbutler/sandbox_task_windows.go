//go:build windows

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/schema"
)

// Background tasks (ADR 0014, phase 1): `sandbox run --detach` and `sandbox task`. None of
// these commands asks a question. Standard output has the result alone.

// The exit codes that are not 0, 1 (it failed, or nobody knows) or 2 (wrong arguments).
const (
	exitTaskRuns  = 3 // wait: the timeout passed
	exitTaskOther = 4 // wait: a task ended in another way than with code 0; start: not taken
)

const (
	// defaultTaskLimit: a forgotten task holds its session's memory and may be spending money.
	defaultTaskLimit = 4 * time.Hour
	// endedSoon is how long run and start watch for a command that ends at once.
	endedSoon = time.Second
	// taskPoll is how long one request waits. The manager waits no longer either.
	taskPoll = 25 * time.Second
)

// taskFlags are the flags that `run --detach` and `task start` share.
type taskFlags struct {
	fs                           *flag.FlagSet
	limit                        *time.Duration
	allowSleep, jobBound, asJSON *bool
}

func addTaskFlags(fs *flag.FlagSet) *taskFlags {
	return &taskFlags{
		fs:         fs,
		limit:      fs.Duration("time-limit", defaultTaskLimit, "end the task and its session's VM after this long, from 1m to 168h; 0: never"),
		allowSleep: fs.Bool("allow-sleep", false, "let the PC go to sleep while the task runs"),
		jobBound:   fs.Bool("accept-job-bound", false, "start the task even if it can end with the program that started the sandbox"),
		asJSON:     jsonFlag(fs),
	}
}

func jsonFlag(fs *flag.FlagSet) *bool {
	return fs.Bool("json", false, fmt.Sprintf("print JSON (schema %d)", SchemaVersion))
}

// given returns the first of these flags that is on the command line.
func (f *taskFlags) given() string {
	name := ""
	f.fs.Visit(func(g *flag.Flag) {
		if name == "" && slices.Contains([]string{"time-limit", "allow-sleep", "accept-job-bound", "json"}, g.Name) {
			name = g.Name
		}
	})
	return name
}

func (f *taskFlags) check() error {
	if l := *f.limit; l != 0 && (l < task.MinLimit || l > task.MaxLimit) {
		return fmt.Errorf("--time-limit %s: it is from 1m to 168h, or 0 for none", l)
	}
	return nil
}

func (f *taskFlags) fill(req *manager.Request) {
	req.LimitSeconds = int64(*f.limit / time.Second)
	req.AllowSleep, req.AcceptJobBound = *f.allowSleep, *f.jobBound
}

func sandboxTask(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 2, errors.New("sandbox task takes start, ls, logs, wait or stop (`hyperbutler sandbox help`)")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "start":
		return taskStart(in, rest, stdout, stderr)
	case "ls":
		return taskList(in, rest, stdout, stderr)
	case "logs":
		return taskLogs(in, rest, stdout, stderr)
	case "wait":
		return taskWait(in, rest, stdout, stderr)
	case "stop":
		return taskStop(in, rest, stdout, stderr)
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, sandboxUsage)
		return 0, nil
	}
	return 2, fmt.Errorf("unknown command \"sandbox task %s\": it is start, ls, logs, wait or stop", sub)
}

// parseTaskRef reads NAME, the session's newest task, which is 0 here, or NAME/N.
func parseTaskRef(ref string) (name string, n int, err error) {
	name, num, numbered := strings.Cut(ref, "/")
	if err := manager.CheckName(name); err != nil {
		return "", 0, fmt.Errorf("%q is no task: it is NAME, for the session's newest, or NAME/N", ref)
	}
	if numbered {
		// Only the form that is printed: 0, +1 and 01 are mistakes.
		if n, err = strconv.Atoi(num); err != nil || n < 1 || strconv.Itoa(n) != num {
			return "", 0, fmt.Errorf("%q is no task: a task's number is 1 or higher, as in %s/1", ref, name)
		}
	}
	return name, n, nil
}

func taskRef(r *task.Record) string { return r.Session + "/" + strconv.Itoa(r.Task) }

// taskState says in a few words where a task is.
func taskState(r *task.Record) string {
	switch {
	case r.State == task.Exited && r.ExitCode != nil && *r.ExitCode != -1:
		return fmt.Sprintf("exited %d", *r.ExitCode)
	case r.State == task.Exited:
		return "exited, code unknown"
	case r.State == task.Interrupted:
		return fmt.Sprintf("interrupted (%s)", r.Reason)
	}
	return string(r.State)
}

func taskJSON(r *task.Record) schema.Task {
	return schema.Task{
		Session: r.Session, Task: r.Task, State: string(r.State), ExitCode: r.ExitCode, Reason: string(r.Reason), Detail: r.Detail,
		Command: append([]string{}, r.Command...), EnvNames: append([]string{}, r.EnvNames...),
		Started: r.Started, Ended: r.Ended, RanSeconds: r.RanSeconds, LimitSeconds: r.LimitSeconds,
		OutputBytes: r.OutputBytes, OutputDropped: r.OutputDropped, OutputGap: r.OutputGap,
	}
}

func tasksJSON(recs []*task.Record) []schema.Task {
	out := make([]schema.Task, len(recs))
	for i, r := range recs {
		out[i] = taskJSON(r)
	}
	return out
}

// shortDuration is 4h, not 4h0m0s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func taskStart(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	fs := newFlagSet("sandbox task start", stderr)
	bg := addTaskFlags(fs)
	var env listFlag
	fs.Var(&env, "env", "pass this variable to the task (repeat)")
	name, argv, err := parseCommand(fs, args)
	if err != nil {
		return 2, err
	}
	if name == "" || len(argv) == 0 {
		return 2, errors.New("sandbox task start takes a session name and a command")
	}
	if err := bg.check(); err != nil {
		return 2, err
	}
	envs, err := envValues(env)
	if err != nil {
		return 2, err
	}
	req := &manager.Request{Op: manager.OpTaskStart, Name: name, Argv: argv, Env: envs}
	bg.fill(req)
	r, err := sandboxOne(in, req, stderr)
	if err != nil {
		return 1, err
	}
	return taskStarted(in, r, *bg.asJSON, stdout, stderr)
}

// taskStarted ends `run --detach` and `task start`: r says that the session took the command,
// or refused it. How soon the task ends does not change the code.
func taskStarted(in *install, r manager.Reply, asJSON bool, stdout, stderr io.Writer) (int, error) {
	t := r.Task
	if t.State == task.Running {
		// A mistyped command ends at once. What this request says is no news about the start.
		if now, err := sandboxOne(in, &manager.Request{Op: manager.OpTaskGet, Name: t.Session, Task: t.Task, WaitMS: endedSoon.Milliseconds()}, io.Discard); err == nil {
			t = now.Task
		}
	}
	ref, code := taskRef(t), 0
	switch {
	case t.State == task.NotStarted:
		code = exitTaskOther
		_, _ = fmt.Fprintf(stderr, "%s was not started: %s\n", ref, t.Detail)
		if r.Session != nil {
			_, _ = fmt.Fprintf(stderr, "the session is there: `hyperbutler sandbox task start %s ...` tries again, `hyperbutler sandbox rm %s` removes it\n", t.Session, t.Session)
		}
	case t.State != task.Running:
		_, _ = fmt.Fprintf(stderr, "%s has ended already: %s. `hyperbutler sandbox task logs %s` shows what it printed\n", ref, taskState(t), ref)
	default:
		limit := "without a time limit"
		if t.LimitSeconds > 0 {
			limit = "for at most " + shortDuration(time.Duration(t.LimitSeconds)*time.Second) + "; then its session's VM ends"
		}
		_, _ = fmt.Fprintf(stderr, "%s runs in the background, %s\n", ref, limit)
		_, _ = fmt.Fprintf(stderr, "next: `hyperbutler sandbox task logs --follow %s`, `task wait %s`, then `diff %s`\n", ref, ref, t.Session)
	}
	var err error
	switch {
	case !asJSON:
		_, err = fmt.Fprintln(stdout, ref)
	case r.Session != nil:
		s := r.Session
		doc := schema.SandboxRun{
			Schema:  SchemaVersion,
			Session: schema.SandboxSession{Name: s.Name, Dir: s.Dir, Running: s.Running, Kept: s.Kept, Mode: s.Mode, MemoryMB: s.MemoryMB, Created: s.Created},
			Files:   r.Files, Bytes: r.Bytes, Skipped: make([]schema.SandboxSkipped, len(r.Skipped)), Task: taskJSON(t),
		}
		for i, sk := range r.Skipped {
			doc.Skipped[i] = schema.SandboxSkipped(sk)
		}
		err = writeJSON(stdout, doc)
	default:
		err = writeJSON(stdout, schema.SandboxTask{Schema: SchemaVersion, Task: taskJSON(t)})
	}
	if err != nil {
		return 1, fmt.Errorf("print the task: %w", err)
	}
	return code, nil
}

func taskList(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	fs := newFlagSet("sandbox task ls", stderr)
	asJSON := jsonFlag(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) > 1 {
		return 2, errors.New("sandbox task ls takes one session name, or none for every session")
	}
	req := &manager.Request{Op: manager.OpTaskList}
	if len(pos) == 1 {
		// An empty one is a script's missing name, not every session.
		if err := manager.CheckName(pos[0]); err != nil {
			return 2, err
		}
		req.Name = pos[0]
	}
	r, err := sandboxOne(in, req, stderr)
	if err != nil {
		return 1, err
	}
	if *asJSON {
		if err := writeJSON(stdout, schema.SandboxTasks{Schema: SchemaVersion, Tasks: tasksJSON(r.Tasks)}); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if len(r.Tasks) == 0 {
		_, _ = fmt.Fprintln(stdout, "no tasks")
		return 0, nil
	}
	t := newTable(stdout, "TASK", "STATE", "STARTED", "RAN", "LIMIT", "COMMAND")
	for _, r := range r.Tasks {
		limit := "none"
		if r.LimitSeconds > 0 {
			limit = shortDuration(time.Duration(r.LimitSeconds) * time.Second)
		}
		command := []rune(strings.Join(r.Command, " "))
		if len(command) > 60 {
			command = append(command[:57], '.', '.', '.')
		}
		t.row(taskRef(r), taskState(r), r.Started.Local().Format("2006-01-02 15:04"), shortDuration(time.Duration(r.RanSeconds)*time.Second), limit, string(command))
	}
	t.flush()
	for _, r := range r.Tasks {
		if r.Detail != "" {
			_, _ = fmt.Fprintf(stdout, "%s: %s\n", taskRef(r), r.Detail)
		}
	}
	return 0, nil
}

// printTasks says how each task stands, one on a line.
func printTasks(w io.Writer, recs []*task.Record) error {
	for _, r := range recs {
		line := taskRef(r) + ": " + taskState(r)
		if r.Detail != "" {
			line += ": " + r.Detail
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

func taskStop(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	fs := newFlagSet("sandbox task stop", stderr)
	asJSON := jsonFlag(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) != 1 {
		return 2, errors.New("sandbox task stop takes one task: NAME or NAME/N")
	}
	name, n, err := parseTaskRef(pos[0])
	if err != nil {
		return 2, err
	}
	r, err := sandboxOne(in, &manager.Request{Op: manager.OpTaskStop, Name: name, Task: n}, stderr)
	if err != nil {
		return 1, err
	}
	if *asJSON {
		err = writeJSON(stdout, schema.SandboxTask{Schema: SchemaVersion, Task: taskJSON(r.Task)})
	} else {
		err = printTasks(stdout, []*task.Record{r.Task})
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// askAgain sends one of several requests about a task that change nothing. A manager that was
// killed breaks the connection, so it asks again. start is called when no manager runs: this
// one then ended in the middle, with every task, and has saved their ends unless it was killed.
func askAgain(in *install, req *manager.Request, start func() error) (manager.Reply, error) {
	for try := 1; ; try++ {
		c, err := sandboxClientOr(in, start)
		if err != nil {
			return manager.Reply{}, err
		}
		r, err := c.Do(req, nil)
		_ = c.Close()
		if err == nil || r.Error != "" || try == 3 {
			return r, err
		}
	}
}

var errManagerEnded = errors.New("the sandbox manager ended, and the task with it")

func taskWait(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	fs := newFlagSet("sandbox task wait", stderr)
	asJSON := jsonFlag(fs)
	timeout := fs.Duration("timeout", 0, "return after this long even if a task still runs (default: wait for its end)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2, err
	}
	limited := false
	fs.Visit(func(f *flag.Flag) { limited = limited || f.Name == "timeout" })
	if limited && *timeout <= 0 {
		return 2, fmt.Errorf("--timeout %s: it is above 0; without it, wait has no end", *timeout)
	}
	if len(pos) == 0 {
		return 2, errors.New("sandbox task wait takes one or more tasks: NAME or NAME/N")
	}
	reqs := make([]*manager.Request, len(pos))
	for i, ref := range pos {
		name, n, err := parseTaskRef(ref)
		if err != nil {
			return 2, err
		}
		reqs[i] = &manager.Request{Op: manager.OpTaskGet, Name: name, Task: n}
	}
	deadline := time.Now().Add(*timeout)
	recs := make([]*task.Record, len(pos))
	for i, req := range reqs {
		// A task that does not exist is an error now, not after the others have ended. And NAME
		// is the task that is the newest now, whatever starts later.
		r, err := sandboxOne(in, req, stderr)
		if err != nil {
			return 1, err
		}
		recs[i] = r.Task
		req.Task = r.Task.Task
	}
	timedOut := false
	for i, req := range reqs {
		for recs[i].State == task.Running {
			wait := taskPoll
			if limited {
				wait = min(wait, max(time.Until(deadline), 0))
			}
			req.WaitMS = wait.Milliseconds()
			if recs[i], err = taskEnd(in, req); err != nil {
				return 1, err
			}
			if recs[i].State == task.Running && limited && !time.Now().Before(deadline) {
				timedOut = true
				break
			}
		}
	}
	if *asJSON {
		err = writeJSON(stdout, schema.SandboxWait{Schema: SchemaVersion, TimedOut: timedOut, Tasks: tasksJSON(recs)})
	} else {
		err = printTasks(stdout, recs)
	}
	if err != nil {
		return 1, err
	}
	return waitCode(recs), nil
}

// waitCode is the exit code of `task wait`. A task that still runs wins over one that failed.
func waitCode(recs []*task.Record) int {
	code := 0
	for _, r := range recs {
		switch {
		case r.State == task.Running:
			return exitTaskRuns
		case r.State != task.Exited || r.ExitCode == nil || *r.ExitCode != 0:
			code = exitTaskOther
		}
	}
	return code
}

// taskEnd is an OpTaskGet in the middle of a wait. If the manager ended meanwhile, the end that
// it saved is the answer: a new manager would be in the way of the upgrade that ended this one.
// One that was killed saved none, and then the next one says what became of the task.
func taskEnd(in *install, req *manager.Request) (*task.Record, error) {
	var saved *task.Record
	r, err := askAgain(in, req, func() error {
		recs, _ := task.NewStore(in.sandboxDir()).Load(req.Name)
		for _, t := range recs {
			if t.Task == req.Task && t.State != task.Running {
				saved = t
				return errManagerEnded
			}
		}
		return startSandboxManager(in)
	})
	if saved != nil {
		return saved, nil
	}
	return r.Task, err
}

func taskLogs(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	fs := newFlagSet("sandbox task logs", stderr)
	follow := fs.Bool("follow", false, "keep printing until the task ends")
	tail := fs.Int("tail", -1, "print only the last N lines of what is there; -1: all")
	raw := fs.Bool("raw", false, "print the bytes as the session sent them, control sequences included")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) != 1 {
		return 2, errors.New("sandbox task logs takes one task: NAME or NAME/N")
	}
	if *tail < -1 {
		return 2, fmt.Errorf("--tail %d: it is a number of lines, or -1 for all", *tail)
	}
	name, n, err := parseTaskRef(pos[0])
	if err != nil {
		return 2, err
	}
	r, err := sandboxOne(in, &manager.Request{Op: manager.OpTaskGet, Name: name, Task: n}, stderr)
	if err != nil {
		return 1, err
	}
	l := &logPrinter{out: stdout, note: stderr, raw: *raw, tail: *tail, tailing: *tail >= 0}
	read := func(off int64, wait time.Duration) (*manager.OutputChunk, error) {
		o, err := askAgain(in, &manager.Request{Op: manager.OpTaskOutput, Name: name, Task: r.Task.Task, Offset: off, WaitMS: wait.Milliseconds()},
			func() error {
				return fmt.Errorf("%w; `hyperbutler sandbox task logs %s` shows what is kept", errManagerEnded, taskRef(r.Task))
			})
		return o.Output, err
	}
	// The last bytes of a task that has ended can still be on their way to the disk.
	if err := l.print(read, *follow || r.Task.State != task.Running); err != nil {
		return 1, err
	}
	if r.Task.OutputGap {
		_, _ = fmt.Fprintln(stderr, "(the connection to the session broke meanwhile, so some output may be missing or repeated)")
	}
	return 0, nil
}

// logPrinter prints a task's output. Only what the session printed goes to out.
type logPrinter struct {
	out, note io.Writer
	raw       bool
	tail      int
	tailing   bool // keep the last tail lines in kept, and print nothing yet
	kept      []byte
	clean     task.Cleaner
}

func (l *logPrinter) write(p []byte) error {
	if l.tailing {
		if l.tail > 0 {
			l.kept = lastLines(append(l.kept, p...), l.tail)
		}
		return nil
	}
	_, err := l.out.Write(p)
	return err
}

// flush prints what the cleaning held back, before a hole or the end.
func (l *logPrinter) flush() error {
	if l.raw {
		return nil
	}
	return l.write(l.clean.Flush())
}

// print prints the output from its start: to its end if toEnd is set, and otherwise as far as
// it goes now. read returns a piece from an offset on.
func (l *logPrinter) print(read func(off int64, wait time.Duration) (*manager.OutputChunk, error), toEnd bool) error {
	var off, now int64
	for first, wait := true, time.Duration(0); ; first, wait = false, taskPoll {
		o, err := read(off, wait)
		if err != nil {
			return err
		}
		if first {
			now = o.End
		}
		if o.At > off {
			if err := l.flush(); err != nil {
				return err
			}
			if !l.tailing {
				_, _ = fmt.Fprintf(l.note, "(%d bytes of output are not kept here)\n", o.At-off)
			}
		}
		p := o.Data
		if !l.raw {
			p = l.clean.Clean(p)
		}
		if err := l.write(p); err != nil {
			return err
		}
		off = o.At + int64(len(o.Data))
		over := o.Done && off >= o.End
		if over {
			if err := l.flush(); err != nil {
				return err
			}
		}
		over = over || !toEnd && off >= now
		if l.tailing && (over || off >= now) {
			l.tailing = false
			if err := l.write(l.kept); err != nil {
				return err
			}
			l.kept = nil
		}
		if over {
			return nil
		}
	}
}
