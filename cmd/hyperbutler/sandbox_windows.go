//go:build windows

package main

import (
	"bufio"
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/broker"
	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/imageset"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
	"github.com/Higangssh/hyperbutler/internal/sandbox/ctl"
	"github.com/Higangssh/hyperbutler/internal/sandbox/egress"
	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/schema"
	"github.com/Higangssh/hyperbutler/internal/winjob"
)

const sandboxUsage = `hyperbutler sandbox: run a coding agent in a VM of its own (docs/sandbox.md)

  hyperbutler sandbox run [flags] DIR [COMMAND ARG...]
      Copies DIR into a new session and opens a terminal in it. DIR does not change until
      you apply. Without COMMAND, a shell.
        --name NAME        keep the session under this name (unnamed: gone when stopped)
        --egress MODE      dev (default), locked or open
        --allow ENTRY      also allow a host: host, host:port, *.host, lan:host (repeat)
        --env NAME         pass this variable from here into the terminal (repeat)
        --credential NAME  let the agent use this stored API key, which stays here (repeat)
        --credential-requests N   model requests until the session stops: default 1000, 0: no limit
        --include PATH     copy a file kept out as a secret (repeat)
        --memory MB, --cpus N, --large
  hyperbutler sandbox run --detach [flags] DIR COMMAND [ARG...]
      Copies DIR into a new session, starts COMMAND there as a background task, prints the
      task's name (NAME/1) and returns. The session is always kept. Also takes the flags of
      task start.
  hyperbutler sandbox task start [flags] NAME COMMAND [ARG...]   a task in a running session
        --time-limit D     end the task and its session's VM after D: 1m to 168h, default 4h, 0: never
        --env NAME         pass this variable from here to the task (repeat)
        --allow-sleep      let the PC go to sleep while the task runs
        --accept-job-bound start it even if it can end with the program that started the sandbox
        --json
  hyperbutler sandbox task ls [NAME] [--json]
  hyperbutler sandbox task logs [--follow] [--tail N] [--raw] TASK   TASK is NAME (its newest) or NAME/N
  hyperbutler sandbox task wait [--timeout D] [--json] TASK...
      Exit code 0: all ended with code 0. 3: the timeout passed. 4: one ended in another way.
  hyperbutler sandbox task stop [--json] TASK   ends the program; the session goes on
  hyperbutler sandbox record [--json] TASK   what a task did: what this computer saw of it, and
      apart from that what the session says
  hyperbutler sandbox credential add NAME --provider anthropic [--workspace ID] [--replace] [--json]
      Stores an API key in Windows Credential Manager, for --credential. It asks for the key, or
      reads one line from standard input.
  hyperbutler sandbox credential ls [--json]
  hyperbutler sandbox credential rm NAME [--json]   works at once, also for running sessions
  hyperbutler sandbox install [--msi FILE]
      Downloads and installs the agent sandbox image, a separate installer of about 260 MB
      that this release pins by hash; Windows asks for permission once. run and start offer
      it when it is missing. --msi takes the file from here instead of the network.
  hyperbutler sandbox ls [--json]
  hyperbutler sandbox attach NAME [TERMINAL]   back to a terminal: the first, or the one
      Ctrl+] named when you left it (sh-2, ...)
  hyperbutler sandbox shell NAME [COMMAND ARG...]   another terminal
  hyperbutler sandbox diff NAME [--stat] [--json]   what changed; apply writes exactly this
      (--stat: a list, no review)
  hyperbutler sandbox apply NAME [--review ID] (--all | --path PATH...) [--json]
      Writes changes of the last diff printed to a console. A diff in a file or a pager is
      applied with the ID it printed to standard error, and a diff --json with the ID at its
      end. --json needs --review.
      If an MCP client made the session, apply and commits ask at a console first.
  hyperbutler sandbox commits NAME [--branch BRANCH] [--json]   fetch the agent's commits into a branch
  hyperbutler sandbox allow NAME ENTRY... [--json]   widen a running session's network
  hyperbutler sandbox blocked NAME [--json]   what it asked for and did not get
  hyperbutler sandbox start NAME [--json]     run a stopped session again
        --credential NAME, --credential-requests N   as for run; a session keeps those it had
        --no-credential    start it without them
  hyperbutler sandbox stop NAME [--discard] [--json]
  hyperbutler sandbox rm NAME [--discard] [--json]
      With --json, a command prints one JSON document and asks nothing. Errors stay text on
      standard error, with an exit code that is not 0.
`

// detachKey leaves a terminal; the session goes on.
const detachKey = 0x1d // Ctrl+]

// openForSandbox is openInstall for everything that talks to the sandbox manager or starts it.
func openForSandbox() (*install, error) {
	if err := policyRefuses("hyperbutler sandbox", policy.NameDisableSandbox, machinePolicy().Mandatory.DisableSandbox.V); err != nil {
		return nil, err
	}
	in, err := openInstall()
	if err != nil {
		return nil, err
	}
	// Before anything makes a folder in it: the broker takes only a data folder that is this
	// user's alone, and a session can come before the first `hyperbutler start`.
	for _, d := range []string{in.l.Home, in.l.Data} {
		if err := engine.MkdirPrivate(d); err != nil {
			return nil, err
		}
	}
	return in, nil
}

