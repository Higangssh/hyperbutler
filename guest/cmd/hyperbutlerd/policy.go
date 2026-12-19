package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Higangssh/hyperbutler/internal/guestctl"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// guestPolicy installs the guest policy document (ADR 0013, phase 2). The broker puts
// the document's hash on the kernel command line; the host's engine sends the bytes; a
// document is installed only when its hash is that one. With a hash on the command
// line dockerd does not start until the document is installed (readyGate).
//
// Installing it starts the registry gate and locks dockerd's settings (locks.go). The
// load and import check in the API relay is not done yet.
type guestPolicy struct {
	// enforced is set when the command line carries policy.CmdlineKey at all, even a
	// malformed one: then want is zero, nothing matches, and dockerd never starts.
	enforced bool
	want     policy.Hash
	path     string // the installed document, root only, on the /run tmpfs
	// install makes the document take effect, once, before dockerd is let start.
	// restarted says an earlier hyperbutlerd did that and dockerd may be running.
	install func(doc *policy.GuestDoc, restarted bool) error
	// err is why a document found at a restart could not take effect again.
	err error

	// ready, if set, is called after a document is installed: dockerd may start.
	ready func()

	mu   sync.Mutex
	done bool
}

// newGuestPolicy reads the policy hash from the kernel command line text, or fails
// closed when cmdErr says the command line could not be read: a guest that cannot tell
// whether it has a policy acts as if it had one that nothing matches. A document
// installed by an earlier hyperbutlerd (which the init restarts if it dies) is taken up
// again if it still has the command line's hash.
func newGuestPolicy(cmdline string, cmdErr error, path string, install func(*policy.GuestDoc, bool) error) *guestPolicy {
	p := &guestPolicy{path: path, install: install}
	h, ok, err := policy.HashFromCmdline(cmdline)
	if cmdErr != nil {
		err = cmdErr
	}
	switch {
	case err != nil:
		p.enforced = true // want stays zero: nothing is accepted
		logf("policy: %v: dockerd will not start", err)
	case ok:
		p.enforced, p.want = true, h
	}
	if p.enforced && !p.want.IsZero() {
		//nolint:gosec // G304: path is hyperbutlerd's own file under /run/hyperbutler
		if b, err := os.ReadFile(path); err == nil && policy.HashOf(b) == p.want {
			doc, err := policy.DecodeGuestDoc(b)
			if err == nil {
				err = p.install(doc, true)
			}
			if p.err = err; err == nil {
				p.done = true
				logf("policy: the installed document has the command line's hash")
			}
		}
	}
	return p
}

// apply installs data if its hash is the command line's.
func (p *guestPolicy) apply(data []byte) guestctl.PolicyResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	fail := func(code guestctl.PolicyCode, format string, a ...any) guestctl.PolicyResult {
		r := guestctl.PolicyResult{Code: code, Message: clip(fmt.Sprintf(format, a...))}
		logf("policy: %s", r.Message)
		return r
	}
	if !p.enforced {
		return fail(guestctl.PolicyNotEnforced, "the kernel command line has no policy hash; the document was dropped")
	}
	if p.want.IsZero() || policy.HashOf(data) != p.want {
		return fail(guestctl.PolicyMismatch, "the document's hash is not the one on the kernel command line")
	}
	if p.done {
		return guestctl.PolicyResult{Code: guestctl.PolicyOK} // the same document again: a reconnect
	}
	doc, err := policy.DecodeGuestDoc(data)
	if err != nil {
		return fail(guestctl.PolicyMalformed, "%v", err)
	}
	if err := p.install(doc, false); err != nil {
		return fail(guestctl.PolicyMalformed, "install: %v", err)
	}
	if err := writeFileAtomic(p.path, data); err != nil {
		// Not installed, and dockerd keeps waiting. The engine treats every refusal as
		// final and stops the VM: a tmpfs that cannot take 1 MiB will not do better on
		// the next connection.
		return fail(guestctl.PolicyMalformed, "install: %v", err)
	}
	p.done = true
	logf("policy: installed a %d-byte document", len(data))
	if p.ready != nil {
		p.ready()
	}
	return guestctl.PolicyResult{Code: guestctl.PolicyOK}
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readyGate writes the daemon.ready marker the init starts dockerd on, once dockerd's
// daemon.json transfer has settled and, when the command line carries a policy hash,
// the policy document is installed, in whichever order. The init does not time out
// waiting for it when there is a hash (guest/prototype/init).
type readyGate struct {
	path string

	mu             sync.Mutex
	daemon, policy bool
	done           bool
}

// newReadyGate returns a gate that still waits for daemon.json when daemonCfg is set,
// and for the policy document when enforced is set. A marker left by an earlier
// hyperbutlerd counts as written.
func newReadyGate(path string, daemonCfg, enforced bool) *readyGate {
	g := &readyGate{path: path, daemon: !daemonCfg, policy: !enforced}
	if _, err := os.Stat(path); err == nil {
		g.done = true
	}
	g.mu.Lock()
	g.maybeLocked()
	g.mu.Unlock()
	return g
}

func (g *readyGate) daemonSettled() { g.mu.Lock(); g.daemon = true; g.maybeLocked(); g.mu.Unlock() }
func (g *readyGate) policyInstalled() {
	g.mu.Lock()
	g.policy = true
	g.maybeLocked()
	g.mu.Unlock()
}

// open reports whether the marker is written: dockerd is (being) started.
func (g *readyGate) open() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.done }

func (g *readyGate) maybeLocked() {
	if g.done || !g.daemon || !g.policy {
		return
	}
	// An empty marker; the init (root) only tests that it exists.
	if err := os.WriteFile(g.path, nil, 0o600); err != nil && !errors.Is(err, fs.ErrExist) {
		logf("daemon.json ready file: %v", err)
		return
	}
	g.done = true
}

// cmdlineHas reports whether the kernel command line text has the argument arg.
func cmdlineHas(cmdline, arg string) bool {
	for _, a := range strings.Fields(cmdline) {
		if a == arg {
			return true
		}
	}
	return false
}

// readCmdline returns the kernel command line text at path, bounded.
func readCmdline(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the -cmdline flag, /proc/cmdline in a guest
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	var b bytes.Buffer
	if _, err := b.ReadFrom(io.LimitReader(f, 64<<10)); err != nil {
		return "", err
	}
	return b.String(), nil
}
