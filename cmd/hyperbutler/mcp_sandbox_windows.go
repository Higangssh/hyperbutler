//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/mcpserver"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
	"github.com/Higangssh/hyperbutler/internal/sandbox/egress"
	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/schema"
	"github.com/Higangssh/hyperbutler/internal/winjob"
)

// The sandbox tools of `hyperbutler mcp` (ADR 0014, phase 5). What a session may reach comes from
// the flags here alone. The manager refuses again what a client may not do.

// mcpSandboxFlags are the flags of `hyperbutler mcp` for the sandbox tools.
type mcpSandboxFlags struct {
	fs                              *flag.FlagSet
	folders, allow, env, credential commaFlag
	egress                          *string
}

// commaFlag is a flag that takes a comma-separated list, and may be given again.
type commaFlag []string

func (l *commaFlag) String() string { return strings.Join(*l, ",") }

func (l *commaFlag) Set(s string) error {
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p == "" {
			return errors.New("an empty name in the list")
		} else if !slices.Contains(*l, p) {
			*l = append(*l, p)
		}
	}
	return nil
}

func addMCPSandboxFlags(fs *flag.FlagSet) *mcpSandboxFlags {
	f := &mcpSandboxFlags{fs: fs}
	fs.Var(&f.folders, "allow-sandbox", "with --allow-write: project folders, comma-separated, that a client may hand to an agent sandbox (hyperbutler sandbox). It cannot apply the result")
	f.egress = fs.String("sandbox-egress", string(egress.Locked), "with --allow-sandbox: locked (nothing but --sandbox-allow) or dev (also the usual development hosts, some of which take uploads)")
	fs.Var(&f.allow, "sandbox-allow", "with --allow-sandbox: hosts that these sandboxes may reach, comma-separated. If one takes uploads, a tricked client can send the folder there")
	fs.Var(&f.env, "sandbox-env", "with --allow-sandbox: environment variables, comma-separated, that a client may name for a command. Whatever runs in the sandbox can read and print them")
	fs.Var(&f.credential, "sandbox-credential", "with --allow-sandbox: stored credentials (hyperbutler sandbox credential), comma-separated, that these sandboxes use. All of them share one limit of model requests")
	return f
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// options checks the flags. It returns nil without --allow-sandbox.
func (f *mcpSandboxFlags) options(allowWrite bool) (*mcpserver.SandboxOptions, error) {
	if len(f.folders) == 0 {
		var err error
		f.fs.Visit(func(g *flag.Flag) {
			if strings.HasPrefix(g.Name, "sandbox-") {
				err = fmt.Errorf("--%s needs --allow-sandbox", g.Name)
			}
		})
		return nil, err
	}
	if !allowWrite {
		return nil, mcpserver.ErrSandboxNeedsWrite
	}
	h := &mcpSandbox{mode: *f.egress, allow: f.allow, credentials: f.credential}
	for _, d := range f.folders {
		at, err := filepath.Abs(d)
		if err != nil {
			return nil, err
		}
		if fi, err := os.Stat(at); err != nil {
			return nil, fmt.Errorf("--allow-sandbox: %w", err)
		} else if !fi.IsDir() {
			return nil, fmt.Errorf("--allow-sandbox: %s is not a folder", at)
		}
		h.folders = append(h.folders, at)
	}
	if h.mode != string(egress.Locked) && h.mode != string(egress.Dev) {
		return nil, fmt.Errorf("--sandbox-egress %q: it is locked or dev", h.mode)
	}
	for _, a := range h.allow {
		e, err := egress.ParseEntry(a)
		if err != nil {
			return nil, fmt.Errorf("--sandbox-allow: %w", err)
		}
		if i := slices.IndexFunc(egress.ProviderHosts(), e.Covers); i >= 0 {
			return nil, fmt.Errorf("--sandbox-allow %s: %s is a model provider's, where a tricked client could send the folder with a key of its own; --sandbox-credential is the way to reach one", a, egress.ProviderHosts()[i])
		}
	}
	for _, n := range f.env {
		if !envName.MatchString(n) {
			return nil, fmt.Errorf("--sandbox-env: %q is not the name of a variable", n)
		}
	}
	for _, n := range h.credentials {
		if err := cred.CheckName(n); err != nil {
			return nil, fmt.Errorf("--sandbox-credential: %w", err)
		}
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	h.server = hex.EncodeToString(id)
	return &mcpserver.SandboxOptions{Sandbox: h, Folders: h.folders, EnvNames: f.env, Network: h.network()}, nil
}

// mcpSandbox is the host of the sandbox tools.
type mcpSandbox struct {
	server      string // see manager.Caller
	folders     []string
	mode        string
	allow       []string
	credentials []string
}

// network says in words what a session reaches.
func (h *mcpSandbox) network() string {
	s := "none"
	switch {
	case h.mode == string(egress.Dev) && len(h.allow) > 0:
		s = "the usual development hosts (package registries, GitHub) and " + strings.Join(h.allow, ", ")
	case h.mode == string(egress.Dev):
		s = "the usual development hosts (package registries, GitHub)"
	case len(h.allow) > 0:
		s = "only " + strings.Join(h.allow, ", ")
	}
	if len(h.credentials) > 0 {
		s += "; and a model provider's API, for an agent that is set up for it by its environment"
	}
	return s
}

// canLeaveJob is a variable for the tests.
var canLeaveJob = winjob.CanLeave

// errManagerInTerminal is for the user: a manager that this process starts would end with the
// client, and the task with it.
var errManagerInTerminal = errors.New("the sandbox manager does not run, and one started from here would end with this client; the user has to run `hyperbutler sandbox ls` once in an ordinary terminal, and then this works")

func (h *mcpSandbox) open() (*install, error) {
	if err := policyRefuses("hyperbutler sandbox", policy.NameDisableSandbox, machinePolicy().Mandatory.DisableSandbox.V); err != nil {
		return nil, err
	}
	return openInstall()
}

// do sends a request for the client. It returns when ctx ends, while the manager goes on.
func (h *mcpSandbox) do(ctx context.Context, req *manager.Request) (manager.Reply, error) {
	in, err := h.open()
	if err != nil {
		return manager.Reply{}, err
	}
	return h.send(ctx, in, req)
}

func (h *mcpSandbox) send(ctx context.Context, in *install, req *manager.Request) (manager.Reply, error) {
	c, err := sandboxClientOr(in, func() error {
		if !canLeaveJob() {
			return errManagerInTerminal
		}
		return startSandboxManager(in)
	})
	if err != nil {
		return manager.Reply{}, err
	}
	defer func() { _ = c.Close() }()
	defer context.AfterFunc(ctx, func() { _ = c.Close() })()
	req.MCP = &manager.Caller{Server: h.server, Folders: h.folders}
	r, err := c.Do(req, nil)
	if err != nil && r.Error == "" && ctx.Err() != nil {
		err = ctx.Err()
	}
	return r, err
}

func (h *mcpSandbox) fill(req *manager.Request, w mcpserver.SandboxWork) error {
	env := make([]string, 0, len(w.EnvNames))
	for _, n := range w.EnvNames {
		v, ok := os.LookupEnv(n)
		if !ok {
			return fmt.Errorf("the variable %s is not set in the environment of hyperbutler mcp", n)
		}
		env = append(env, n+"="+v)
	}
	req.Argv, req.Env, req.LimitSeconds = w.Command, env, int64(w.Limit/time.Second)
	return nil
}

func (h *mcpSandbox) Run(ctx context.Context, w mcpserver.SandboxWork) (schema.SandboxRun, error) {
	fail := func(err error) (schema.SandboxRun, error) { return schema.SandboxRun{}, err }
	req := &manager.Request{Op: manager.OpTaskRun, Dir: w.Folder, Kept: true, Mode: h.mode, Allow: h.allow, Credentials: h.credentials}
	if err := h.fill(req, w); err != nil {
		return fail(err)
	}
	in, err := h.open()
	if err != nil {
		return fail(err)
	}
	for _, d := range []string{in.l.Home, in.l.Data} { // as cmdSandbox does
		if err := engine.MkdirPrivate(d); err != nil {
			return fail(err)
		}
	}
	if err := ensureSandboxImage(in, nil, io.Discard, io.Discard); err != nil {
		return fail(err)
	}
	if len(h.credentials) > 0 {
		req.Proxy, req.NoProxy = credentialProxy(in)
	}
	r, err := h.send(ctx, in, req)
	if err != nil {
		return fail(err)
	}
	if r.Session == nil || r.Task == nil {
		return fail(errors.New("the sandbox manager's answer has no task"))
	}
	doc := schema.SandboxRun{Schema: SchemaVersion, Session: sessionJSON(r.Session), Files: r.Files, Bytes: r.Bytes, Task: taskJSON(r.Task)}
	for _, s := range r.Skipped {
		doc.Skipped = append(doc.Skipped, schema.SandboxSkipped(s))
	}
	return doc, nil
}

// one sends a request whose reply has a task.
func (h *mcpSandbox) one(ctx context.Context, req *manager.Request) (manager.Reply, error) {
	r, err := h.do(ctx, req)
	if err == nil && r.Task == nil {
		err = errors.New("the sandbox manager's answer has no task")
	}
	return r, err
}

func (h *mcpSandbox) Start(ctx context.Context, session string, w mcpserver.SandboxWork) (schema.Task, error) {
	req := &manager.Request{Op: manager.OpTaskStart, Name: session}
	if err := h.fill(req, w); err != nil {
		return schema.Task{}, err
	}
	r, err := h.one(ctx, req)
	if err != nil {
		return schema.Task{}, err
	}
	return taskJSON(r.Task), nil
}

func (h *mcpSandbox) Sessions(ctx context.Context) ([]schema.SandboxSession, error) {
	r, err := h.do(ctx, &manager.Request{Op: manager.OpList})
	if err != nil {
		return nil, err
	}
	return listJSON(r).Sessions, nil
}

func (h *mcpSandbox) Task(ctx context.Context, session string, n int, wait time.Duration) (mcpserver.SandboxTaskNow, error) {
	r, err := h.one(ctx, &manager.Request{Op: manager.OpTaskGet, Name: session, Task: n, WaitMS: wait.Milliseconds()})
	if err != nil {
		return mcpserver.SandboxTaskNow{}, err
	}
	// The record has what was refused, and is complete a moment after the end.
	r, err = h.one(ctx, &manager.Request{Op: manager.OpTaskRecord, Name: session, Task: r.Task.Task, WaitMS: 2000})
	if err != nil {
		return mcpserver.SandboxTaskNow{}, err
	}
	now := mcpserver.SandboxTaskNow{Task: taskJSON(r.Task)}
	if r.Facts != nil && r.Facts.Network != nil {
		now.BlockedUnlisted = r.Facts.Network.BlockedLeftOut
		for _, b := range r.Facts.Network.Blocked {
			now.Blocked = append(now.Blocked, schema.SandboxBlockedName{Name: b.Name, Kind: b.Kind, Count: b.Count})
		}
	}
	return now, nil
}

// maxOutputRead is how much of the end of a task's output is looked at for its last lines.
const maxOutputRead = 512 << 10

func (h *mcpSandbox) Output(ctx context.Context, session string, n int) (schema.Task, []byte, bool, error) {
	fail := func(err error) (schema.Task, []byte, bool, error) { return schema.Task{}, nil, false, err }
	r, err := h.one(ctx, &manager.Request{Op: manager.OpTaskGet, Name: session, Task: n})
	if err != nil {
		return fail(err)
	}
	t := taskJSON(r.Task)
	from := max(t.OutputBytes-maxOutputRead, 0)
	var raw []byte
	for off := from; off < t.OutputBytes; {
		o, err := h.do(ctx, &manager.Request{Op: manager.OpTaskOutput, Name: session, Task: t.Task, Offset: off})
		if err != nil {
			return fail(err)
		}
		if o.Output == nil || len(o.Output.Data) == 0 {
			break
		}
		if len(raw) == 0 {
			from = o.Output.At
		}
		raw = append(raw, o.Output.Data...)
		off = o.Output.At + int64(len(o.Output.Data))
	}
	if from > 0 {
		// The first line is not whole, so a secret in it could not be told.
		_, raw, _ = bytes.Cut(raw, []byte("\n"))
	}
	var clean task.Cleaner
	out := slices.Clone(clean.Clean(raw))
	return t, append(out, clean.Flush()...), from > 0, nil
}

func (h *mcpSandbox) Changes(ctx context.Context, session, path string) ([]schema.SandboxChange, error) {
	req := &manager.Request{Op: manager.OpDiff, Name: session, StatOnly: path == ""}
	if path != "" {
		req.Paths = []string{path}
	}
	r, err := h.do(ctx, req)
	if err != nil {
		return nil, err
	}
	return changesJSON(r.Items, req.StatOnly), nil
}

func (h *mcpSandbox) Stop(ctx context.Context, session string, n int) (schema.Task, error) {
	r, err := h.one(ctx, &manager.Request{Op: manager.OpTaskStop, Name: session, Task: n})
	if err != nil {
		return schema.Task{}, err
	}
	return taskJSON(r.Task), nil
}