func cmdSandbox(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, _ = fmt.Fprint(stdout, sandboxUsage)
		return 0, nil
	}
	if args[0] == "quit" {
		// The installer runs this before it replaces the program, whatever the policy says.
		in, err := openInstallLenient()
		if err != nil {
			return 1, err
		}
		return 0, stopSandboxManager(in)
	}
	if args[0] == "credential" {
		return sandboxCredential(args[1:], stdin, stdout, stderr)
	}
	in, err := openForSandbox()
	if err != nil {
		return 1, err
	}
	sub, rest := args[0], args[1:]
	if sub == "manager" {
		return 0, runSandboxManager(in, rest)
	}
	switch sub {
	case "install":
		return sandboxInstall(in, rest, stdout, stderr)
	case "run":
		return sandboxRun(in, rest, stdin, stdout, stderr)
	case "task":
		return sandboxTask(in, rest, stdout, stderr)
	case "record":
		return sandboxRecord(in, rest, stdout, stderr)
	case "shell", "attach":
		return sandboxTerm(in, sub, rest, stderr)
	case "ls":
		return sandboxList(in, rest, stdout, stderr)
	case "diff":
		return sandboxDiff(in, rest, stdout, stderr)
	case "apply":
		return sandboxApply(in, rest, stdin, stdout, stderr)
	case "commits":
		return sandboxCommits(in, rest, stdin, stdout, stderr)
	case "allow":
		return sandboxAllow(in, rest, stdout, stderr)
	case "blocked":
		return sandboxBlocked(in, rest, stdout, stderr)
	case "start", "stop", "rm":
		return sandboxLifecycle(in, sub, rest, stdin, stdout, stderr)
	}
	_, _ = fmt.Fprint(stderr, sandboxUsage)
	return 2, fmt.Errorf("unknown sandbox command %q", sub)
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(s string) error { *l = append(*l, s); return nil }

// parseCommand parses flags up to the first other argument, as docker run does: that one
// is the folder or the session, and the rest is the command in the session. A "--" after
// it is optional, which matters because PowerShell drops it on the way into a function.
func parseCommand(fs *flag.FlagSet, args []string) (target string, argv []string, err error) {
	if err := fs.Parse(args); err != nil {
		return "", nil, &flagError{err}
	}
	rest := fs.Args()
	if len(rest) == 0 {
		return "", nil, nil
	}
	argv = rest[1:]
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	return rest[0], argv, nil
}

// parseInterleaved takes flags before and after the positional arguments.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func (in *install) sandboxDir() string { return filepath.Join(in.l.Home, "sandbox") }

// sandboxClient connects to the manager, starting it when none runs, or an idle one is of
// another version or depends on another program's job object.
func sandboxClient(in *install) (*manager.Client, error) {
	return sandboxClientOr(in, func() error { return startSandboxManager(in) })
}

// sandboxClientOr is sandboxClient with something else to do when no manager runs.
func sandboxClientOr(in *install, start func() error) (*manager.Client, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := manager.Connect(ctx, manager.PipeName(in.l.Tag()), winjob.CanLeave(), start)
	if err != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("%w; see %s", err, filepath.Join(in.l.LogDir(), "sandbox.log"))
	}
	return c, err
}

// startSandboxManager is a variable for the tests, whose program is no manager.
var startSandboxManager = spawnSandboxManager

// spawnSandboxManager starts the manager in the background, as spawnEngine does the
// engine: it outlives this terminal, which is what a kept session is for.
func spawnSandboxManager(in *install) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(in.l.LogDir(), 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(in.l.LogDir(), "sandbox.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logf.Close() }()
	const (
		detachedProcess        = 0x00000008
		createNewProcessGroup  = 0x00000200
		createBreakawayFromJob = 0x01000000
	)
	for _, breakaway := range []bool{true, false} {
		cmd := exec.Command(exe, "sandbox", "manager") //nolint:gosec // G204: this program with fixed arguments
		cmd.Dir, cmd.Env = in.l.Home, managerEnv(os.Environ())
		cmd.Stdout, cmd.Stderr = logf, logf
		flags := uint32(detachedProcess | createNewProcessGroup)
		if breakaway {
			flags |= createBreakawayFromJob
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags, HideWindow: true}
		var lowered func()
		if lowered, err = lowerRights(cmd); err != nil {
			break
		}
		err = cmd.Start()
		lowered()
		if err == nil {
			return cmd.Process.Release()
		}
		if !breakaway || !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			break
		}
	}
	return err
}

// sessionDisks lists the sandbox sessions' disks in l.Data, with what a crash left.
func sessionDisks(l engine.Layout) []string {
	var out []string
	for _, pat := range []string{"session-*.vhdx", "session-*.vhdx.new"} {
		m, err := filepath.Glob(filepath.Join(l.Data, pat))
		if err == nil {
			out = append(out, m...)
		}
	}
	return out
}

