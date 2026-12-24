//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/schema"
)

// The record of what a task did (ADR 0014, phase 3; REQ-SBX-015). What this computer saw and what
// the session says about itself are never mixed, in the text or in the JSON.

func sandboxRecord(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	fs := newFlagSet("sandbox record", stderr)
	asJSON := jsonFlag(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) != 1 {
		return 2, errors.New("sandbox record takes one task: NAME or NAME/N")
	}
	name, n, err := parseTaskRef(pos[0])
	if err != nil {
		return 2, err
	}
	// A task that has just ended may still wait for the session's list of changed files.
	r, err := sandboxOne(in, &manager.Request{Op: manager.OpTaskRecord, Name: name, Task: n, WaitMS: taskPoll.Milliseconds()}, stderr)
	if err != nil {
		return 1, err
	}
	if r.Task == nil || r.Facts == nil {
		return 1, errors.New("the sandbox manager's answer has no record")
	}
	if *asJSON {
		return printJSON(stdout, recordJSON(r.Task, r.Facts), 0)
	}
	if err := printRecord(stdout, r.Task, r.Facts); err != nil {
		return 1, err
	}
	return 0, nil
}

// noCode says that the task ended and the session did not say how: -1 is this computer's mark.
func noCode(t *task.Record) bool { return t.ExitCode != nil && *t.ExitCode == -1 }

func recordJSON(t *task.Record, f *task.Facts) schema.SandboxRecord {
	d := schema.SandboxRecord{
		Schema: SchemaVersion, Session: t.Session, Task: t.Task, Complete: f.Complete,
		Seen: schema.RecordSeen{
			State: string(t.State), Reason: string(t.Reason),
			Command: append([]string{}, t.Command...), EnvNames: append([]string{}, t.EnvNames...),
			Started: t.Started, Ended: t.Ended, RanSeconds: t.RanSeconds, LimitSeconds: t.LimitSeconds,
			OutputBytes: t.OutputBytes, OutputDropped: t.OutputDropped, OutputGap: t.OutputGap,
			Mode: f.Mode, Allow: f.Allow, Others: f.Others,
			Allows:         make([]schema.RecordAllow, len(f.Allows)),
			Applies:        make([]schema.RecordApply, len(f.Applies)),
			Fetches:        make([]schema.RecordFetch, len(f.Fetches)),
			EventsUnlisted: f.EventsLeftOut,
		},
		Claimed: schema.RecordClaimed{ExitCode: t.ExitCode},
	}
	if noCode(t) {
		d.Claimed.ExitCode = nil
	}
	if f.DetailClaimed {
		d.Claimed.Detail = t.Detail
	} else {
		d.Seen.Detail = t.Detail
	}
	if n := f.Network; n != nil {
		w := &schema.RecordNetwork{
			Allowed: make([]schema.RecordAllowed, len(n.Allowed)), AllowedUnlisted: n.AllowedLeftOut,
			Blocked: make([]schema.RecordBlocked, len(n.Blocked)), BlockedUnlisted: n.BlockedLeftOut,
		}
		for i, e := range n.Allowed {
			w.Allowed[i] = schema.RecordAllowed{Name: e.Name, Port: e.Port, Count: e.Count, First: e.First, Last: e.Last}
		}
		for i, e := range n.Blocked {
			w.Blocked[i] = schema.RecordBlocked{Name: e.Name, Kind: e.Kind, Count: e.Count, First: e.First, Last: e.Last}
		}
		d.Seen.Network = w
	}
	d.Seen.Credentials = make([]schema.RecordCredential, len(f.Credentials))
	for i, c := range f.Credentials {
		d.Seen.Credentials[i] = schema.RecordCredential{
			Name: c.Session.Name, Provider: c.Session.Provider, Host: c.Session.Host, Task: useJSON(c.Task), Session: useJSON(c.Session),
		}
	}
	for i, e := range f.Allows {
		d.Seen.Allows[i] = schema.RecordAllow{At: e.At, Allow: e.Entries}
	}
	for i, e := range f.Applies {
		a := schema.RecordApply{At: e.At, Review: e.Review, Files: make([]schema.RecordFile, len(e.Files)), Unlisted: e.LeftOut}
		for j, x := range e.Files {
			a.Files[j] = schema.RecordFile(x)
		}
		d.Seen.Applies[i] = a
	}
	for i, e := range f.Fetches {
		d.Seen.Fetches[i] = schema.RecordFetch(e)
	}
	if c := f.Changed; c != nil {
		d.Claimed.Changed = make([]schema.RecordChange, len(c.Files))
		for i, e := range c.Files {
			d.Claimed.Changed[i] = schema.RecordChange(e)
		}
		d.Claimed.ChangedUnlisted = c.LeftOut
	}
	return d
}

