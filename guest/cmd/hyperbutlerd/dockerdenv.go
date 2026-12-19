package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/Higangssh/hyperbutler/guest/internal/regate"
	"github.com/Higangssh/hyperbutler/internal/dockerenv"
	"github.com/Higangssh/hyperbutler/internal/guestctl"
)

// dockerdEnv are the files of dockerd's environment (REQ-UX-009) on the /run tmpfs.
// The init exports the KEY=VALUE lines of env (only dockerenv.EnvNames) into each
// dockerd it starts; SSL_CERT_FILE names bundle, the stock CA bundle plus the host's
// extra CA certificates. Containers are not changed: like Docker Desktop, the
// certificates are for dockerd's own pulls and pushes (and BuildKit's), not for what
// runs in a container.
type dockerdEnv struct {
	env    string // KEY=VALUE lines; absent: none
	bundle string // the combined CA bundle; absent: the stock bundle is used
	stock  string // the image's stock bundle (/etc/ssl/certs/ca-certificates.crt)
	// host keeps the document the host sent when the registry gate uses its proxies
	// (locks.env), for a restarted hyperbutlerd.
	host string
}

// readOpt reads path; a missing file is nil, not an error.
func readOpt(path string) ([]byte, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: fixed paths from the command line, not host input
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// writeOpt replaces path with data atomically, or removes it for nil data.
func writeOpt(path string, data []byte) error {
	if data == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	tmp := path + ".new"
	_ = os.Remove(tmp) // a leftover would keep its mode
	// 0600: the environment can hold proxy credentials; only root (dockerd) reads it.
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// files renders doc, with the CA certificates certs (DER) in place of its own, as the
// contents of env and bundle (nil: no file).
func (e *dockerdEnv) files(doc *dockerenv.Doc, certs [][]byte) (env, bundle []byte, added int, err error) {
	if len(certs) > 0 {
		stock, err := readOpt(e.stock)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("read the stock CA bundle: %w", err)
		}
		bundle, added = dockerenv.Bundle(stock, certs)
	}
	path := ""
	if bundle != nil {
		path = e.bundle
	}
	if kv := doc.Environ(path); len(kv) > 0 {
		env = []byte(strings.Join(kv, "\n") + "\n")
	}
	return env, bundle, added, nil
}

// applyEnv installs the host's dockerd environment (data: an encoded dockerenv.Doc,
// empty for none) and restarts dockerd when it changed while dockerd runs, or when
// asked. It shares the daemon.json lock and restart protocol: one change to dockerd at
// a time, and a dockerd that does not come back with the new environment is restarted
// with the previous one (DaemonRolledBack). At boot, before the init has started
// dockerd, the files are only installed; the init starts dockerd once daemon.json is
// settled, which the host sends after the environment.
func (d *dockerdConfig) applyEnv(ctx context.Context, data []byte, restart bool) (res guestctl.EnvResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t0 := time.Now()
	defer func() { res.Duration = time.Since(t0) }()
	fail := func(code guestctl.DaemonCode, format string, a ...any) guestctl.EnvResult {
		r := guestctl.EnvResult{Code: code, Message: clip(fmt.Sprintf(format, a...))}
		logf("dockerd environment: %s", r.Message)
		return r
	}
	e := d.denv
	if e == nil {
		return fail(guestctl.DaemonFailed, "not configured")
	}
	// The messages of Decode never contain a proxy URL.
	doc, err := dockerenv.Decode(data)
	if err != nil {
		return fail(guestctl.DaemonRejected, "%v", err)
	}
	d.hostEnv = data
	doc, certs, up := d.locks.env(doc)
	env, bundle, added, err := e.files(doc, certs)
	if err != nil {
		return fail(guestctl.DaemonFailed, "%v", err)
	}
	if up != nil {
		// The proxies the host sent are the gate's; dockerd's environment names the gate
		// and stays the same, so a new proxy needs no dockerd restart.
		if err := d.setUpstream(up, bundle); err != nil {
			return fail(guestctl.DaemonFailed, "%v", err)
		}
		prev, _ := readOpt(e.host)
		if !bytes.Equal(prev, data) {
			if err := writeOpt(e.host, data); err != nil {
				return fail(guestctl.DaemonFailed, "keep the proxy settings: %v", err)
			}
			res.Flags |= guestctl.DaemonChanged
		}
	}
	prevEnv, err1 := readOpt(e.env)
	prevBundle, err2 := readOpt(e.bundle)
	if err := errors.Join(err1, err2); err != nil {
		return fail(guestctl.DaemonFailed, "read the installed environment: %v", err)
	}
	changed := !sameOpt(prevEnv, env) || !sameOpt(prevBundle, bundle)
	if changed {
		// The bundle first: an installed env never names a bundle that is not there.
		if err := errors.Join(writeOpt(e.bundle, bundle), writeOpt(e.env, env)); err != nil {
			_ = writeOpt(e.bundle, prevBundle)
			_ = writeOpt(e.env, prevEnv)
			return fail(guestctl.DaemonFailed, "install the environment: %v", err)
		}
		res.Flags |= guestctl.DaemonChanged
		logf("dockerd environment: installed (%s; %d CA certificates beyond the stock bundle)", describeEnv(doc), added)
	}
	gen, boot, err := d.dockerdGen()
	if err != nil {
		return fail(guestctl.DaemonFailed, "%v", err)
	}
	if boot {
		return res
	}
	if changed {
		restart = true // never report a changed environment that dockerd does not have
	}
	if !restart {
		return res
	}
	ctx = context.WithoutCancel(ctx) // see apply: a reconnect is no reason to roll back
	if err := os.WriteFile(d.hold, nil, 0o600); err != nil {
		return fail(guestctl.DaemonFailed, "hold file: %v", err)
	}
	defer func() { _ = os.Remove(d.hold) }()
	gen, err = d.restartDockerd(ctx, gen)
	if err == nil {
		res.Flags |= guestctl.DaemonRestarted
		logf("dockerd environment: dockerd restarted")
		return res
	}
	if !changed {
		return fail(guestctl.DaemonFailed, "dockerd did not come back after a restart: %v", err)
	}
	logf("dockerd environment: dockerd did not start with the new environment (%v); restoring the previous one", err)
	if ierr := errors.Join(writeOpt(e.bundle, prevBundle), writeOpt(e.env, prevEnv)); ierr != nil {
		return fail(guestctl.DaemonFailed, "dockerd did not start with the new environment (%v), and the previous one could not be restored: %v", err, ierr)
	}
	if _, rerr := d.restartDockerd(ctx, gen); rerr != nil {
		return fail(guestctl.DaemonFailed, "dockerd did not start with the new environment (%v), nor with the previous one (%v)", err, rerr)
	}
	r := fail(guestctl.DaemonRolledBack, "dockerd did not start with the new environment (%v); the previous one is back in effect", err)
	r.Flags = guestctl.DaemonChanged | guestctl.DaemonRestarted
	return r
}

// setUpstream gives the registry gate its proxies. bundle is dockerd's CA bundle, nil for
// the stock one.
func (d *dockerdConfig) setUpstream(up *regate.Upstream, bundle []byte) error {
	if d.regate == nil {
		return errors.New("the registry gate is not running")
	}
	if bundle == nil {
		var err error
		if bundle, err = readOpt(d.denv.stock); err != nil {
			return fmt.Errorf("read the stock CA bundle: %w", err)
		}
	}
	up.Roots = certPool(bundle)
	d.regate.SetUpstream(*up)
	return nil
}

// lock applies the installed policy document's locks from now on, and to what the host
// sent before it. g is the registry gate, nil without an allow-list. After a restart of
// hyperbutlerd (restarted) dockerd may be running with the files, which were locked when
// they were written; only the gate's proxies are read again.
func (d *dockerdConfig) lock(l *locks, g *regate.Gate, restarted bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.locks, d.regate = l, g
	if restarted {
		if !l.gated() || d.denv == nil {
			return nil
		}
		data, err := readOpt(d.denv.host)
		if err != nil {
			return err
		}
		doc, err := dockerenv.Decode(data)
		if err != nil {
			return err
		}
		_, _, up := l.env(doc)
		bundle, err := readOpt(d.denv.bundle)
		if err != nil {
			return err
		}
		return d.setUpstream(up, bundle)
	}
	if l.gated() {
		if d.denv == nil {
			return errors.New("an allow-list needs dockerd's environment (-dockerd-env)")
		}
		doc, err := dockerenv.Decode(d.hostEnv)
		if err != nil {
			return err
		}
		doc, certs, up := l.env(doc)
		env, bundle, _, err := d.denv.files(doc, certs)
		if err != nil {
			return err
		}
		if err := errors.Join(d.setUpstream(up, bundle), writeOpt(d.denv.host, d.hostEnv),
			writeOpt(d.denv.bundle, bundle), writeOpt(d.denv.env, env)); err != nil {
			return err
		}
	}
	cur, err := readOpt(d.path)
	if err != nil {
		return err
	}
	locked, err := l.daemonJSON(cur)
	if err != nil {
		logf("daemon.json: dropped, the policy document refuses it: %v", err)
		if locked, err = l.daemonJSON(nil); err != nil {
			return err
		}
	}
	return d.put(locked)
}

func sameOpt(a, b []byte) bool { return (a == nil) == (b == nil) && bytes.Equal(a, b) }

// describeEnv says which variables doc sets, never their values: proxy URLs can carry
// credentials, and this goes to the console log.
func describeEnv(doc *dockerenv.Doc) string {
	var set []string
	for _, kv := range doc.Environ("") {
		set = append(set, kv[:strings.IndexByte(kv, '=')])
	}
	if len(set) == 0 {
		return "no proxy"
	}
	return "sets " + strings.Join(set, ", ")
}
