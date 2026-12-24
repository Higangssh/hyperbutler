//go:build windows

package manager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/review"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/sandbox/wire"
)

// The record of what a task did (ADR 0014, phase 3): task.Facts, next to the task.Record.

// listWait bounds the one question for the list of changed files after a task's end, with the wait
// for a `diff` that reads at the same time. The guest has a minute of it to answer (wire.Client).
const listWait = 2 * time.Minute

// wholeWait is how long the next task waits for that list.
const wholeWait = 10 * time.Second

func stamp() time.Time { return time.Now().UTC().Truncate(time.Second) }

func escaped(l []string) []string {
	out := make([]string, len(l))
	for i, s := range l {
		out[i] = review.Escape(s)
	}
	return out
}

// openFacts starts the facts of a new task, before its command goes out. The caller holds
// t.s.mu, and nobody else has t yet.
func (t *taskRun) openFacts() {
	s := t.s
	t.facts = &task.Facts{
		Session: t.rec.Session, Task: t.rec.Task,
		Mode: s.rec.Mode, Allow: escaped(s.rec.Allow), Others: s.tasks.ranIn(t.vm),
	}
	if s.policy != nil {
		t.tally = s.policy.Tally()
	}
	t.creds, t.used = s.creds, s.creds.use()
	t.count()
}

// ranIn reports whether a task has run in this boot of the session.
func (l *taskList) ranIn(vm *runningVM) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range l.all {
		if t.vm == vm {
			return true
		}
	}
	return false
}

// count brings the facts up to date with what the task has reached so far. The caller holds t.mu,
// or is the only one that has t.
func (t *taskRun) count() {
	t.facts.Others = t.facts.Others || t.s.terms.Load() > 0
	if t.creds != nil {
		t.facts.Credentials = credentialUse(t.used, t.creds.use())
	}
	if t.tally == nil {
		return
	}
	tr := t.tally.Traffic()
	n := &task.Network{
		Allowed: make([]task.NetName, len(tr.Allowed)), AllowedLeftOut: tr.AllowedLost,
		Blocked: make([]task.NetName, len(tr.Blocked)), BlockedLeftOut: tr.BlockedLost,
	}
	for i, a := range tr.Allowed {
		n.Allowed[i] = task.NetName{Name: a.Name, Port: a.Port, Count: a.Count, First: a.First.UTC().Truncate(time.Second), Last: a.Last.UTC().Truncate(time.Second)}
	}
	for i, b := range tr.Blocked {
		n.Blocked[i] = task.NetName{Name: b.Name, Kind: b.Kind, Count: b.Count, First: b.First.UTC().Truncate(time.Second), Last: b.Last.UTC().Truncate(time.Second)}
	}
	t.facts.Network = n // a new one each time: readers have the old one
}

// closeFacts ends the count with the task. The policy is in this process, so this works when the
// VM is gone already. The caller holds t.mu.
func (t *taskRun) closeFacts() {
	t.count()
	if t.tally != nil {
		t.tally.Stop()
		t.tally = nil
	}
	t.creds = nil
}

// finishFacts asks the session once which files it changed, and completes the facts. A VM that
// went with its task leaves the list out.
func (t *taskRun) finishFacts() {
	defer close(t.whole)
	c := t.changed()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.facts.Changed = c
	t.facts.Complete = true
	t.edits++
}

func (t *taskRun) changed() *task.Changed {
	if t.vm.ended() {
		return nil
	}
	ctx, cancel := context.WithTimeout(t.quit, listWait)
	defer cancel()
	stop := context.AfterFunc(t.vm.over, cancel)
	defer stop()
	c := &task.Changed{Files: []task.ChangedFile{}}
	done, err := t.vm.read(ctx)
	if err == nil {
		err = sessionIn(t.vm).EachChange(ctx, func(e wire.Msg) { c.Add(review.Escape(e.Path), kindNames[e.Kind]) })
		done()
	}
	if err == nil && t.s.tasks.get(0) != t {
		err = errors.New("the session's next task has started, and the list may have its changes")
	}
	if err != nil {
		t.m.log.Warn("list what a task changed", "session", t.rec.Session, "task", t.rec.Task, "err", review.Shorten(err.Error(), maxDetail))
		return nil
	}
	return c
}

// waitWhole gives the facts of the session's last task a moment to become complete before the next
// one changes files.
func (s *sess) waitWhole(ctx context.Context) {
	if t := s.tasks.get(0); t != nil && t.hasEnded() {
		select {
		case <-t.whole:
		case <-ctx.Done():
		case <-time.After(wholeWait):
		}
	}
}

// saveFacts writes the facts, if they are in memory, and lets go of them once they are complete:
// a session keeps ten tasks, and each can have megabytes. saving is held over the write, so that
// an older state never replaces a newer one; t.mu is not, since the time limit needs it.
func (t *taskRun) saveFacts() error {
	t.saving.Lock()
	defer t.saving.Unlock()
	t.mu.Lock()
	if t.facts == nil {
		t.mu.Unlock()
		return nil
	}
	if !t.hasEnded() {
		t.count()
	}
	b, err := t.facts.Encode()
	edits := t.edits
	t.mu.Unlock()
	if err == nil {
		err = t.m.tasks.SaveFacts(t.rec.Session, t.rec.Task, b)
	}
	if err != nil {
		return fmt.Errorf("save what %s/%d did: %w", t.rec.Session, t.rec.Task, err)
	}
	t.mu.Lock()
	if edits == t.edits {
		t.edits = 0
		t.forget()
	}
	t.mu.Unlock()
	return nil
}

// forget lets go of facts that will not change by themselves and are on disk. The caller holds
// t.mu.
func (t *taskRun) forget() {
	if t.edits == 0 && isClosed(t.whole) {
		t.facts = nil
	}
}

// loadFacts reads the facts from disk if they are not in memory. A task without any gets new
// ones, which say how little is known. The caller holds t.mu.
func (t *taskRun) loadFacts() error {
	if t.facts != nil {
		return nil
	}
	f, err := t.m.tasks.LoadFacts(t.rec.Session, t.rec.Task)
	if errors.Is(err, fs.ErrNotExist) {
		f, err = &task.Facts{Session: t.rec.Session, Task: t.rec.Task, Mode: t.s.rec.Mode, Others: true,
			DetailClaimed: t.rec.State == task.NotStarted}, nil // the reason can be the session's
	}
	if err != nil {
		return fmt.Errorf("read what %s/%d did: %w", t.rec.Session, t.rec.Task, err)
	}
	t.facts = f
	return nil
}

// note adds what the user has just done to the facts of the session's newest task, and saves it.
// The error says that it is done all the same.
func (s *sess) note(add func(*task.Facts)) error {
	t := s.tasks.get(0)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	err := t.loadFacts()
	if err == nil {
		add(t.facts)
		t.edits++
	}
	t.mu.Unlock()
	if err == nil {
		err = t.saveFacts()
	}
	if err != nil {
		return fmt.Errorf("it is done, but the record of the task does not have it: %w", err)
	}
	return nil
}

// known returns the task's record and facts, once they are complete if the task has ended and
// that comes within wait.
func (t *taskRun) known(ctx context.Context, wait time.Duration) (Reply, error) {
	if t.hasEnded() {
		select {
		case <-t.whole:
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.loadFacts(); err != nil {
		return Reply{}, err
	}
	if !t.hasEnded() {
		t.count()
	}
	f := *t.facts // its lists only grow, and nothing in them changes
	t.forget()
	return Reply{Task: t.recordLocked(), Facts: &f}, nil
}
