//go:build windows

package manager

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Higangssh/hyperbutler/internal/netstack"
	"github.com/Higangssh/hyperbutler/internal/sandbox/apply"
	"github.com/Higangssh/hyperbutler/internal/sandbox/copyin"
	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
	"github.com/Higangssh/hyperbutler/internal/sandbox/ctl"
	"github.com/Higangssh/hyperbutler/internal/sandbox/egress"
	"github.com/Higangssh/hyperbutler/internal/sandbox/endpoint"
	"github.com/Higangssh/hyperbutler/internal/sandbox/review"
	"github.com/Higangssh/hyperbutler/internal/sandbox/session"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
	"github.com/Higangssh/hyperbutler/internal/sandbox/wire"
	"github.com/Higangssh/hyperbutler/internal/transport"
)

// Defaults of a new session. Memory is below the Docker VM's (ADR 0009); the disk is
// sparse, so its size costs nothing until it is used.
const (
	DefaultMemoryMB = 2048
	DefaultCPUs     = 2
	DefaultDiskSize = 64 << 30

	agentWait    = 60 * time.Second // from the VM's start until sbxd answers
	shutdownWait = 20 * time.Second
	// Only the broker can end a VM, and it may not answer: it is asked every askAgain, and
	// `stop` gives up after endWait.
	askAgain = time.Second
	endWait  = 90 * time.Second
	// closeGuest is how long a guest may take to shut down when the manager ends, and closeWait
	// how long the VM may take in all. A task's end is saved after that, within the 20 s of a
	// sign-out.
	closeGuest = 8 * time.Second
	closeWait  = 12 * time.Second
	reviewWait = 10 * time.Minute
	copyWait   = 30 * time.Minute
	// maxBundleOut bounds the commits a session sends back.
	maxBundleOut = 2 << 30
	// maxReviewText bounds the diff text of one review; the rest is listed without it.
	maxReviewText = 16 << 20
)

// VM is a running session's VM.
type VM interface {
	Dialer(port uint32, wait time.Duration) transport.Dialer
	Gone() <-chan struct{}
	// CutNetwork ends the VM's network at once, and asks neither the guest nor the broker.
	CutNetwork()
	Terminate() error
	Close() error
}

// runningVM is a session's VM for as long as the manager holds it. A task uses it without the
// session's lock, so Close waits for a Terminate in progress, and a later one does nothing:
// the session's next VM has the same name for the broker.
type runningVM struct {
	VM
	// over ends when the VM is gone or the manager lets go of it.
	over  context.Context
	letGo context.CancelFunc
	mu    sync.Mutex
	// reading has a value while somebody reads the session's changes. The guest serves one
	// reader at a time, and the next one's minute for an answer would pass while it waits there.
	reading chan struct{}
}

// read takes the changes port, until done.
func (vm *runningVM) read(ctx context.Context) (done func(), _ error) {
	select {
	case vm.reading <- struct{}{}:
		return func() { <-vm.reading }, nil
	case <-vm.over.Done():
		return nil, errors.New("the session's VM ended")
	case <-ctx.Done():
		return nil, fmt.Errorf("another reader of the session's changes has not finished: %w", ctx.Err())
	}
}

// ended reports whether the VM is gone. over can end a moment later.
func (vm *runningVM) ended() bool { return vm.over.Err() != nil || isClosed(vm.Gone()) }

// Terminate asks once for the VM's end.
func (vm *runningVM) Terminate() error {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if vm.ended() {
		return nil
	}
	return vm.VM.Terminate()
}

// Close lets go of the VM.
func (vm *runningVM) Close() error {
	vm.mu.Lock()
	vm.letGo()
	vm.mu.Unlock()
	return vm.VM.Close()
}

// BootRequest is what Host.Boot gets.
type BootRequest struct {
	Name           string
	Slot           uint8
	CPUs, MemoryMB int
	DiskMeta       uint64
	Egress         netstack.Egress
	// Services are served on the gateway of the VM's network.
	Services []netstack.Service
}

// Host is what the manager needs of the machine: VMs and their disks, and what it says about
// this process.
type Host interface {
	// Disabled is the error for a new session or task while the machine's policy has turned
	// sandboxes off. It reads the policy each time.
	Disabled() error
	// JobBound reports whether this process can end with a job object that it could not leave.
	JobBound() bool
	// KeepAwake keeps the PC from going to sleep by itself until release is called.
	KeepAwake(why string) (release func(), err error)
	Boot(ctx context.Context, r BootRequest) (VM, error)
	CreateDisk(slot uint8, size uint64) (metadataBytes uint64, err error)
	RemoveDisk(slot uint8) error
	// Credential reads a stored credential with its key (cred.Store.Read), and CredentialRoots
	// gives the certificates that providers are checked against, nil for Windows' own.
	Credential(name string) (cred.Entry, string, error)
	CredentialRoots() (*x509.CertPool, error)
}

// Manager holds a user's sessions.
type Manager struct {
	host  Host
	store store
	tasks *task.Store
	log   *slog.Logger
	// now is what the tasks' time limits go by; time.Now but in a test.
	now func() time.Time
	// git is the git executable the project's history goes through.
	git string

	// unreadable counts records that could not be read: each may own a disk.
	unreadable int

	mu       sync.Mutex
	sessions map[string]*sess
	budgets  map[string]*endpoint.Budget // see budgetOf
	lastBusy time.Time
	// active counts clients being served; the manager does not end under one.
	active int
	// quit, if set, ends Run.
	quit context.CancelFunc
	// closing is set once the manager ends, to what its tasks then ended of. It takes no new
	// request from then on.
	closing task.Reason
}

// sess is one session. mu serializes what changes it: booting, reviewing, applying,
// stopping. Reads for a listing, and the manager's end, take only Manager.mu and live.
type sess struct {
	rec   *Record
	live  atomic.Pointer[runningVM] // vm, for those without mu
	terms atomic.Uint32
	tasks taskList

	mu     sync.Mutex
	vm     *runningVM
	policy *egress.Policy
	creds  *attached // of the VM that runs, or ran last
	sent   map[string]copyin.Copied
	// The newest review that was printed to a console, which a plain apply writes, and the
	// newest of the others, which only its ID applies. Nothing else is ever written.
	console, other *printedReview
	reads          uint64 // diffs so far
}

// printedReview is what one diff read and its client printed. It does not change: an apply
// moves sess.sent on, and a change whose base is no longer that is not written.
type printedReview struct {
	id    string
	read  uint64 // the session's how many-th diff read it
	items []session.Item
	// shown names the ones the diff showed whole, which is what --all may take.
	shown map[string]bool
}