func useJSON(u cred.Use) schema.RecordCredentialUse {
	out := schema.RecordCredentialUse{
		Requests: make([]schema.RecordRequests, len(u.Requests)), SentBytes: u.Sent, ReceivedBytes: u.Received,
		Refused: make([]schema.RecordRefused, len(u.Refused)), KeyFound: u.KeyFound,
		Dropped: make([]schema.RecordDropped, len(u.Dropped)), DroppedUnlisted: u.DroppedLeftOut, Faults: u.Faults,
	}
	for i, r := range u.Requests {
		out.Requests[i] = schema.RecordRequests{Request: r.Path, Answer: r.Answer, Count: r.Count}
	}
	for i, c := range u.Refused {
		out.Refused[i] = schema.RecordRefused{Reason: c.Name, Count: c.Count}
	}
	for i, c := range u.Dropped {
		out.Dropped[i] = schema.RecordDropped{Header: c.Name, Count: c.Count}
	}
	return out
}

// printUse prints what the task did with a credential, each number with the one since the session
// was started.
func printUse(w *table, c task.CredentialUse) {
	w.row(fmt.Sprintf("  credential %s: %s, %s", c.Session.Name, c.Session.Provider, c.Session.Host))
	count := func(l []cred.Count, name string) (n uint64) {
		for _, x := range l {
			if x.Name == name {
				n += x.Count
			}
		}
		return n
	}
	both := func(what, more string, task, all uint64) {
		w.row("    "+what, more, fmt.Sprintf("%dx", task), fmt.Sprintf("%dx since the session started", all))
	}
	for _, r := range c.Session.Requests {
		var n uint64
		for _, x := range c.Task.Requests {
			if x.Path == r.Path && x.Answer == r.Answer {
				n = x.Count
			}
		}
		both(r.Path, r.Answer, n, r.Count)
	}
	w.row("    sent", "", fmt.Sprintf("%d bytes", c.Task.Sent), fmt.Sprintf("%d bytes since the session started", c.Session.Sent))
	w.row("    received", "", fmt.Sprintf("%d bytes", c.Task.Received), fmt.Sprintf("%d bytes since the session started", c.Session.Received))
	for _, r := range c.Session.Refused {
		both("refused", r.Name, count(c.Task.Refused, r.Name), r.Count)
	}
	for _, r := range c.Session.Dropped {
		both("header left out", r.Name, count(c.Task.Dropped, r.Name), r.Count)
	}
	for _, x := range []struct {
		what      string
		task, all uint64
	}{
		{"other headers left out", c.Task.DroppedLeftOut, c.Session.DroppedLeftOut},
		{"key taken out of an answer", c.Task.KeyFound, c.Session.KeyFound},
		{"errors in hyperbutler", c.Task.Faults, c.Session.Faults},
	} {
		if x.all > 0 {
			both(x.what, "", x.task, x.all)
		}
	}
}

