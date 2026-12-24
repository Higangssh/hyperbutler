//go:build windows

package main

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/schema"
)

// --json of the sandbox commands (ADR 0014, phase 2; the tasks' is in sandbox_task_windows.go).
// Standard output has the document alone, and nothing if there is an error, but for an apply
// that wrote some of the changes.

// jsonNeeds is Request.Needs of a command whose document has what only a manager of protocol 2
// says.
func jsonNeeds(asJSON bool) int {
	if asJSON {
		return 2
	}
	return 0
}

// addedJSONFlag reads the arguments of a command that took no flags before it got --json.
// Without that they come back as they are, so that nothing changes for who does not use it.
func addedJSONFlag(name string, args []string, stderr io.Writer) (pos []string, asJSON bool, err error) {
	if !slices.ContainsFunc(args, func(a string) bool {
		f, _, _ := strings.Cut(a, "=")
		return f == "--json" || f == "-json"
	}) {
		return args, false, nil
	}
	fs := newFlagSet(name, stderr)
	on := jsonFlag(fs)
	pos, err = parseInterspersed(fs, args)
	return pos, *on, err
}

// printJSON prints a command's document and returns the command's exit code.
func printJSON(stdout io.Writer, doc any, code int) (int, error) {
	if err := writeJSON(stdout, doc); err != nil {
		return 1, fmt.Errorf("print the document: %w", err)
	}
	return code, nil
}

func sessionJSON(s *manager.Info) schema.SandboxSession {
	out := schema.SandboxSession{Name: s.Name, Dir: s.Dir, Running: s.Running, Kept: s.Kept, Origin: origin(s), Mode: s.Mode, MemoryMB: s.MemoryMB, Created: s.Created, Credentials: append([]string{}, s.Credentials...)}
	if s.Task != nil {
		t := taskJSON(s.Task)
		out.Task = &t
	}
	return out
}

func listJSON(r manager.Reply) schema.SandboxList {
	doc := schema.SandboxList{Schema: SchemaVersion, Sessions: make([]schema.SandboxSession, len(r.Sessions))}
	for i := range r.Sessions {
		doc.Sessions[i] = sessionJSON(&r.Sessions[i])
	}
	return doc
}

func changesJSON(items []manager.DiffItem, stat bool) []schema.SandboxChange {
	out := make([]schema.SandboxChange, len(items))
	for i, it := range items {
		out[i] = schema.SandboxChange{
			Path: it.Path, Kind: it.Kind, Risk: it.Risk, Refused: it.Refused, Conflict: it.Conflict, Binary: it.Binary,
			Added: it.Added, Removed: it.Removed, Whole: !stat && it.Refused == "" && !it.Unshown, Text: it.Text,
		}
	}
	return out
}

// diffAsJSON prints a session's changes as a document that ends with the review's ID. To the
// manager this is never a console, so a plain apply does not write it, wherever it is printed.
//
// The manager keeps the review before the document is out, unlike in showDiff: a program that
// reads the ID can use it at once, and one that got only a part of the document has no ID.
func diffAsJSON(c interface {
	Do(*manager.Request, func(string)) (manager.Reply, error)
}, name string, stat bool, stdout, stderr io.Writer) (int, error) {
	req := &manager.Request{Op: manager.OpDiff, Name: name, StatOnly: stat, Needs: jsonNeeds(true)}
	r, err := c.Do(req, func(p string) { _, _ = fmt.Fprintln(stderr, p) })
	if err != nil {
		return 1, err
	}
	doc := schema.SandboxDiff{Schema: SchemaVersion, Session: sessionJSON(r.About), Changes: changesJSON(r.Items, stat), Review: r.Review}
	if !stat {
		if _, err := c.Do(&manager.Request{Op: manager.OpPrinted, Name: name, Review: r.Review}, nil); err != nil {
			return 1, fmt.Errorf("keep this review for apply: %w", err)
		}
	}
	return printJSON(stdout, doc, 0)
}

// applyAsJSON applies and prints what became of each change, also when the manager could not
// finish: some of them are in the project then.
func applyAsJSON(in *install, req *manager.Request, stdout, stderr io.Writer) (int, error) {
	req.Needs = jsonNeeds(true)
	r, err := sandboxOne(in, req, stderr)
	if err != nil && len(r.Outcomes) == 0 {
		return 1, err
	}
	doc := schema.SandboxApply{Schema: SchemaVersion, Session: sessionJSON(r.About), Review: req.Review, OK: err == nil, Changes: make([]schema.SandboxApplied, len(r.Outcomes))}
	for i, o := range r.Outcomes {
		doc.Changes[i] = schema.SandboxApplied{Path: cmp.Or(o.Named, o.Path), Applied: o.Error == "", Reason: string(o.Reason), Error: o.Error}
		doc.OK = doc.OK && o.Error == ""
	}
	code := 0
	if !doc.OK {
		code = 1
	}
	if code, perr := printJSON(stdout, doc, code); perr != nil || err == nil {
		return code, perr
	}
	return 1, err
}

func commitsJSON(r manager.Reply) schema.SandboxCommits {
	doc := schema.SandboxCommits{
		Schema: SchemaVersion, Session: sessionJSON(r.About), Branch: r.Branch, Commit: r.Commit,
		Commits: make([]schema.SandboxCommit, len(r.Log)), More: r.LogMore,
	}
	for i, c := range r.Log {
		doc.Commits[i] = schema.SandboxCommit(c)
	}
	return doc
}

func blockedJSON(r manager.Reply) schema.SandboxBlocked {
	doc := schema.SandboxBlocked{Schema: SchemaVersion, Session: sessionJSON(r.About), Blocked: make([]schema.SandboxBlockedName, len(r.Blocked)), Unlisted: r.BlockedLost}
	for i, b := range r.Blocked {
		doc.Blocked[i] = schema.SandboxBlockedName(b)
	}
	return doc
}
