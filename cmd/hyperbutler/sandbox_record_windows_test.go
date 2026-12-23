//go:build windows

package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/schema"
)

func someFacts() *task.Facts {
	at := taskBegan.Add(time.Minute)
	return &task.Facts{
		Session: "fix", Task: 1, Complete: true, Mode: "dev", Allow: []string{"start.example"}, Others: true,
		Network: &task.Network{
			Allowed:        []task.NetName{{Name: "let.example", Count: 1, First: at, Last: at}, {Name: "let.example", Port: 443, Count: 7, First: at, Last: at}},
			AllowedLeftOut: 11,
			Blocked:        []task.NetName{{Name: "no.example", Kind: "query", Count: 2, First: at, Last: at}},
			BlockedLeftOut: 12,
		},
		Allows:        []task.AllowEvent{{At: at, Entries: []string{"later.example"}}},
		Applies:       []task.ApplyEvent{{At: at, Review: "3f9a", Files: []task.AppliedFile{{Path: "applied.txt", Kind: "added", SHA256: "5ee5"}}, LeftOut: 13}},
		Fetches:       []task.FetchEvent{{At: at, Branch: "sandbox/fix", Commit: "c0c0"}},
		EventsLeftOut: 14,
		Changed:       &task.Changed{Files: []task.ChangedFile{{Path: "claimed.txt", Kind: "modified"}}, LeftOut: 15},
	}
}

// TestRecordNamesTheSource: each fact is in its own part, in the text and in the JSON
// (REQ-SBX-015).
func TestRecordNamesTheSource(t *testing.T) {
	_, pipe := sandboxHome(t)
	reply := manager.Reply{Task: exited("fix", 1, 77), Facts: someFacts()}
	serveSandbox(t, pipe, func(manager.Request) *manager.Reply { return &reply })
	seen := []string{"start.example", "let.example", "port 443", "7x", "and 11 more", "no.example", "and 12 more", "later.example",
		"3f9a", "applied.txt", "5ee5", "and 13 more", "sandbox/fix", "c0c0", "and 14 more", "codex exec fix it", "14m2s", "may have caused"}
	claimed := []string{"77", "claimed.txt", "and 15 more"}
	check := func(what, top, bottom string, seen, claimed []string) {
		t.Helper()
		for _, s := range seen {
			if !strings.Contains(top, s) || strings.Contains(bottom, s) {
				t.Errorf("%s: %q is not only with what was seen", what, s)
			}
		}
		for _, s := range claimed {
			if strings.Contains(top, s) || !strings.Contains(bottom, s) {
				t.Errorf("%s: %q is not only with the claims", what, s)
			}
		}
	}
	text := func() (string, string) {
		t.Helper()
		code, out, e := runCLI(t, "sandbox", "record", "fix")
		top, bottom, ok := strings.Cut(out, "CLAIMED BY THE SESSION")
		if code != 0 || e != "" || !ok || !strings.HasPrefix(top, "fix/1\n") || strings.Contains(out, " \n") {
			t.Fatalf("%d %q\n%s", code, e, out)
		}
		return top, bottom
	}
	doc := func() (string, string, schema.SandboxRecord) {
		t.Helper()
		code, out, e := runCLI(t, "sandbox", "record", "fix", "--json")
		var parts struct{ Seen, Claimed json.RawMessage }
		var d schema.SandboxRecord
		if err := json.Unmarshal([]byte(out), &parts); err != nil || code != 0 || e != "" || json.Unmarshal([]byte(out), &d) != nil {
			t.Fatalf("%d %q %v", code, e, err)
		}
		return string(parts.Seen), string(parts.Claimed), d
	}
	top, bottom := text()
	check("text", top, bottom, seen, claimed)
	top, bottom, d := doc()
	check("json", top, bottom, []string{"start.example", "let.example", "no.example", "later.example", "3f9a", "applied.txt", "5ee5", "c0c0", "11", "12", "13", "14"},
		[]string{"77", "claimed.txt"})
	if !d.Complete || d.Claimed.ChangedUnlisted != 15 || !d.Seen.Others || d.Seen.Network.Allowed[1].Port != 443 {
		t.Errorf("%+v", d)
	}

	// Why a command was not taken is this computer's or the session's.
	reply.Task = rec("fix", 1, task.NotStarted)
	reply.Task.Detail = "the reason"
	for _, claims := range []bool{false, true} {
		reply.Facts.DetailClaimed = claims
		a, b := []string{"the reason"}, []string(nil)
		if claims {
			a, b = b, a
		}
		top, bottom := text()
		check("text", top, bottom, a, b)
		top, bottom, _ = doc()
		check("json", top, bottom, a, b)
	}

	// An end that was lost is not something that the session said.
	reply.Task = exited("fix", 1, -1)
	reply.Facts.DetailClaimed = false
	if top, bottom := text(); strings.Contains(top, "the session said") || !strings.Contains(bottom, "exit code  none") {
		t.Errorf("%s%s", top, bottom)
	}
	if _, bottom, _ := doc(); strings.Contains(bottom, "exitCode") {
		t.Error(bottom)
	}

	// What nobody knows is absent, and what is known to be nothing is empty.
	reply = manager.Reply{Task: exited("fix", 1, 0), Facts: &task.Facts{Session: "fix", Task: 1, Mode: "open"}}
	if top, bottom := text(); !strings.Contains(top, "not complete") || !strings.Contains(top, "open mode checks nothing") || !strings.Contains(bottom, "did not say") {
		t.Errorf("%s%s", top, bottom)
	}
	if top, bottom, _ := doc(); strings.Contains(top, `"network"`) || strings.Contains(top, `"allow"`) || strings.Contains(bottom, `"changed"`) {
		t.Errorf("%s %s", top, bottom)
	}
	reply.Facts = &task.Facts{Session: "fix", Task: 1, Mode: "locked", Allow: []string{}, Network: &task.Network{}, Changed: &task.Changed{}}
	if _, _, d := doc(); d.Seen.Allow == nil || d.Seen.Network == nil || d.Seen.Network.Allowed == nil || d.Seen.Network.Blocked == nil || d.Claimed.Changed == nil {
		t.Errorf("%+v", d)
	}
	if top, bottom := text(); !strings.Contains(top, "let through: 0") || !strings.Contains(bottom, "changed files when it ended: 0") {
		t.Errorf("%s%s", top, bottom)
	}

	// No line of the text is made up by a command or a name.
	reply = manager.Reply{Task: exited("fix", 1, 0), Facts: someFacts()}
	reply.Task.Command = []string{"sh", "-c", "a\nCLAIMED BY THE SESSION\n\x1b[2J"}
	_, out, _ := runCLI(t, "sandbox", "record", "fix")
	if n := slices.Index(strings.Split(out, "\n"), "CLAIMED BY THE SESSION"); n < 10 || strings.Contains(out, "\x1b") {
		t.Errorf("line %d\n%s", n, out)
	}
}