// reviewID is a hash of all that decides what an apply of a review does, computed here from
// what was read, so two reviews with one ID are the same to apply. Every field has a fixed
// size or its length before it: no name the guest picks can pass for another field.
func reviewID(items []session.Item, shown map[string]bool) string {
	h := sha256.New()
	str := func(s string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		_, _ = io.WriteString(h, s)
	}
	for _, it := range items {
		var base [sha256.Size]byte
		flags := byte(0)
		if it.Change.Base != nil {
			base, flags = *it.Change.Base, 1
		}
		if shown[it.Path] {
			flags |= 2
		}
		str(it.Path)
		str(it.Refused)
		str(string(it.Risk))
		h.Write([]byte{byte(it.Kind), flags})
		h.Write(it.Sum[:])
		h.Write(base[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// New loads the sessions recorded in dir, none of them running. Problems with a record are
// logged: the rest still work.
func New(host Host, dir string, log *slog.Logger) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	m := &Manager{host: host, store: store{dir: dir}, tasks: task.NewStore(dir), log: log, now: time.Now, git: "git", sessions: map[string]*sess{}, lastBusy: time.Now()}
	recs, errs := m.store.load()
	for _, err := range errs {
		log.Warn("a session's record could not be read", "err", err)
	}
	m.unreadable = len(errs)
	var used [MaxSlot + 1]bool
	for _, r := range recs {
		if used[r.Slot] {
			// Removing either would remove the other's disk. Only a crash or a hand reaches this.
			log.Warn("two sessions' records name one disk; this one is ignored", "session", r.Name, "slot", r.Slot)
			m.unreadable++
			continue
		}
		used[r.Slot] = true
		m.sessions[r.Name] = &sess{rec: r, sent: sentFromRecord(r.Sent)}
	}
	m.loadTasks()
	return m, nil
}

// IdleSince reports since when no session has run, zero while one does.
func (m *Manager) IdleSince() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active > 0 {
		m.lastBusy = time.Now()
		return time.Time{}
	}
	for _, s := range m.sessions {
		if s.live.Load() != nil {
			m.lastBusy = time.Now()
			return time.Time{}
		}
	}
	return m.lastBusy
}

// End makes Run end every session and return. why is what their tasks ended of.
func (m *Manager) End(why task.Reason) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.end(why)
}

// end is End for a caller that holds m.mu. The first reason stays.
func (m *Manager) end(why task.Reason) {
	if m.closing == "" {
		m.closing = why
	}
	if m.quit != nil {
		m.quit()
	}
}

// ending returns why the manager ends, or "" if it does not.
func (m *Manager) ending() task.Reason {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closing
}

// quitIfIdle ends the manager if no session runs and it serves only this many clients. A
// session that is just starting has its client. The decision and the end of all new requests
// are one step, so no session starts in between.
func (m *Manager) quitIfIdle(clients int) (Reply, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var r Reply
	var names []string
	for name, s := range m.sessions {
		if s.live.Load() != nil {
			r.Sessions = append(r.Sessions, info(s))
			names = append(names, name)
		}
	}
	if len(names) > 0 {
		sort.Strings(names)
		return r, fmt.Errorf("sessions run: %s", strings.Join(names, ", "))
	}
	if m.active > clients {
		return r, errors.New("another sandbox command is at work")
	}
	m.end(task.ManagerEnded)
	return r, nil
}

// Close ends every running session side by side, in order if the guest answers soon; their
// disks and records stay. It returns when the tasks' ends are saved, or cannot be.
//
// Windows holds a sign-out for 20 s at most. So this waits neither for a session's lock, which
// a review can hold, nor for a broker that does not answer: the broker ends the VMs of a
// process that is gone.
func (m *Manager) Close() {
	m.mu.Lock()
	m.end(task.ManagerEnded)
	why := m.closing
	var wg sync.WaitGroup
	for _, s := range m.sessions {
		wg.Go(func() { m.closeSession(s, why) })
	}
	m.mu.Unlock()
	wg.Wait()
}

func (m *Manager) closeSession(s *sess, why task.Reason) {
	if vm := s.live.Load(); vm != nil {
		s.tasks.ending(why)
		asked := make(chan struct{})
		go func() {
			defer close(asked)
			if askShutdown(vm.over, vm) == nil {
				select {
				case <-vm.over.Done():
				case <-time.After(closeGuest):
				}
			}
			_ = vm.Terminate()
		}()
		select {
		case <-asked:
		case <-time.After(closeWait):
			m.log.Warn("a session's VM did not end in time", "session", s.rec.Name)
			vm.letGo() // so its task ends now, and is saved
			s.tasks.settle()
			return // to release it would be one more wait for the same broker
		}
		vm.letGo()
	}
	s.tasks.settle()
	released := make(chan struct{})
	go func() {
		defer close(released)
		s.mu.Lock()
		defer s.mu.Unlock()
		m.endVM(s)
	}()
	select {
	case <-released:
	case <-time.After(closeWait):
	}
}

func (m *Manager) find(name string) (*sess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[name]; s != nil {
		return s, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrNoSession, name)
}

// Handle answers one request. progress is told what a long one is doing.
//
// Its caller has the reply in hand, so an OpDiff here is a review at once; Serve, whose
// client may be gone, waits for OpPrinted.
func (m *Manager) Handle(ctx context.Context, req *Request, progress func(string)) (Reply, error) {
	switch req.Op {
	case OpRun, OpStart, OpTaskRun, OpTaskStart:
		// The broker refuses a VM, but does not see a task in a session that runs.
		if err := m.host.Disabled(); err != nil {
			return Reply{}, err
		}
	}
	if req.MCP != nil {
		if err := m.admit(req); err != nil {
			return Reply{}, err
		}
		if req.Op == OpList {
			return m.clientList(req.MCP), nil
		}
	}
	switch req.Op {
	case OpPing:
		return Reply{Protocol: Protocol, JobBound: m.host.JobBound()}, nil
	case OpQuitIfIdle:
		return m.quitIfIdle(1)
	case OpQuit:
		m.End(task.ManagerEnded)
		return Reply{}, nil
	case OpRun:
		return m.run(ctx, req, progress, nil)
	case OpTaskRun:
		return m.taskRun(ctx, req, progress)
	case OpList:
		return m.list(), nil
	case OpTaskList:
		return m.taskList(req.Name)
	}
	s, err := m.find(req.Name)
	if err != nil {
		return Reply{}, err
	}
	switch req.Op {
	case OpStart:
		return m.start(ctx, s, req, progress)
	case OpStop:
		return m.stop(ctx, s, req.Discard, false, progress)
	case OpRemove:
		return m.stop(ctx, s, req.Discard, true, progress)
	case OpDiff:
		r, keep, err := m.diff(ctx, s, req)
		if err != nil || req.MCP != nil {
			return r, err
		}
		return r, keep(req.Console)
	case OpApply, OpApplyReview:
		return m.apply(s, req)
	case OpCommits:
		return m.commits(ctx, s, req)
	case OpAllow:
		return m.allow(s, req.Allow)
	case OpBlocked:
		return m.blocked(s)
	case OpTaskStart:
		return m.taskStart(ctx, s, req)
	case OpTaskGet, OpTaskOutput, OpTaskStop, OpTaskRecord:
		t, err := s.task(req.Task)
		if err != nil {
			return Reply{}, err
		}
		switch req.Op {
		case OpTaskGet:
			return t.get(ctx, taskWait(req)), nil
		case OpTaskOutput:
			return t.read(ctx, req.Offset, taskWait(req))
		case OpTaskRecord:
			return t.known(ctx, taskWait(req))
		}
		return t.halt(ctx)
	}
	return Reply{}, fmt.Errorf("unknown request %q", req.Op)
}

func info(s *sess) Info {
	r := s.rec
	in := Info{Name: r.Name, Dir: r.Dir, Running: s.live.Load() != nil, Kept: r.Kept, Mode: r.Mode, MemoryMB: r.MemoryMB, Created: r.Created, Credentials: slices.Clone(r.Credentials), CredentialsLost: r.CredentialsLost, MCP: r.MCP}
	if t := s.tasks.get(0); t != nil {
		in.Task = t.record()
	}
	return in
}

// about is info for Reply.About.
func about(s *sess) *Info { in := info(s); return &in }

func (m *Manager) list() Reply {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Info, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, info(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return Reply{Sessions: out}
}

// policyFor makes a session's egress hook: nil for open. Nothing in it leads to one of hosts; left
// are the entries of allow that would, and are not in it.
func policyFor(mode string, allow []string, hosts []held) (_ netstack.Egress, _ *egress.Policy, left []string, err error) {
	md, err := egress.ParseMode(mode)
	if err != nil {
		return nil, nil, nil, err
	}
	var entries []egress.Entry
	if md == egress.Dev {
		for _, e := range egress.DevPreset() {
			if _, taken := covers(e, hosts); !taken {
				entries = append(entries, e)
			}
		}
	}
	for _, a := range allow {
		e, err := egress.ParseEntry(a)
		if err != nil {
			return nil, nil, nil, err
		}
		if _, taken := covers(e, hosts); taken {
			left = append(left, a)
			continue
		}
		entries = append(entries, e)
	}
	hook, pol, err := egress.Hook(md, entries, egress.Options{})
	return hook, pol, left, err
}

// reserve picks the session's name and slot and makes it known, so two runs at once
// cannot take the same ones.
func (m *Manager) reserve(req *Request, limit int64) (*sess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name := req.Name
	if name == "" {
		var b [3]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		name = "sbx-" + hex.EncodeToString(b[:])
	}
	if err := CheckName(name); err != nil {
		return nil, err
	}
	if req.MCP != nil {
		if err := m.roomForClient(); err != nil {
			return nil, err
		}
	}
	if m.sessions[name] != nil {
		return nil, fmt.Errorf("a session named %s exists; `hyperbutler sandbox start %s` runs it, `hyperbutler sandbox rm %s` removes it", name, name, name)
	}
	var used [MaxSlot + 1]bool
	for _, s := range m.sessions {
		used[s.rec.Slot] = true
	}
	for slot := uint8(1); slot <= MaxSlot; slot++ {
		if !used[slot] {
			mem, cpus := req.MemoryMB, req.CPUs
			if mem == 0 {
				mem = DefaultMemoryMB
			}
			if cpus == 0 {
				cpus = DefaultCPUs
			}
			s := &sess{rec: &Record{
				Name: name, Slot: slot, Dir: req.Dir, Kept: req.Kept, Mode: req.Mode, Allow: req.Allow,
				CPUs: cpus, MemoryMB: mem, Created: time.Now().UTC().Truncate(time.Second),
				Credentials: slices.Clone(req.Credentials), CredentialRequests: limit,
				DirID: req.dirID,
			}}
			if req.MCP != nil {
				s.rec.MCP, s.rec.Server = true, req.MCP.Server
			}
			m.sessions[name] = s
			return s, nil
		}
	}
	var done []string
	for name, s := range m.sessions {
		if s.tasks.get(0) != nil && s.tasks.running() == nil {
			done = append(done, name)
		}
	}
	hint := ""
	if len(done) > 0 {
		sort.Strings(done)
		hint = "; the tasks of these have ended: " + strings.Join(done, ", ")
	}
	return nil, fmt.Errorf("you already have %d sessions; `hyperbutler sandbox rm NAME` removes one%s", MaxSlot, hint)
}

func (m *Manager) forget(s *sess) {
	m.mu.Lock()
	delete(m.sessions, s.rec.Name)
	m.mu.Unlock()
}

// run makes a session and copies the project into it. then, if set, is the last step, under
// the session's lock; if it fails, the session goes again.
func (m *Manager) run(ctx context.Context, req *Request, progress func(string), then func(*sess) error) (_ Reply, err error) {
	if !filepath.IsAbs(req.Dir) {
		return Reply{}, fmt.Errorf("the project %q is not an absolute path", req.Dir)
	}
	if fi, err := os.Stat(req.Dir); err != nil {
		return Reply{}, err
	} else if !fi.IsDir() {
		return Reply{}, fmt.Errorf("%s is not a folder", req.Dir)
	}
	if req.Mode == "" {
		req.Mode = string(egress.Dev)
	}
	limit := int64(0)
	switch {
	case len(req.Credentials) == 0 && req.CredentialRequests != nil:
		return Reply{}, errors.New(limitText)
	case req.CredentialRequests != nil:
		limit = *req.CredentialRequests
	case len(req.Credentials) > 0:
		limit = DefaultCredentialRequests
	}
	n := network{mode: req.Mode, allow: req.Allow, names: req.Credentials, limit: limit, mcp: req.MCP != nil, proxy: req.Proxy, noProxy: req.NoProxy, gone: unknownCredential}
	if n.mcp && len(n.names) > 0 {
		b, err := m.budgetOf(req.MCP, limit)
		if err != nil {
			return Reply{}, err
		}
		n.budget = b
	}
	creds, hook, pol, left, err := m.attach(n)
	if err != nil {
		return Reply{}, err
	}
	if len(left) > 0 {
		e, _ := egress.ParseEntry(left[0])
		hosts := creds.hosts()
		if n.mcp {
			hosts = append(hosts, providerHosts()...)
		}
		h, _ := covers(e, hosts)
		return Reply{}, heldBy(h)
	}
	room := ctl.MaxEnv
	if then != nil {
		room = task.MaxEnv
	}
	if _, err := creds.variables(req.Argv, req.Env, room); err != nil {
		return Reply{}, err // before the VM and the copy
	}
	plan, err := copyin.Select(req.Dir, copyin.Options{Include: req.Include, Git: m.git})
	if err != nil {
		return Reply{}, err
	}
	if !req.LargeOK && (plan.Total > copyin.DefaultMaxTotal || len(plan.TooBig) > 0) {
		return Reply{}, fmt.Errorf("the project is %d MiB in %d files, %d of them over the %d MiB limit; --large copies it anyway", plan.Total>>20, len(plan.Files), len(plan.TooBig), copyin.DefaultMaxFile>>20)
	}
	s, err := m.reserve(req, limit)
	if err != nil {
		return Reply{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policy, s.creds = pol, creds
	disk := false
	defer func() {
		if err == nil {
			return
		}
		m.endVM(s)
		if disk {
			if rerr := m.host.RemoveDisk(s.rec.Slot); rerr != nil {
				m.log.Warn("remove a failed session's disk", "session", s.rec.Name, "err", rerr)
			}
		}
		_ = m.store.remove(s.rec.Name)
		m.forget(s)
	}()
	size := req.DiskSize
	if size == 0 {
		size = DefaultDiskSize
	}
	// No record owns this slot, so a disk there is what a failed run left. With a record
	// that could not be read it may be someone's work, and CreateDisk refuses it.
	if m.unreadable == 0 {
		if err := m.host.RemoveDisk(s.rec.Slot); err != nil {
			return Reply{}, err
		}
		if err := m.removeTasks(s.rec.Name); err != nil {
			return Reply{}, err
		}
	}
	if s.rec.DiskMeta, err = m.host.CreateDisk(s.rec.Slot, size); err != nil {
		return Reply{}, err
	}
	disk = true
	// On disk before the VM: a crash from here on leaves a disk with a record that owns it.
	if err := m.store.save(s.rec); err != nil {
		return Reply{}, err
	}
	progress("starting the session's VM")
	if err := m.boot(ctx, s, hook); err != nil {
		return Reply{}, err
	}
	if creds != nil {
		progress(creds.said(limit))
	}
	progress(fmt.Sprintf("copying %d files (%d MiB) into the session", len(plan.Files), plan.Total>>20))
	cctx, cancel := context.WithTimeout(ctx, copyWait)
	defer cancel()
	sent, err := m.sessionOf(s).CopyIn(cctx, req.Dir, plan)
	if err != nil {
		return Reply{}, err
	}
	if plan.FromGit {
		git, err := m.history(cctx, s, req.Dir, progress)
		if err != nil {
			return Reply{}, err
		}
		s.rec.Git = git
	}
	s.sent = sent
	s.rec.Sent = sentToRecord(sent)
	if err := m.store.save(s.rec); err != nil {
		return Reply{}, err
	}
	if then != nil {
		if err := then(s); err != nil {
			return Reply{}, err
		}
	}
	r := Reply{Files: len(plan.Files), Bytes: plan.Total}
	for _, sk := range plan.Skipped {
		r.Skipped = append(r.Skipped, Skipped{Path: review.Escape(sk.Path), Reason: sk.Reason})
	}
	in := info(s)
	r.Session = &in
	return r, nil
}

func (m *Manager) sessionOf(s *sess) *session.Session {
	return sessionIn(s.vm)
}

func sessionIn(vm VM) *session.Session {
	return &session.Session{Copy: vm.Dialer(wire.CopyPort, agentWait), Changes: vm.Dialer(wire.Port, agentWait)}
}

// boot starts s's VM and watches for its end. The caller holds s.mu.
func (m *Manager) boot(ctx context.Context, s *sess, hook netstack.Egress) error {
	booted, err := m.host.Boot(ctx, BootRequest{Name: s.rec.Name, Slot: s.rec.Slot, CPUs: s.rec.CPUs, MemoryMB: s.rec.MemoryMB, DiskMeta: s.rec.DiskMeta, Egress: hook, Services: s.creds.services()})
	if err != nil {
		return err
	}
	vm := &runningVM{VM: booted, reading: make(chan struct{}, 1)}
	vm.over, vm.letGo = context.WithCancel(context.Background())
	s.vm = vm
	s.live.Store(vm)
	s.terms.Store(0) // the guest's terminals went with its last boot
	go func() {
		select {
		case <-vm.Gone():
			vm.letGo()
		case <-vm.over.Done():
			return // endVM let go of it
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.vm == vm {
			m.endVM(s)
		}
	}()
	return nil
}

// shutDown asks the guest to shut down and ends the VM if it does not. While the broker does
// not answer, it is asked again until ctx ends, and the caller keeps the VM: another session on
// the same connection would keep it running, out of reach.
func (m *Manager) shutDown(ctx context.Context, name string, vm *runningVM) error {
	if err := askShutdown(ctx, vm); err != nil {
		m.log.Warn("ask a session's guest to shut down", "session", name, "err", err)
	} else {
		select {
		case <-vm.over.Done():
		case <-ctx.Done():
		case <-time.After(shutdownWait):
			m.log.Warn("a session's guest did not shut down in time", "session", name)
		}
	}
	for logged := false; ; logged = true {
		err := vm.Terminate()
		if err == nil {
			return nil
		}
		if !logged {
			m.log.Warn("a session's VM could not be ended; trying again", "session", name, "err", err)
		}
		select {
		case <-vm.over.Done():
			return nil
		case <-ctx.Done():
			return err
		case <-time.After(askAgain):
		}
	}
}

// endVM releases s's VM, and with it ends the task that ran there. The caller holds s.mu.
func (m *Manager) endVM(s *sess) {
	if s.vm != nil {
		_ = s.vm.Terminate()
		if err := s.vm.Close(); err != nil {
			m.log.Warn("close a session's VM", "session", s.rec.Name, "err", err)
		}
		s.vm = nil
		if t := s.tasks.running(); t != nil {
			<-t.ended
		}
	}
	s.live.Store(nil)
	s.console, s.other = nil, nil
}

// history brings the project's branches and tags in as a bundle: no reflog, stash,
// dangling objects or .git/config (ADR 0009). It reports false, and the session has no
// history, when dir is not the top of its repository: commits could not come back to it.
func (m *Manager) history(ctx context.Context, s *sess, dir string, progress func(string)) (bool, error) {
	top, err := m.gitOut(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return false, err
	}
	if same, err := sameDir(strings.TrimSpace(top), dir); err != nil || !same {
		return false, err
	}
	req := ctl.BundleRequest{}
	// An identity is only what the agent's commits are signed with, in the guest.
	if v, err := m.gitOut(ctx, dir, "config", "user.name"); err == nil {
		req.Name = strings.TrimSpace(v)
	}
	if v, err := m.gitOut(ctx, dir, "config", "user.email"); err == nil {
		req.Email = strings.TrimSpace(v)
	}
	if v, err := m.gitOut(ctx, dir, "config", "core.autocrlf"); err == nil {
		switch v = strings.TrimSpace(v); strings.ToLower(v) {
		case "true", "input", "false":
			req.AutoCRLF = v
		}
	}
	var bundle *os.File
	if commit, err := m.gitOut(ctx, dir, "rev-parse", "--verify", "-q", "HEAD^{commit}"); err == nil {
		req.Commit = strings.TrimSpace(commit)
		if head, err := m.gitOut(ctx, dir, "symbolic-ref", "-q", "HEAD"); err == nil {
			req.Head = strings.TrimSpace(head)
		}
		progress("copying the git history into the session")
		tmp, err := os.CreateTemp(m.store.dir, s.rec.Name+".*.bundle")
		if err != nil {
			return false, err
		}
		name := tmp.Name()
		_ = tmp.Close()
		defer func() { _ = os.Remove(name) }()
		// HEAD names a detached head too; bundling it needs no ref of its own.
		if _, err := m.gitOut(ctx, dir, "bundle", "create", "-q", name, "--branches", "--tags", "HEAD"); err != nil {
			return false, err
		}
		if bundle, err = os.Open(name); err != nil { //nolint:gosec // G304: the temporary file above
			return false, err
		}
		defer func() { _ = bundle.Close() }()
	}
	c, err := s.vm.Dialer(ctl.Port, agentWait).DialContext(ctx)
	if err != nil {
		return false, fmt.Errorf("session ctl port: %w", err)
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	j, err := json.Marshal(req)
	if err != nil {
		return false, err
	}
	if err := ctl.WriteFrame(c, ctl.TypeBundleIn, j); err != nil {
		return false, err
	}
	if bundle != nil {
		buf := make([]byte, ctl.MaxData)
		for {
			n, rerr := bundle.Read(buf)
			if n > 0 {
				if err := ctl.WriteFrame(c, ctl.TypeInput, buf[:n]); err != nil {
					return false, err
				}
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				return false, rerr
			}
		}
	}
	if err := ctl.WriteFrame(c, ctl.TypeInput, nil); err != nil {
		return false, err
	}
	if _, err := readEnd(c, io.Discard, 0); err != nil {
		return false, fmt.Errorf("the session did not take the history: %w", err)
	}
	return true, nil
}

// readEnd copies a ctl stream's output to w, at most limit bytes when limit is above
// zero, and returns the exit code that ends it. The guest's text comes back escaped.
func readEnd(r io.Reader, w io.Writer, limit int64) (int32, error) {
	var n int64
	for {
		t, data, err := ctl.ReadFrame(r)
		if err != nil {
			return 0, err
		}
		switch t {
		case ctl.TypeOutput:
			if n += int64(len(data)); limit > 0 && n > limit {
				return 0, fmt.Errorf("more than %d bytes", limit)
			}
			if _, err := w.Write(data); err != nil {
				return 0, err
			}
		case ctl.TypeExit:
			return ctl.ParseExit(data)
		case ctl.TypeError:
			return 0, errors.New(review.Shorten(string(data), 1024))
		default:
			return 0, fmt.Errorf("frame type %d", t)
		}
	}
}

func (m *Manager) gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, m.git, append([]string{"-C", dir}, args...)...) //nolint:gosec // G204: git with fixed subcommands; values checked by the callers
	cmd.Env = gitEnv()
	copyin.NoWindow(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		sub := args[0]
		for rest := args; len(rest) > 2 && rest[0] == "-c"; rest = rest[2:] {
			sub = rest[2]
		}
		return "", fmt.Errorf("git %s: %w: %s", sub, err, review.Shorten(strings.TrimSpace(stderr.String()), 1024))
	}
	return string(out), nil
}

// gitEnv is this process's environment without what could point git elsewhere.
func gitEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT":
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0")
}

func sameDir(a, b string) (bool, error) {
	fa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(fa, fb), nil
}

func (m *Manager) start(ctx context.Context, s *sess, req *Request, progress func(string)) (Reply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changes := len(req.Credentials) > 0 || req.NoCredentials || req.CredentialRequests != nil
	if s.vm != nil && !s.vm.ended() {
		if changes {
			return Reply{}, fmt.Errorf("a credential is attached when a session starts; stop it first, then \"hyperbutler sandbox start --credential NAME %s\"", s.rec.Name)
		}
		in := info(s)
		return Reply{Session: &in}, nil
	}
	m.endVM(s) // one that ended just now
	names, limit, gone := s.rec.Credentials, s.rec.CredentialRequests, func(n string) string {
		return fmt.Sprintf("the credential %s of this session is not stored any more; \"hyperbutler sandbox credential add %s\" stores it again, and \"hyperbutler sandbox start --no-credential %s\" starts without it", n, n, s.rec.Name)
	}
	if s.rec.CredentialsLost && len(req.Credentials) == 0 && !req.NoCredentials {
		return Reply{}, fmt.Errorf("an older hyperbutler changed this session and lost which credential it uses; \"hyperbutler sandbox start --credential NAME %[1]s\" attaches one, and \"hyperbutler sandbox start --no-credential %[1]s\" starts without", s.rec.Name)
	}
	if req.NoCredentials {
		names = nil
	} else if len(req.Credentials) > 0 {
		names, gone = slices.Clone(req.Credentials), unknownCredential
		if len(s.rec.Credentials) == 0 {
			limit = DefaultCredentialRequests
		}
	}
	switch {
	case len(names) == 0 && req.CredentialRequests != nil:
		return Reply{}, errors.New(limitText)
	case len(names) == 0:
		limit = 0
	case req.CredentialRequests != nil:
		limit = *req.CredentialRequests
	}
	creds, hook, pol, left, err := m.attach(network{mode: s.rec.Mode, allow: s.rec.Allow, names: names, limit: limit, mcp: s.rec.MCP, proxy: req.Proxy, noProxy: req.NoProxy, gone: gone})
	if err != nil {
		return Reply{}, err
	}
	if changes {
		was, wasLimit, wasLost := s.rec.Credentials, s.rec.CredentialRequests, s.rec.CredentialsLost
		m.setCredentials(s, names, limit, false)
		if err := m.store.save(s.rec); err != nil {
			m.setCredentials(s, was, wasLimit, wasLost)
			return Reply{}, err
		}
	}
	s.policy, s.creds = pol, creds
	progress("starting the session's VM")
	if err := m.boot(ctx, s, hook); err != nil {
		return Reply{}, err
	}
	if creds != nil {
		progress(creds.said(limit))
	}
	if len(left) > 0 {
		progress("not allowed while the credential is attached: " + strings.Join(escaped(left), " "))
	}
	in := info(s)
	return Reply{Session: &in}, nil
}

// setCredentials changes the session's record. The caller holds s.mu; a list reads under m.mu.
func (m *Manager) setCredentials(s *sess, names []string, limit int64, lost bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.rec.Credentials, s.rec.CredentialRequests, s.rec.CredentialsLost = names, limit, lost
}

// stop ends s's VM, in an orderly way when it can. An unnamed session and one being
// removed are deleted with it, which refuses while there are changes nobody applied:
// losing an agent's work to a command meant to tidy up costs more than a second command. So
// it does while a task runs, which may be about to make some.
func (m *Manager) stop(ctx context.Context, s *sess, discard, remove bool, progress func(string)) (Reply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gone := remove || !s.rec.Kept
	if gone && !discard {
		if t := s.tasks.running(); t != nil {
			return Reply{}, fmt.Errorf("%s/%d still runs, and this removes the session with its work; `hyperbutler sandbox task stop %s` ends the task alone, --discard removes the session anyway", s.rec.Name, t.rec.Task, s.rec.Name)
		}
		if s.vm == nil {
			return Reply{}, fmt.Errorf("%s is stopped, so its changes cannot be listed; `hyperbutler sandbox start %s` runs it, --discard removes it with whatever it holds", s.rec.Name, s.rec.Name)
		}
		items, err := m.changesLocked(ctx, s, false)
		if err != nil {
			return Reply{}, fmt.Errorf("list the session's changes: %w; --discard removes it anyway", err)
		}
		n := 0
		for _, it := range items {
			if it.Refused == "" {
				n++
			}
		}
		if n > 0 {
			return Reply{}, fmt.Errorf("%s has %d changes nobody applied; `hyperbutler sandbox diff %s` shows them, --discard removes it anyway", s.rec.Name, n, s.rec.Name)
		}
		if s.rec.Git {
			head, err := headCommit(ctx, s.vm)
			if err != nil {
				return Reply{}, fmt.Errorf("list the session's commits: %w; --discard removes it anyway", err)
			}
			if head != "" && head != s.rec.Fetched {
				return Reply{}, fmt.Errorf("%s has commits nobody fetched; `hyperbutler sandbox commits %s` brings them back, --discard removes it anyway", s.rec.Name, s.rec.Name)
			}
		}
	}
	if s.vm != nil {
		progress("stopping the session's VM")
		s.tasks.ending(task.SessionStopped)
		ectx, cancel := context.WithTimeout(ctx, endWait)
		err := m.shutDown(ectx, s.rec.Name, s.vm)
		cancel()
		if err != nil {
			s.tasks.stayed(task.SessionStopped)
			return Reply{}, fmt.Errorf("the VM of %s may still run: %w; run this again", s.rec.Name, err)
		}
		m.endVM(s)
	}
	s.console, s.other = nil, nil
	if gone {
		// The record last: a crash before it leaves a session that can be removed again.
		if err := m.host.RemoveDisk(s.rec.Slot); err != nil {
			return Reply{}, err
		}
		s.tasks.settle()
		if err := m.removeTasks(s.rec.Name); err != nil {
			return Reply{}, err
		}
		if err := m.store.remove(s.rec.Name); err != nil {
			return Reply{}, err
		}
		m.forget(s)
		s.sent, s.rec.Sent = nil, nil
	}
	return Reply{About: about(s), Removed: gone}, nil
}

// headCommit asks the guest where HEAD is, "" when that is not past the copy.
func headCommit(ctx context.Context, vm VM) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, agentWait)
	defer cancel()
	c, err := vm.Dialer(ctl.Port, agentWait).DialContext(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if err := ctl.WriteFrame(c, ctl.TypeHead, nil); err != nil {
		return "", err
	}
	var out bytes.Buffer
	code, err := readEnd(c, &out, 128)
	if err != nil {
		return "", err
	}
	if code == ctl.ExitNoCommits {
		return "", nil
	}
	if code != 0 {
		return "", fmt.Errorf("code %d", code)
	}
	return out.String(), nil
}

// askShutdown asks the guest to shut down through sbxd. The VM offers no Hyper-V shutdown
// component, and a guest that does not answer is terminated: the host has nothing in it
// that it needs.
func askShutdown(ctx context.Context, vm VM) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := vm.Dialer(ctl.Port, 3*time.Second).DialContext(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if err := ctl.WriteFrame(c, ctl.TypeShutdown, nil); err != nil {
		return err
	}
	_, err = readEnd(c, io.Discard, 0)
	return err
}

// changesLocked reads the session's changes once. It keeps nothing: only diff, which shows
// them, makes them the review that apply writes. A change this computer's file already
// matches is left out: it was applied, or the user made the same edit. The caller holds
// s.mu.
//
// For an MCP client nothing is compared: a session could write a guess into a file, and learn
// from the list whether the one here says the same.
func (m *Manager) changesLocked(ctx context.Context, s *sess, client bool) ([]session.Item, error) {
	if s.vm == nil {
		return nil, fmt.Errorf("%s is stopped; `hyperbutler sandbox start %s` runs it", s.rec.Name, s.rec.Name)
	}
	ctx, cancel := context.WithTimeout(ctx, reviewWait)
	defer cancel()
	done, err := s.vm.read(ctx)
	if err != nil {
		return nil, err
	}
	items, err := m.sessionOf(s).Review(ctx, s.sent)
	done()
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(s.rec.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	// A change of letter case is a deletion and an addition there, and here mostly one file.
	// Windows opens it by either name, so what is done already is told by the spelling here:
	// with the addition left out, the deletion alone would delete the file.
	gone, written := map[string]session.Item{}, map[string]string{}
	for _, it := range items {
		if it.Change.Delete {
			gone[review.FoldKey(it.Path)] = it
		} else {
			written[review.FoldKey(it.Path)] = it.Path
		}
	}
	names := map[string]map[string]bool{}
	renamed := func(from, to string) bool {
		return spelledHere(root, to, names) && !spelledHere(root, from, names)
	}
	kept := items[:0]
	for _, it := range items {
		if it.Refused == "" && !client {
			host, ok := hostFile(root, it.Path)
			key := review.FoldKey(it.Path)
			if it.Change.Delete {
				if to, both := written[key]; !isHere(root, it.Path) || both && renamed(it.Path, to) {
					continue
				}
			} else if ok && bytes.Equal(host, it.Change.Data) && spelledHere(root, it.Path, names) {
				continue
			} else if from, both := gone[key]; both && it.Change.Base == nil && renamed(from.Path, it.Path) && sameHere(root, from.Path, it.Path) {
				// The same file, renamed here too: what is known of it goes with the name.
				if was, ok := s.sent[from.Path]; ok {
					s.sent[it.Path] = was
					it.Change.Base = &was.Sum
				}
			}
		}
		kept = append(kept, it)
	}
	return kept, nil
}

// spelledHere reports whether p exists here in just this spelling. names holds the folders
// read so far.
func spelledHere(root *os.Root, p string, names map[string]map[string]bool) bool {
	dir := "."
	for seg := range strings.SplitSeq(p, "/") {
		have, ok := names[dir]
		if !ok {
			have = map[string]bool{}
			if f, err := root.Open(filepath.FromSlash(dir)); err == nil {
				list, _ := f.Readdirnames(-1)
				_ = f.Close()
				for _, n := range list {
					have[n] = true
				}
			}
			names[dir] = have
		}
		if !have[seg] {
			return false
		}
		dir = path.Join(dir, seg)
	}
	return true
}

// isHere reports whether something has this name here, whether it can be read or not.
func isHere(root *os.Root, p string) bool {
	_, err := root.Lstat(filepath.FromSlash(p))
	return !errors.Is(err, fs.ErrNotExist)
}

// sameHere reports whether Windows opens one file by both names. FoldKey takes some names
// for one that NTFS keeps apart, and a folder can be case-sensitive.
func sameHere(root *os.Root, a, b string) bool {
	fa, errA := root.Lstat(filepath.FromSlash(a))
	fb, errB := root.Lstat(filepath.FromSlash(b))
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// maybeOneFile is sameHere for a project that is not open, and true when it cannot tell.
func maybeOneFile(project, a, b string) bool {
	root, err := os.OpenRoot(project)
	if err != nil {
		return true
	}
	defer func() { _ = root.Close() }()
	if !isHere(root, a) || !isHere(root, b) {
		return false
	}
	_, errA := root.Lstat(filepath.FromSlash(a))
	_, errB := root.Lstat(filepath.FromSlash(b))
	return errA != nil || errB != nil || sameHere(root, a, b)
}

// hostFile reads a project file for comparison, not following a link out of the project.
func hostFile(root *os.Root, p string) ([]byte, bool) {
	fi, err := root.Lstat(filepath.FromSlash(p))
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > session.DefaultMaxFile {
		return nil, false
	}
	b, err := root.ReadFile(filepath.FromSlash(p))
	if err != nil {
		return nil, false
	}
	return b, true
}

var kindNames = map[wire.Kind]string{wire.Added: "added", wire.Modified: "modified", wire.Deleted: "deleted"}

// diff reads the session's changes for showing them. keep makes them a review; the caller
// calls it once they are printed, and says whether that was to a console.
//
// An MCP client gets no review. It sees what a file here holds only if that is what the session
// got: a session can make a file with the name of one that was left out as a secret, or that has
// got a secret since, and the diff would have that.
func (m *Manager) diff(ctx context.Context, s *sess, req *Request) (_ Reply, keep func(bool) error, _ error) {
	statOnly, client := req.StatOnly, req.MCP != nil
	s.mu.Lock()
	defer s.mu.Unlock()
	items, err := m.changesLocked(ctx, s, client)
	if err != nil {
		return Reply{}, nil, err
	}
	vm := s.vm
	s.reads++
	read := s.reads
	root, err := os.OpenRoot(s.rec.Dir)
	if err != nil {
		return Reply{}, nil, err
	}
	defer func() { _ = root.Close() }()
	r := Reply{About: about(s), Items: make([]DiffItem, 0, len(items))}
	shown := make(map[string]bool, len(items))
	text := 0
	for _, it := range items {
		d := DiffItem{Path: review.Escape(it.Path), Shown: it.Shown, Kind: kindNames[it.Kind], Risk: string(it.Risk), Refused: it.Refused}
		if client && len(req.Paths) > 0 && !slices.Contains(req.Paths, d.Path) {
			continue
		}
		seen := false
		if it.Refused == "" {
			host, ok := hostFile(root, it.Path)
			switch {
			case it.Change.Base == nil:
				d.Conflict = ok
			case !ok:
				d.Conflict = true
			default:
				d.Conflict = sha256.Sum256(host) != *it.Change.Base
			}
			if client && d.Conflict {
				if it.Change.Base != nil {
					d.Unshown = true
					r.Items = append(r.Items, d)
					continue
				}
				host = nil // all that the session has, as for a new file
			}
			td := review.TextDiff(host, it.Change.Data)
			d.Added, d.Removed, d.Binary = td.Added, td.Removed, td.Binary
			if !statOnly && text < maxReviewText {
				d.Text = td.Text
				text += len(td.Text)
				seen = !td.Cut && !td.Binary
			}
			d.Unshown = !seen && !statOnly
		}
		if seen {
			shown[it.Path] = true
		}
		r.Items = append(r.Items, d)
	}
	if client {
		return r, nil, nil
	}
	if !statOnly {
		r.Review = reviewID(items, shown)
	}
	return r, func(console bool) error {
		if statOnly {
			return nil // a list shows no change
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.vm != vm {
			return fmt.Errorf("%s stopped before its changes were printed; run diff again", s.rec.Name)
		}
		p := &printedReview{id: r.Review, read: read, items: items, shown: shown}
		for _, old := range []*printedReview{s.console, s.other} {
			if old != nil && old.id == p.id {
				p.items, p.shown = old.items, old.shown // the same bytes: one copy is enough
			}
		}
		switch now := s.console; {
		case !console:
			s.other = p
		case now == nil || now.read < read:
			s.console = p
		case now.id != p.id:
			// Whoever read the newer one would apply this, which they have not seen.
			return fmt.Errorf("a diff of %s that was read after this one is already on a console, and a plain apply writes that one; run `hyperbutler sandbox diff %s` again", s.rec.Name, s.rec.Name)
		}
		return nil
	}, nil
}

// toApply picks the review that req applies. The caller holds s.mu.
func (s *sess) toApply(req *Request) (*printedReview, error) {
	name := s.rec.Name
	if req.Op == OpApplyReview {
		for _, p := range []*printedReview{s.console, s.other} {
			if p != nil && p.id == req.Review {
				return p, nil
			}
		}
		return nil, fmt.Errorf("no review of %s has the ID %q now, so nothing was applied: a newer diff replaced it, or the session was stopped; `hyperbutler sandbox diff %s` again, read it and use the ID it prints", name, review.Shorten(req.Review, 80), name)
	}
	switch {
	case s.console != nil:
		return s.console, nil
	case s.other != nil:
		// Not its ID: a script's diff may have come after the one this person read.
		return nil, fmt.Errorf("no diff of %s was printed to a console, so nothing was applied; run `hyperbutler sandbox diff %s` in a console and apply again, or, if you read a diff in a file or a pager, add --review with the ID it printed", name, name)
	}
	return nil, fmt.Errorf("nothing was reviewed; `hyperbutler sandbox diff %s` first: apply writes what the review showed", name)
}

// applied says whether an apply since the review it comes from has written it, or another
// version of its file: its base is then not the file it was compared with.
func (s *sess) applied(it session.Item) (same, other bool) {
	now, ok := s.sent[it.Path]
	if base := it.Change.Base; ok == (base != nil) && (!ok || now.Sum == *base) {
		return false, false
	}
	if it.Change.Delete {
		same = !ok
	} else {
		same = ok && now.Sum == it.Sum
	}
	return same, !same
}

func (m *Manager) apply(s *sess, req *Request) (Reply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	from, err := s.toApply(req)
	if err != nil {
		return Reply{}, err
	}
	if s.rec.MCP && !req.Confirmed {
		args := " --all"
		if req.Op == OpApplyReview {
			args = " --review " + from.id
			if req.All {
				args += " --all"
			}
		}
		return Reply{About: about(s), Review: from.id, Confirm: true}, s.needsPerson("apply", args)
	}
	want := map[string]bool{}
	for _, p := range req.Paths {
		want[p] = true
	}
	r := Reply{About: about(s)}
	not := func(it session.Item, why Reason, words string) {
		r.Outcomes = append(r.Outcomes, Outcome{Path: it.Shown, Named: review.Escape(it.Path), Error: words, Reason: why})
	}
	var changes []apply.Change
	added := map[string]session.Item{}
	for _, it := range from.items {
		if !it.Change.Delete {
			added[review.FoldKey(it.Path)] = it
		}
	}
	for _, it := range from.items {
		renamed, respelled := added[review.FoldKey(it.Path)]
		named := want[review.Escape(it.Path)]
		delete(want, review.Escape(it.Path))
		same, other := s.applied(it)
		switch {
		case !named && !req.All:
		case it.Refused != "":
			if named {
				not(it, ReasonRefused, it.Refused)
			}
		case same:
			if named {
				not(it, ReasonApplied, "this change was applied already")
			}
		case other:
			not(it, ReasonStale, "another version of it was applied since this review; `hyperbutler sandbox diff "+s.rec.Name+"` shows what is left")
		case it.Risk != "" && !named:
			// Each of these can run code later: --all does not take them.
			not(it, ReasonRisk, "not applied: it can run code or redirect a tool ("+string(it.Risk)+"); name it with --path after reading it")
		case !named && it.Change.Delete && respelled && maybeOneFile(s.rec.Dir, it.Path, renamed.Path):
			// On its own this deletes the file, and its new name may be held back below.
			not(it, ReasonCollision, "not applied: the session has it as "+renamed.Shown+", which is the same name for Windows; rename it here yourself if you want that")
		case !named && !from.shown[it.Path]:
			not(it, ReasonNotShown, "not applied: the review did not show all of it; name it with --path")
		default:
			changes = append(changes, it.Change)
		}
	}
	for _, p := range req.Paths { // in the order asked
		if want[p] {
			delete(want, p)
			r.Outcomes = append(r.Outcomes, Outcome{Path: review.Escape(p), Named: p, Error: "not in this review; its paths are written as diff prints them", Reason: ReasonNotInReview})
		}
	}
	done, err := apply.Apply(s.rec.Dir, changes)
	if err != nil {
		return Reply{}, err
	}
	written := map[string]bool{}
	for _, o := range done {
		out := Outcome{Path: review.Escape(o.Path), Named: review.Escape(o.Path)}
		switch {
		case o.Err == nil:
			written[o.Path] = true
		case errors.Is(o.Err, apply.ErrConflict):
			out.Error, out.Reason = review.Shorten(o.Err.Error(), 400), ReasonConflict
		case errors.Is(o.Err, apply.ErrCollision), errors.Is(o.Err, apply.ErrName):
			out.Error, out.Reason = review.Shorten(o.Err.Error(), 400), ReasonCollision
		default:
			out.Error, out.Reason = review.Shorten(o.Err.Error(), 400), ReasonFailed
		}
		r.Outcomes = append(r.Outcomes, out)
	}
	// What is on this computer now is the base of the next conflict check, and what tells
	// both reviews that this change is done.
	for _, it := range from.items {
		switch {
		case !written[it.Path]:
		case it.Change.Delete:
			delete(s.sent, it.Path)
		default:
			s.sent[it.Path] = copyin.Copied{Sum: it.Sum}
		}
	}
	s.rec.Sent = sentToRecord(s.sent)
	err = m.store.save(s.rec)
	if len(written) > 0 {
		e := task.ApplyEvent{At: stamp(), Review: from.id}
		for _, it := range from.items {
			if written[it.Path] {
				f := task.AppliedFile{Path: review.Escape(it.Path), Kind: kindNames[it.Kind]}
				if !it.Change.Delete {
					f.SHA256 = hex.EncodeToString(it.Sum[:])
				}
				e.Files = append(e.Files, f)
			}
		}
		err = errors.Join(err, s.note(func(f *task.Facts) { f.AddApply(e) }))
	}
	return r, err
}

// commitsFile is a bundle of the session's commits that passed CheckBundle.
type commitsFile struct{ path, commit string }

// readCommits fetches the bundle of the commits HEAD has beyond the copy into a temporary
// file the caller removes. It returns nil when there are none.
func (m *Manager) readCommits(ctx context.Context, s *sess) (_ *commitsFile, err error) {
	c, err := s.vm.Dialer(ctl.Port, agentWait).DialContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("session ctl port: %w", err)
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if err := ctl.WriteFrame(c, ctl.TypeBundleOut, nil); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(m.store.dir, s.rec.Name+".*.out")
	if err != nil {
		return nil, err
	}
	name := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(name)
		}
	}()
	code, err := readEnd(c, tmp, maxBundleOut)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("read the session's commits: %w", err)
	}
	if code == ctl.ExitNoCommits {
		_ = os.Remove(name)
		return nil, nil
	}
	if code != 0 {
		return nil, fmt.Errorf("the session could not bundle its commits (code %d)", code)
	}
	f, err := os.Open(name) //nolint:gosec // G304: the temporary file above
	if err != nil {
		return nil, err
	}
	head := make([]byte, ctl.MaxBundleHead())
	n, rerr := io.ReadFull(f, head)
	_ = f.Close()
	if rerr != nil && !errors.Is(rerr, io.ErrUnexpectedEOF) && !errors.Is(rerr, io.EOF) {
		return nil, rerr
	}
	if err := ctl.CheckBundle(head[:n]); err != nil {
		return nil, err
	}
	return &commitsFile{path: name, commit: ctl.BundleCommit(head[:n])}, nil
}

var branchRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,100}$`)

// commits fetches the commits the agent made into a branch of the project: never a
// checkout, and no ref but that branch (ADR 0009). The bundle is the guest's, so its head
// is checked first, fsck is on, and no hook of the project runs.
func (m *Manager) commits(ctx context.Context, s *sess, req *Request) (Reply, error) {
	branch := req.Branch
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec.MCP && !req.Confirmed {
		return Reply{About: about(s), Confirm: true}, s.needsPerson("commits", "")
	}
	if s.vm == nil {
		return Reply{}, fmt.Errorf("%s is stopped; `hyperbutler sandbox start %s` runs it", s.rec.Name, s.rec.Name)
	}
	if !s.rec.Git {
		return Reply{}, fmt.Errorf("%s is not the top of a git repository, so the session has no history to bring back", s.rec.Dir)
	}
	if branch == "" {
		branch = "sandbox/" + s.rec.Name
	}
	if !branchRE.MatchString(branch) || strings.Contains(branch, "..") || strings.HasSuffix(branch, ".lock") || strings.HasSuffix(branch, "/") {
		return Reply{}, fmt.Errorf("%q is not a branch name hyperbutler takes", branch)
	}
	ctx, cancel := context.WithTimeout(ctx, copyWait)
	defer cancel()
	b, err := m.readCommits(ctx, s)
	if err != nil {
		return Reply{}, err
	}
	if b == nil {
		return Reply{About: about(s), Commits: "no new commits"}, nil
	}
	name := b.path
	defer func() { _ = os.Remove(name) }()
	hooks, err := os.MkdirTemp(m.store.dir, "nohooks")
	if err != nil {
		return Reply{}, err
	}
	defer func() { _ = os.Remove(hooks) }()
	// No force: a branch that moved on is an error, never overwritten.
	if _, err := m.gitOut(ctx, s.rec.Dir,
		"-c", "core.hooksPath="+hooks, "-c", "transfer.fsckObjects=true", "-c", "fetch.fsckObjects=true",
		"-c", "gc.auto=0", "-c", "fetch.recurseSubmodules=false",
		"fetch", "--no-tags", "--no-write-fetch-head", name, "HEAD:refs/heads/"+branch); err != nil {
		return Reply{}, fmt.Errorf("%w (a branch that moved on is not overwritten; --branch names another)", err)
	}
	s.rec.Fetched = b.commit
	fetched := task.FetchEvent{At: stamp(), Branch: review.Escape(branch), Commit: b.commit}
	if err := errors.Join(m.store.save(s.rec), s.note(func(f *task.Facts) { f.AddFetch(fetched) })); err != nil {
		return Reply{}, fmt.Errorf("the commits are in %s (%s), but this could not be saved: %w", branch, b.commit, err)
	}
	r := Reply{About: about(s), Branch: branch, Commit: b.commit}
	// One more than is listed says whether there are more.
	log, err := m.gitOut(ctx, s.rec.Dir, "log", "-n", strconv.Itoa(maxLog+1), "--format="+logFormat, "refs/heads/"+branch, "^HEAD")
	if err != nil {
		r.LogMore = true
		return r, nil //nolint:nilerr // the fetch worked; the list is a courtesy
	}
	r.Commits, r.Log, r.LogMore = readLog(log)
	return r, nil
}

const (
	// maxLog is how many commits a fetch lists.
	maxLog    = 20
	logFormat = "%h %H %s"
)

// readLog reads git's list of commits in logFormat: the first maxLog as text, a line each with
// the short name and the subject, and as data, and whether there are more. The subjects are the
// guest's. A line that is no commit, which some git settings add, is in the text alone.
func readLog(out string) (text string, commits []Commit, more bool) {
	var sb strings.Builder
	for line := range strings.SplitSeq(strings.TrimRight(out, "\n"), "\n") {
		short, rest, _ := strings.Cut(line, " ")
		id, subject, ok := strings.Cut(rest, " ")
		if ok && commitRE.MatchString(id) && strings.HasPrefix(id, short) {
			if len(commits) == maxLog {
				more = true
				break
			}
			line = short + " " + subject
			commits = append(commits, Commit{Commit: id, Subject: review.Escape(subject)})
		}
		sb.WriteString(review.Escape(line))
		sb.WriteByte('\n')
	}
	return sb.String(), commits, more
}

var commitRE = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func (m *Manager) allow(s *sess, entries []string) (Reply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if egress.Mode(s.rec.Mode) == egress.Open {
		return Reply{}, fmt.Errorf("%s is in the open mode: nothing is blocked", s.rec.Name)
	}
	hosts := m.heldHosts(s)
	parsed := make([]egress.Entry, 0, len(entries))
	for _, a := range entries {
		e, err := egress.ParseEntry(a)
		if err != nil {
			return Reply{}, err
		}
		if h, taken := covers(e, hosts); taken {
			return Reply{}, heldBy(h)
		}
		parsed = append(parsed, e)
	}
	if s.policy != nil {
		for _, e := range parsed {
			if err := s.policy.Allow(e); err != nil {
				return Reply{}, err
			}
		}
	}
	s.rec.Allow = append(s.rec.Allow, entries...)
	err := m.store.save(s.rec)
	if len(entries) > 0 {
		e := task.AllowEvent{At: stamp(), Entries: escaped(entries)}
		err = errors.Join(err, s.note(func(f *task.Facts) { f.AddAllow(e) }))
	}
	return Reply{About: about(s), Allow: slices.Clone(s.rec.Allow)}, err
}

func (m *Manager) blocked(s *sess) (Reply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := Reply{About: about(s)}
	if s.policy == nil {
		return r, nil
	}
	r.BlockedLost = s.policy.BlockedLost()
	for _, b := range s.policy.Blocked() {
		r.Blocked = append(r.Blocked, Blocked{Name: b.Name, Kind: b.Kind, Count: b.Count})
	}
	return r, nil
}

// Term connects a terminal of the session and returns the guest's connection, already
// told what it is for; after that it carries ctl frames the client reads.
func (m *Manager) Term(ctx context.Context, req *Request) (net.Conn, string, error) {
	s, err := m.find(req.Name)
	if err != nil {
		return nil, "", err
	}
	s.mu.Lock()
	vm, creds := s.vm, s.creds
	s.mu.Unlock()
	if vm == nil {
		return nil, "", fmt.Errorf("%s is stopped; `hyperbutler sandbox start %s` runs it", s.rec.Name, s.rec.Name)
	}
	if len(req.Env) > ctl.MaxEnv || len(req.Argv) > ctl.MaxArgs {
		return nil, "", errors.New("too many arguments or variables for a terminal")
	}
	if req.Attach == "main" && s.terms.Load() == 0 && s.tasks.get(0) != nil {
		return nil, "", fmt.Errorf("%s has no terminal, only a task; `hyperbutler sandbox task logs %s` shows its output, `hyperbutler sandbox shell %s` opens a terminal", s.rec.Name, s.rec.Name, s.rec.Name)
	}
	if req.Attach != "" && !terminalID.MatchString(req.Attach) {
		return nil, "", fmt.Errorf("%q is not a terminal: main, or sh-2 and on", req.Attach)
	}
	t := ctl.TermRequest{Attach: req.Attach, Argv: req.Argv, Env: req.Env, Cols: req.Cols, Rows: req.Rows}
	id := t.Attach
	if id == "" {
		if t.Env, err = creds.variables(req.Argv, req.Env, ctl.MaxEnv); err != nil {
			return nil, "", err
		}
		// The first terminal of a boot is the one `attach` goes back to by default.
		if n := s.terms.Add(1); n == 1 {
			id = "main"
		} else {
			id = fmt.Sprintf("sh-%d", n)
		}
		t.ID = id
	}
	j, err := json.Marshal(t)
	if err != nil {
		return nil, "", err
	}
	if len(j) > ctl.MaxData {
		return nil, "", errors.New("a terminal's arguments and variables are too long")
	}
	c, err := vm.Dialer(ctl.Port, agentWait).DialContext(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("session ctl port: %w", err)
	}
	if err := ctl.WriteFrame(c, ctl.TypeTerm, j); err != nil {
		_ = c.Close()
		return nil, "", err
	}
	return c, id, nil
}

// terminalID is what Term names terminals.
var terminalID = regexp.MustCompile(`^(main|sh-[1-9][0-9]{0,5})$`)

// Serve answers one client on c: one request after any pings, and for OpTerm the terminal
// until either end closes. A manager that ends hangs up without an answer, which tells the
// client to wait for its end and start the next one.
func (m *Manager) Serve(ctx context.Context, c net.Conn) {
	defer func() { _ = c.Close() }()
	m.mu.Lock()
	m.active++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.active--
		m.lastBusy = time.Now()
		m.mu.Unlock()
	}()
	br := bufio.NewReaderSize(c, 64<<10)
	enc := json.NewEncoder(c)
	var req Request
	for {
		line, err := readLine(br, maxRequest)
		if err != nil || m.ending() != "" {
			return
		}
		req = Request{}
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(Reply{Error: "a bad request: " + err.Error()})
			return
		}
		if req.Op != OpPing && req.Op != OpQuitIfIdle {
			break
		}
		r, err := m.Handle(ctx, &req, nil)
		if err != nil {
			r.Error = err.Error()
		}
		if enc.Encode(r) != nil || req.Op == OpQuitIfIdle && err == nil {
			return
		}
	}
	if req.Op == OpTerm && req.MCP == nil {
		g, id, err := m.Term(ctx, &req)
		if err != nil {
			_ = enc.Encode(Reply{Error: err.Error()})
			return
		}
		defer func() { _ = g.Close() }()
		if err := enc.Encode(Reply{Terminal: id}); err != nil {
			return
		}
		// The frames go through unread: the client decodes them, bounded (ctl.ReadFrame).
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(g, br); done <- struct{}{} }()
		go func() { _, _ = io.Copy(c, g); done <- struct{}{} }()
		<-done
		return
	}
	if req.Op == OpDiff {
		m.serveDiff(ctx, &req, br, enc)
		return
	}
	r, err := m.Handle(ctx, &req, func(p string) { _ = enc.Encode(Reply{Progress: p}) })
	if err != nil {
		r.Error = err.Error()
	}
	_ = enc.Encode(r)
}

// serveDiff answers an OpDiff. A client that leaves ends the reading, and what it did not
// print is not kept as a review. One that is stuck printing, into a pager say, holds no
// session, only the manager's own exit.
func (m *Manager) serveDiff(ctx context.Context, req *Request, br *bufio.Reader, enc *json.Encoder) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The goroutine ends with the connection, which Serve closes.
	type answer struct {
		printed, console bool
		review           string
	}
	answered := make(chan answer, 1)
	go func() {
		var next Request
		line, err := readLine(br, maxRequest)
		ok := err == nil && json.Unmarshal(line, &next) == nil && next.Op == OpPrinted
		if !ok {
			cancel()
		}
		answered <- answer{ok, next.Console, next.Review}
	}()
	var s *sess
	var err error
	if req.MCP != nil {
		err = m.admit(req)
	}
	if err == nil {
		s, err = m.find(req.Name)
	}
	if err != nil {
		_ = enc.Encode(Reply{Error: err.Error()})
		return
	}
	r, keep, err := m.diff(ctx, s, req)
	if err != nil {
		_ = enc.Encode(Reply{Error: err.Error()})
		return
	}
	select {
	case <-answered:
		return // it left, or cannot have printed what it does not have yet
	default:
	}
	if err := enc.Encode(r); err != nil || req.StatOnly || req.MCP != nil {
		return
	}
	a := <-answered
	if !a.printed {
		return
	}
	var done Reply
	switch {
	case a.review == "":
		// v0.4.0-rc.3 and older do not name it. Or it said so before it had the reply.
		done.Error = "nothing was kept for apply: this hyperbutler.exe is older than the running sandbox manager and did not say which review it printed; run `hyperbutler sandbox diff " + req.Name + "` again with the newer hyperbutler.exe"
	case a.review != r.Review:
		done.Error = "nothing was kept for apply: what was printed is another review than the one that was read; run `hyperbutler sandbox diff " + req.Name + "` again"
	default:
		if err := keep(a.console); err != nil {
			done.Error = err.Error()
		}
	}
	_ = enc.Encode(done)
}

const maxRequest = 8 << 20

func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		b, err := r.ReadSlice('\n')
		out = append(out, b...)
		if len(out) > limit {
			return nil, fs.ErrInvalid
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return out, err
	}
}