// sandboxStateFiles lists the files of the sandbox folder: records and what a crash left.
func sandboxStateFiles(in *install) []string {
	m, err := filepath.Glob(filepath.Join(in.sandboxDir(), "*"))
	if err != nil {
		return nil
	}
	out := m[:0]
	for _, p := range m {
		if fi, err := os.Lstat(p); err == nil && !fi.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

func sandboxLogs(l engine.Layout) []string {
	var out []string
	if _, err := os.Lstat(filepath.Join(l.LogDir(), "sandbox.log")); err == nil {
		out = append(out, filepath.Join(l.LogDir(), "sandbox.log"))
	}
	if m, err := filepath.Glob(filepath.Join(l.LogDir(), "sandbox-console-*.log")); err == nil {
		out = append(out, m...)
	}
	return out
}

// stopSandboxManager ends the manager and every session it runs, if it runs, and waits for
// that. Their disks and records stay; the caller decides about those.
func stopSandboxManager(in *install) error {
	pipe := manager.PipeName(in.l.Tag())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := manager.Dial(ctx, pipe)
	if errors.Is(err, manager.ErrNotRunning) {
		return nil
	}
	if err != nil {
		return err
	}
	_, quitErr := c.Do(&manager.Request{Op: manager.OpQuit}, nil) // it hangs up if it is ending already
	_ = c.Close()
	for {
		c, err := manager.Dial(ctx, pipe)
		if errors.Is(err, manager.ErrNotRunning) {
			return nil
		}
		if err == nil {
			_ = c.Close()
		}
		select {
		case <-ctx.Done():
			return errors.Join(errors.New("the sandbox manager did not end"), quitErr)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// sandboxHost boots sessions for the manager, through the broker when this machine's
// hyperbutler uses it.
type sandboxHost struct {
	l        engine.Layout
	broker   *engine.SessionBroker // nil in developer mode
	manifest string
	custom   bool // manifest is a developer's own image, or the broker a foreground one
	jobBound bool
	log      *slog.Logger
}

// Disabled reads the policy each time: machinePolicy is what it was when this process started.
func (h *sandboxHost) Disabled() error { return sandboxDisabled(policy.Load()) }

// sandboxDisabled refuses what the broker refuses: it reads the same policy, but sees only new
// VMs.
func sandboxDisabled(p *policy.Policy) error {
	if bad := p.Blocking(); len(bad) > 0 {
		return fmt.Errorf("the managed policy has a value hyperbutler cannot use: %w", bad[0])
	}
	return policyRefuses("hyperbutler sandbox", policy.NameDisableSandbox, p.Mandatory.DisableSandbox.V)
}

func (h *sandboxHost) JobBound() bool { return h.jobBound }

func (h *sandboxHost) KeepAwake(why string) (func(), error) { return engine.KeepAwake(why) }

func (h *sandboxHost) Boot(ctx context.Context, r manager.BootRequest) (manager.VM, error) {
	blank, err := engine.SessionDiskBlank(h.l, r.Slot, r.DiskMeta)
	if err != nil {
		return nil, err
	}
	var console io.Writer
	var logf *os.File
	if os.Getenv("HYPERBUTLER_DEBUG") != "" && h.broker == nil {
		logf, err = os.Create(filepath.Join(h.l.LogDir(), "sandbox-console-"+r.Name+".log"))
		if err == nil {
			console = logf
		}
	}
	v, err := engine.BootSession(ctx, engine.SessionConfig{
		Layout: h.l, Slot: r.Slot, Broker: h.broker, Manifest: h.manifest,
		CPUs: r.CPUs, MemoryMB: r.MemoryMB, DiskBlank: blank, Egress: r.Egress, Services: r.Services,
		ConsoleLog: console, Logger: h.log,
	})
	if err != nil {
		if logf != nil {
			_ = logf.Close()
		}
		pin, _ := imageset.SandboxPin()
		return nil, sandboxBootError(err, h.custom, h.manifest, pin)
	}
	return &sessionVM{SessionVM: v, log: logf}, nil
}

func (h *sandboxHost) Credential(name string) (cred.Entry, string, error) {
	return cred.NewStore(h.l.Tag()).Read(name)
}

// CredentialRoots reads the settings each time, as a change of them would else wait for the
// manager's end.
func (h *sandboxHost) CredentialRoots() (*x509.CertPool, error) {
	s, err := engine.LoadSettings(h.l)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return engine.ExtraRoots(s, h.l)
}

// sessionVM closes the VM's console log with it.
type sessionVM struct {
	*engine.SessionVM
	log *os.File
}

func (v *sessionVM) Close() error {
	err := v.SessionVM.Close()
	if v.log != nil {
		_ = v.log.Close()
	}
	return err
}

func (h *sandboxHost) CreateDisk(slot uint8, size uint64) (uint64, error) {
	return engine.CreateSessionDisk(h.l, slot, size)
}

// RemoveDisk removes the session's disk. A VM's worker process can hold it for a moment
// after the VM is gone.
func (h *sandboxHost) RemoveDisk(slot uint8) error {
	path := engine.SessionDiskPath(h.l, slot)
	for deadline := time.Now().Add(10 * time.Second); ; {
		err := os.Remove(path)
		switch {
		case err == nil, errors.Is(err, os.ErrNotExist):
			return nil
		case !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || time.Now().After(deadline):
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// sandboxImageDirName is the folder next to hyperbutler.exe with the sandbox image, as
// next to the broker. For a developer's own build, HYPERBUTLER_SANDBOX_IMAGE names another
// manifest, which boots in the manager's process, and HYPERBUTLER_SANDBOX_BROKER a foreground
// broker's pipe.
const sandboxImageDirName = broker.SandboxImageDirName

func runSandboxManager(in *install, args []string) error {
	fs := flag.NewFlagSet("sandbox manager", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if elevated() {
		return fmt.Errorf("sandbox manager: %w", errElevated)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	manifest := os.Getenv("HYPERBUTLER_SANDBOX_IMAGE")
	custom := manifest != ""
	if !custom {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		manifest = filepath.Join(filepath.Dir(exe), sandboxImageDirName, "image.json")
	}
	choice, err := chooseBackend(backendAuto, os.Getenv("HYPERBUTLER_SANDBOX_BROKER"), custom, machineService, os.Stderr)
	if err != nil {
		return err
	}
	if choice.note != "" {
		log.Warn("not using the broker service; sessions run from this process (needs Hyper-V Administrators)", "reason", choice.note)
	}
	if err := engine.MkdirPrivate(in.sandboxDir()); err != nil {
		return err
	}
	host := &sandboxHost{l: in.l, manifest: manifest, custom: custom || os.Getenv("HYPERBUTLER_SANDBOX_BROKER") != "", jobBound: winjob.Bound(), log: log}
	if host.jobBound {
		log.Warn("this process is in a job object that did not let it go; it can end with the program that started it")
	}
	if choice.pipe != "" {
		host.broker = engine.NewSessionBroker(choice.pipe, in.l.Data, log)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// Sign-out and Windows shutdown, as for the engine: held until the sessions are down.
	finished := make(chan struct{})
	unwatch := func() {}
	err = manager.Run(ctx, manager.PipeName(in.l.Tag()), host, in.sandboxDir(), log, func(m *manager.Manager) {
		u, err := engine.WatchSessionEnd(func(why string, windows bool) {
			log.Info("the Windows session is ending; stopping", "why", why)
			if windows {
				m.End(task.WindowsSessionEnded)
			} else {
				m.End(task.ManagerEnded)
			}
		}, finished)
		if err != nil {
			log.Warn("cannot watch for sign-out and shutdown; they will kill the sessions' VMs uncleanly", "err", err)
			return
		}
		unwatch = u
	})
	close(finished)
	unwatch()
	return err
}

func sandboxRun(in *install, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("sandbox run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "", "keep the session under this name")
	mode := fs.String("egress", "", "dev, locked or open")
	memory := fs.Int("memory", 0, "guest memory in MiB")
	cpus := fs.Int("cpus", 0, "vCPUs")
	large := fs.Bool("large", false, "copy a project over the size limits")
	var allow, env, include listFlag
	fs.Var(&allow, "allow", "also allow: host, host:port, *.host, lan:host")
	fs.Var(&env, "env", "pass this variable into the terminal")
	fs.Var(&include, "include", "copy a file kept out as a secret")
	creds := addCredentialFlags(fs, false)
	detach := fs.Bool("detach", false, "run the command as a background task and return")
	fs.BoolVar(detach, "d", false, "short for --detach")
	bg := addTaskFlags(fs)
	target, argv, err := parseCommand(fs, args)
	if err != nil {
		return 2, err
	}
	if target == "" {
		return 2, errors.New("sandbox run takes a folder")
	}
	if *detach {
		if len(argv) == 0 {
			return 2, errors.New("sandbox run --detach takes a folder and a command")
		}
		if err := bg.check(); err != nil {
			return 2, err
		}
		stdin = nil // it asks nothing, also in a console
	} else if f := bg.given(); f != "" {
		return 2, fmt.Errorf("--%s belongs to a background task: it needs --detach", f)
	}
	dir, err := filepath.Abs(target)
	if err != nil {
		return 1, err
	}
	envs, err := envValues(env)
	if err != nil {
		return 2, err
	}
	if err := ensureSandboxImage(in, stdin, stdout, stderr); err != nil {
		return 1, err
	}
	req := &manager.Request{
		Op: manager.OpRun, Name: *name, Kept: *name != "", Dir: dir, Mode: *mode, Allow: allow, Include: include,
		MemoryMB: *memory, CPUs: *cpus, LargeOK: *large,
	}
	if *detach {
		req.Op = manager.OpTaskRun
		bg.fill(req)
	}
	if *detach || len(creds.names) > 0 {
		req.Argv, req.Env = argv, envs
	}
	if err := creds.fill(in, req); err != nil {
		return 2, err
	}
	r, err := sandboxOne(in, req, stderr)
	if err != nil {
		return 1, err
	}
	for _, s := range r.Skipped {
		_, _ = fmt.Fprintf(stderr, "left out: %s (%s)\n", s.Path, s.Reason)
	}
	if *detach {
		return taskStarted(in, r, *bg.asJSON, stdout, stderr)
	}
	s := r.Session
	_, _ = fmt.Fprintf(stdout, "session %s: %d files, %d MiB, network %s. Ctrl+] leaves the terminal; the session goes on.\n", s.Name, r.Files, r.Bytes>>20, s.Mode)
	code, detached, err := openTerminal(in, s.Name, "", argv, envs)
	if err != nil {
		return 1, err
	}
	if !detached {
		_, _ = fmt.Fprintf(stdout, "next: `hyperbutler sandbox diff %s`, `apply %s --all`, `stop %s`\n", s.Name, s.Name, s.Name)
	}
	return code, nil
}

// envValues reads the named variables here: a value on the command line would be in every
// process listing.
func envValues(names []string) ([]string, error) {
	out := make([]string, 0, len(names))
	for _, n := range names {
		v, ok := os.LookupEnv(n)
		if !ok {
			return nil, fmt.Errorf("--env %s: that variable is not set here", n)
		}
		out = append(out, n+"="+v)
	}
	return out, nil
}

func sandboxTerm(in *install, sub string, args []string, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("sandbox "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var env listFlag
	if sub == "shell" {
		fs.Var(&env, "env", "pass this variable into the terminal")
	}
	name, argv, err := parseCommand(fs, args)
	if err != nil {
		return 2, err
	}
	if name == "" {
		return 2, fmt.Errorf("sandbox %s takes a session name", sub)
	}
	if sub == "attach" && len(argv) > 1 {
		return 2, errors.New("sandbox attach takes a session name and maybe a terminal (main, sh-2, ...)")
	}
	envs, err := envValues(env)
	if err != nil {
		return 2, err
	}
	attach := ""
	if sub == "attach" {
		attach = "main"
		if len(argv) == 1 {
			attach, argv = argv[0], nil
		}
	}
	code, _, err := openTerminal(in, name, attach, argv, envs)
	if err != nil {
		return 1, err
	}
	return code, nil
}

// openTerminal connects this console to a terminal of the session until its process ends
// or the user leaves with detachKey.
func openTerminal(in *install, name, attach string, argv, env []string) (code int, detached bool, err error) {
	c, err := sandboxClient(in)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = c.Close() }()
	con, err := newConsole()
	if err != nil {
		return 0, false, err
	}
	defer con.restore()
	cols, rows := con.size()
	r, err := c.Do(&manager.Request{Op: manager.OpTerm, Name: name, Attach: attach, Argv: argv, Env: env, Cols: cols, Rows: rows}, nil)
	if err != nil {
		return 0, false, err
	}
	back := name
	if r.Terminal != "main" && r.Terminal != "" {
		back += " " + shownGuestText([]byte(r.Terminal))
	}
	s := c.Stream()
	done := make(chan struct{})
	defer close(done)
	detach := make(chan struct{})
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil {
				return
			}
			b := buf[:n]
			if i := indexByte(b, detachKey); i >= 0 {
				if i > 0 {
					_ = ctl.WriteFrame(s, ctl.TypeInput, b[:i])
				}
				close(detach)
				return
			}
			if ctl.WriteFrame(s, ctl.TypeInput, b) != nil {
				return
			}
		}
	}()
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if nc, nr := con.size(); nc != cols || nr != rows {
					cols, rows = nc, nr
					_ = ctl.WriteFrame(s, ctl.TypeResize, ctl.Resize(cols, rows))
				}
			}
		}
	}()
	type end struct {
		code int32
		err  error
	}
	out := make(chan end, 1)
	go func() {
		for {
			t, data, err := ctl.ReadFrame(s)
			if err != nil {
				out <- end{err: err}
				return
			}
			switch t {
			case ctl.TypeOutput:
				// Raw on purpose: this is the session's screen, as over ssh. It reaches only
				// this terminal; the review never goes through here.
				if _, err := os.Stdout.Write(data); err != nil {
					out <- end{err: err}
					return
				}
			case ctl.TypeExit:
				c, err := ctl.ParseExit(data)
				out <- end{code: c, err: err}
				return
			case ctl.TypeError:
				out <- end{err: fmt.Errorf("the session: %s", shownGuestText(data))}
				return
			default:
				out <- end{err: fmt.Errorf("frame type %d from the session", t)}
				return
			}
		}
	}()
	select {
	case <-detach:
		con.restore()
		_, _ = fmt.Fprintf(os.Stdout, "\r\nleft the terminal; it goes on. `hyperbutler sandbox attach %s` goes back.\n", back)
		return 0, true, nil
	case e := <-out:
		if e.err != nil {
			if errors.Is(e.err, io.EOF) {
				return 0, false, errors.New("the session's terminal closed; the session may have stopped (`hyperbutler sandbox ls`)")
			}
			return 0, false, e.err
		}
		return int(e.code), false, nil
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

func sandboxOne(in *install, req *manager.Request, stderr io.Writer) (manager.Reply, error) {
	c, err := sandboxClient(in)
	if err != nil {
		return manager.Reply{}, err
	}
	defer func() { _ = c.Close() }()
	return c.Do(req, func(p string) { _, _ = fmt.Fprintln(stderr, p) })
}

// origin says who made a session.
func origin(s *manager.Info) string {
	if s.MCP {
		return "mcp"
	}
	return "cli"
}

func sandboxList(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	pos, asJSON, err := addedJSONFlag("sandbox ls", args, stderr)
	if err != nil {
		return 2, err
	}
	if asJSON && len(pos) > 0 {
		return 2, errors.New("sandbox ls takes no arguments")
	}
	r, err := sandboxOne(in, &manager.Request{Op: manager.OpList}, io.Discard)
	if err != nil {
		return 1, err
	}
	if asJSON {
		return printJSON(stdout, listJSON(r), 0)
	}
	if len(r.Sessions) == 0 {
		_, _ = fmt.Fprintln(stdout, "no sessions")
		return 0, nil
	}
	t := newTable(stdout, "NAME", "STATE", "KEPT", "NETWORK", "CREDENTIALS", "MEMORY", "NEWEST TASK", "ORIGIN", "PROJECT")
	for _, s := range r.Sessions {
		creds := cmp.Or(strings.Join(s.Credentials, " "), "-")
		if s.CredentialsLost {
			creds = "lost"
		}
		state := "stopped"
		if s.Running {
			state = "running"
		}
		newest := "-"
		if s.Task != nil {
			newest = taskRef(s.Task) + " " + taskState(s.Task)
		}
		t.row(s.Name, state, strconv.FormatBool(s.Kept), s.Mode, creds, strconv.Itoa(s.MemoryMB)+" MiB", newest, origin(&s), s.Dir)
	}
	t.flush()
	return 0, nil
}

func sandboxDiff(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("sandbox diff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stat := fs.Bool("stat", false, "only the list of files")
	asJSON := jsonFlag(fs)
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) != 1 {
		return 2, errors.New("sandbox diff takes one session name")
	}
	c, err := sandboxClient(in)
	if err != nil {
		return 1, err
	}
	defer func() { _ = c.Close() }()
	if *asJSON {
		return diffAsJSON(c, pos[0], *stat, stdout, stderr)
	}
	f, ok := stdout.(*os.File)
	return showDiff(c, pos[0], *stat, ok && isConsole(f), stdout, stderr)
}

// showDiff prints a session's changes and has the manager keep them as a review. console says
// that stdout is one: only then does a plain apply write this review, because what went to a
// pipe or a file may be a script's, which nobody read.
func showDiff(c interface {
	Do(*manager.Request, func(string)) (manager.Reply, error)
}, name string, stat, console bool, stdout, stderr io.Writer) (int, error) {
	r, err := c.Do(&manager.Request{Op: manager.OpDiff, Name: name, StatOnly: stat}, func(p string) { _, _ = fmt.Fprintln(stderr, p) })
	if err != nil {
		return 1, err
	}
	// apply writes what was printed here, so a print that failed is no review.
	if err := printDiff(stdout, r.Items); err != nil {
		return 1, fmt.Errorf("print the changes: %w; nothing was reviewed", err)
	}
	if stat {
		if len(r.Items) > 0 {
			_, _ = fmt.Fprintf(stderr, "this list is no review; `hyperbutler sandbox diff %s` shows the changes, and apply writes what that showed\n", name)
		}
		return 0, nil
	}
	older := r.Review == ""
	if older {
		_, _ = fmt.Fprintln(stderr, "this review has no ID: the running sandbox manager is older than this hyperbutler. It ends some minutes after the last session stopped, and the next command starts the new one")
		if !console {
			return 0, nil // it would take this diff for the one a plain apply writes
		}
	}
	// A manager of v0.4.0-rc.2 or older has kept the review and hung up: from an older one,
	// only an answer is a refusal.
	if done, err := c.Do(&manager.Request{Op: manager.OpPrinted, Name: name, Console: console, Review: r.Review}, nil); done.Error != "" || err != nil && !older {
		return 1, fmt.Errorf("keep this review for apply: %w", err)
	}
	if older {
		return 0, nil
	}
	_, _ = fmt.Fprintf(stderr, "review %s\n", r.Review)
	if !console && len(r.Items) > 0 {
		_, _ = fmt.Fprintf(stderr, "this did not go to a console, so only its ID applies it: `hyperbutler sandbox apply %s --review %s --all`\n", name, r.Review)
	}
	return 0, nil
}

func printDiff(out io.Writer, items []manager.DiffItem) error {
	stdout := bufio.NewWriter(out)
	if len(items) == 0 {
		_, _ = fmt.Fprintln(stdout, "no changes")
	}
	for _, it := range items {
		note := ""
		switch {
		case it.Refused != "":
			note = " NOT APPLICABLE: " + it.Refused
		case it.Binary:
			note = " binary"
		default:
			note = fmt.Sprintf(" +%d -%d", it.Added, it.Removed)
		}
		if it.Risk != "" {
			note += " RISK: " + it.Risk
		}
		if it.Conflict {
			note += " CONFLICT: changed on this computer since the copy"
		}
		_, _ = fmt.Fprintf(stdout, "%-8s %s%s\n", it.Kind, it.Shown, note)
		if it.Text != "" {
			_, _ = fmt.Fprint(stdout, it.Text)
		}
		if it.Unshown {
			_, _ = fmt.Fprintf(stdout, "(not all of this change is shown; `apply --all` leaves it out, `--path %s` takes it)\n", it.Path)
		}
	}
	return stdout.Flush() // the first error of any write above
}

// applyRequest reads the arguments of sandbox apply.
func applyRequest(args []string, stderr io.Writer) (_ *manager.Request, asJSON bool, _ error) {
	fs := flag.NewFlagSet("sandbox apply", flag.ContinueOnError)
	fs.SetOutput(stderr)
	all := fs.Bool("all", false, "every change of the review, except the risky ones")
	var paths listFlag
	fs.Var(&paths, "path", "this change of the review (repeat)")
	id := fs.String("review", "", "the review with this ID, which diff printed (default: the last diff printed to a console)")
	fs.BoolVar(&asJSON, "json", false, fmt.Sprintf("print JSON (schema %d); it needs --review", SchemaVersion))
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return nil, false, err
	}
	if len(pos) != 1 || (!*all && len(paths) == 0) {
		return nil, false, errors.New("sandbox apply takes a session name and --all or --path")
	}
	req := &manager.Request{Op: manager.OpApply, Name: pos[0], All: *all, Paths: paths}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "review" {
			req.Op, req.Review = manager.OpApplyReview, *id
		}
	})
	if req.Op == manager.OpApplyReview && req.Review == "" {
		// A script that lost the ID must not get the review of a person's console instead.
		return nil, false, errors.New("--review is empty; it takes the ID that `hyperbutler sandbox diff` printed")
	}
	if asJSON && req.Op != manager.OpApplyReview {
		// What a person read in a console is not what a program has read.
		return nil, false, errors.New("--json needs --review with the ID that `hyperbutler sandbox diff --json` printed")
	}
	return req, asJSON, nil
}

// atConsole is a variable for the tests, which have none.
var atConsole = func(stdin io.Reader, stderr io.Writer) bool {
	f, ok := stderr.(*os.File)
	return ok && isConsole(f) && isConsole(stdin)
}

// sandboxPerson is sandboxOne for what brings a session's work into the project. If an MCP client
// made the session, the manager wants a person's yes, which this asks for at a console. The request
// then goes out again, for the review that the question was about.
func sandboxPerson(in *install, req *manager.Request, what string, stdin io.Reader, stderr io.Writer) (manager.Reply, error) {
	r, err := sandboxOne(in, req, stderr)
	if err == nil || !r.Confirm || r.About == nil || !atConsole(stdin, stderr) {
		return r, err
	}
	_, _ = fmt.Fprintf(stderr, "An MCP client handed the work in %s over, not a person.\nThis brings %s into %s. Type yes to go on: ", r.About.Name, what, r.About.Dir)
	line, _ := bufio.NewReader(stdin).ReadString('\n')
	if !strings.EqualFold(strings.TrimSpace(line), "yes") {
		return manager.Reply{}, errors.New("nothing was changed: the answer was not yes")
	}
	again := *req
	again.Confirmed = true
	if req.Op == manager.OpApply {
		again.Op, again.Review = manager.OpApplyReview, r.Review
	}
	return sandboxOne(in, &again, stderr)
}

func sandboxApply(in *install, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	req, asJSON, err := applyRequest(args, stderr)
	if err != nil {
		return 2, err
	}
	if asJSON {
		return applyAsJSON(in, req, stdout, stderr)
	}
	r, err := sandboxPerson(in, req, "the changes that you read", stdin, stderr)
	if err != nil {
		return 1, err
	}
	return showApplied(r.Outcomes, stdout, stderr), nil
}

// showApplied prints what an apply did and returns its exit code.
func showApplied(all []manager.Outcome, stdout, stderr io.Writer) int {
	if len(all) == 0 {
		_, _ = fmt.Fprintln(stderr, "nothing to apply: the review has no change that is not applied yet")
	}
	code := 0
	for _, o := range all {
		if o.Error != "" {
			code = 1
			_, _ = fmt.Fprintf(stdout, "not applied: %s: %s\n", o.Path, o.Error)
			continue
		}
		_, _ = fmt.Fprintf(stdout, "applied: %s\n", o.Path)
	}
	return code
}

func sandboxCommits(in *install, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("sandbox commits", flag.ContinueOnError)
	fs.SetOutput(stderr)
	branch := fs.String("branch", "", "the branch to fetch into (default sandbox/NAME)")
	asJSON := jsonFlag(fs)
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) != 1 {
		return 2, errors.New("sandbox commits takes one session name")
	}
	if *asJSON {
		stdin = nil // it asks nothing, also in a console
	}
	r, err := sandboxPerson(in, &manager.Request{Op: manager.OpCommits, Name: pos[0], Branch: *branch, Needs: jsonNeeds(*asJSON)}, "its commits", stdin, stderr)
	if err != nil {
		return 1, err
	}
	if *asJSON {
		return printJSON(stdout, commitsJSON(r), 0)
	}
	if r.Branch != "" {
		_, _ = fmt.Fprintf(stdout, "fetched into %s:\n", r.Branch)
	}
	_, _ = fmt.Fprintln(stdout, strings.TrimRight(r.Commits, "\n"))
	return 0, nil
}

func sandboxAllow(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	args, asJSON, err := addedJSONFlag("sandbox allow", args, stderr)
	if err != nil {
		return 2, err
	}
	if len(args) < 2 {
		return 2, errors.New("sandbox allow takes a session name and what to allow")
	}
	r, err := sandboxOne(in, &manager.Request{Op: manager.OpAllow, Name: args[0], Allow: args[1:], Needs: jsonNeeds(asJSON)}, stderr)
	if err != nil {
		return 1, err
	}
	if asJSON {
		return printJSON(stdout, schema.SandboxAllow{Schema: SchemaVersion, Session: sessionJSON(r.About), Allow: append([]string{}, r.Allow...)}, 0)
	}
	return 0, nil
}

func sandboxBlocked(in *install, args []string, stdout, stderr io.Writer) (int, error) {
	args, asJSON, err := addedJSONFlag("sandbox blocked", args, stderr)
	if err != nil {
		return 2, err
	}
	if len(args) != 1 {
		return 2, errors.New("sandbox blocked takes one session name")
	}
	r, err := sandboxOne(in, &manager.Request{Op: manager.OpBlocked, Name: args[0], Needs: jsonNeeds(asJSON)}, io.Discard)
	if err != nil {
		return 1, err
	}
	if asJSON {
		return printJSON(stdout, blockedJSON(r), 0)
	}
	if len(r.Blocked) == 0 {
		_, _ = fmt.Fprintln(stdout, "nothing blocked")
		return 0, nil
	}
	t := newTable(stdout, "NAME", "KIND", "COUNT")
	ech := false
	for _, b := range r.Blocked {
		t.row(b.Name, b.Kind, strconv.FormatUint(b.Count, 10))
		ech = ech || b.Kind == egress.KindECH
	}
	t.flush()
	if r.BlockedLost > 0 {
		_, _ = fmt.Fprintf(stdout, "and %d more\n", r.BlockedLost)
	}
	if ech {
		_, _ = fmt.Fprintln(stdout, echHint)
	}
	return 0, nil
}

// echHint follows an ech line, which a browser is the usual cause of (docs/sandbox.md,
// Browsers).
const echHint = `
ech: a connection that hid which server it wanted, so it was refused. Browsers do this on
every connection. In a session Chrome and Playwright's channel "chromium" have it turned
off; Playwright's default headless browser does not: launch it with channel: "chromium".`

func sandboxLifecycle(in *install, sub string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("sandbox "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	discard := fs.Bool("discard", false, "even though it has changes nobody applied")
	asJSON := jsonFlag(fs)
	var creds *credentialFlags
	if sub == "start" {
		creds = addCredentialFlags(fs, true)
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) != 1 {
		return 2, fmt.Errorf("sandbox %s takes one session name", sub)
	}
	needs := jsonNeeds(*asJSON)
	if sub == "start" {
		needs = 0 // every manager says enough
		if *asJSON {
			stdin = nil // it asks nothing, also in a console
		}
		if err := ensureSandboxImage(in, stdin, stdout, stderr); err != nil {
			return 1, err
		}
	}
	op := map[string]manager.Op{"start": manager.OpStart, "stop": manager.OpStop, "rm": manager.OpRemove}[sub]
	req := &manager.Request{Op: op, Name: pos[0], Discard: *discard, Needs: needs}
	if creds != nil {
		if err := creds.fill(in, req); err != nil {
			return 2, err
		}
	}
	r, err := sandboxOne(in, req, stderr)
	if err != nil {
		return 1, err
	}
	switch {
	case *asJSON && sub == "start":
		return printJSON(stdout, schema.SandboxStart{Schema: SchemaVersion, Session: sessionJSON(r.Session)}, 0)
	case *asJSON:
		return printJSON(stdout, schema.SandboxStop{Schema: SchemaVersion, Session: sessionJSON(r.About), Removed: r.Removed}, 0)
	}
	if r.Session != nil {
		_, _ = fmt.Fprintf(stdout, "%s is running. `hyperbutler sandbox shell %s` opens a terminal.\n", r.Session.Name, r.Session.Name)
	}
	return 0, nil
}