func printRecord(out io.Writer, t *task.Record, f *task.Facts) error {
	var b strings.Builder
	w := &table{w: tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)}
	at := func(x time.Time) string { return x.Local().Format("2006-01-02 15:04:05") }
	more := func(n uint64, what string) {
		if n > 0 {
			w.row(fmt.Sprintf("    and %d more %s that had no room here", n, what))
		}
	}
	ref := taskRef(t)
	w.row(ref)
	if t.State != task.Running && !f.Complete {
		w.row("This record is not complete. If the task has just ended, ask again.")
	}
	w.row("")
	w.row("SEEN BY THIS COMPUTER")
	w.row("  command", strings.Join(t.Command, " "))
	if len(t.EnvNames) > 0 {
		w.row("  variables", strings.Join(t.EnvNames, " "))
	}
	w.row("  started", at(t.Started))
	state := string(t.State)
	switch t.State {
	case task.Exited:
		state = "the session said that the command ended"
		if noCode(t) {
			state = "nothing of the command runs any more; the session lost its end"
		}
	case task.Interrupted:
		state = fmt.Sprintf("interrupted (%s)", t.Reason)
	}
	w.row("  state", state)
	if t.Detail != "" && !f.DetailClaimed {
		w.row("", t.Detail)
	}
	if !t.Ended.IsZero() {
		w.row("  ended", at(t.Ended))
	}
	limit := "no limit"
	if t.LimitSeconds > 0 {
		limit = "limit " + shortDuration(time.Duration(t.LimitSeconds)*time.Second)
	}
	w.row("  ran", shortDuration(time.Duration(t.RanSeconds)*time.Second)+", "+limit)
	w.row("  output", fmt.Sprintf("%d bytes (hyperbutler sandbox task logs %s)", t.OutputBytes, ref))
	w.row("  network", f.Mode)
	if f.Allow != nil {
		also := "nothing"
		if len(f.Allow) > 0 {
			also = strings.Join(f.Allow, " ")
		}
		w.row("  also allowed", also+" (when it started)")
	}
	switch n := f.Network; {
	case n != nil:
		if f.Others {
			w.row("  Something else in the session, a terminal or an earlier task, may have caused some of this traffic.")
		}
		w.row(fmt.Sprintf("  let through: %d", len(n.Allowed)))
		for _, e := range n.Allowed {
			what := "looked up"
			if e.Port != 0 {
				what = "port " + strconv.Itoa(int(e.Port))
			}
			w.row("    "+e.Name, what, fmt.Sprintf("%dx", e.Count))
		}
		more(n.AllowedLeftOut, "events")
		w.row(fmt.Sprintf("  refused: %d", len(n.Blocked)))
		for _, e := range n.Blocked {
			w.row("    "+e.Name, e.Kind, fmt.Sprintf("%dx", e.Count))
		}
		more(n.BlockedLeftOut, "events")
	case f.Mode == "open":
		w.row("  The open mode checks nothing, so what the session reached is not known.")
	default:
		w.row("  What the session reached is not known.")
	}
	if len(f.Credentials) > 0 && f.Others && f.Network == nil {
		w.row("  Something else in the session, a terminal or an earlier task, may have sent some of these requests.")
	}
	for _, c := range f.Credentials {
		printUse(w, c)
	}
	for _, e := range f.Allows {
		w.row("  you allowed", at(e.At), strings.Join(e.Entries, " "))
	}
	for _, e := range f.Applies {
		w.row("  you applied", at(e.At), "review "+e.Review)
		for _, x := range e.Files {
			w.row("    "+x.Path, x.Kind, x.SHA256)
		}
		more(uint64(e.LeftOut), "files") //nolint:gosec // G115: checked to be at least 0
	}
	for _, e := range f.Fetches {
		w.row("  you fetched", at(e.At), e.Commit+" into "+e.Branch)
	}
	more(uint64(f.EventsLeftOut), "events") //nolint:gosec // G115: checked to be at least 0
	w.row("")
	w.row("CLAIMED BY THE SESSION")
	switch {
	case t.ExitCode != nil && !noCode(t):
		w.row("  exit code", strconv.Itoa(int(*t.ExitCode)))
	default:
		w.row("  exit code", "none")
	}
	if t.Detail != "" && f.DetailClaimed {
		w.row("  it said", t.Detail)
	}
	if c := f.Changed; c != nil {
		w.row(fmt.Sprintf("  changed files when it ended: %d", len(c.Files)))
		for _, e := range c.Files {
			w.row("    "+e.Path, e.Kind)
		}
		more(uint64(c.LeftOut), "files") //nolint:gosec // G115: checked to be at least 0
	} else if t.State != task.Running {
		w.row("  It did not say which files it changed.")
	}
	w.flush()
	for _, line := range strings.SplitAfter(b.String(), "\n") {
		if _, err := io.WriteString(out, strings.TrimRight(line, " \n")+line[len(strings.TrimRight(line, "\n")):]); err != nil {
			return err
		}
	}
	return nil
}
