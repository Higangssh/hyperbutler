//go:build windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/config"
	"github.com/Higangssh/hyperbutler/internal/daemoncfg"
	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/netstack"
)

const configUsage = `Usage:
  hyperbutler config list   [--json] [--show-secrets]
  hyperbutler config get    KEY [--json] [--show-secrets]
  hyperbutler config set    KEY VALUE [--apply] [--image-dir DIR]
  hyperbutler config unset  KEY [--apply] [--image-dir DIR]
  hyperbutler config path   [--json]
  hyperbutler config daemon validate [--file FILE]
  hyperbutler config daemon apply    [--timeout DURATION]

Keys: %s
set and unset write settings.json and say what restart, if any, the change needs.
They never restart anything unless --apply is given.

Proxy URLs are shown with their password replaced by *** unless --show-secrets.

daemon.json (%s) is passed to the guest's dockerd byte for byte, plus a
build cache limit (8 GiB) when it does not configure builder.gc;
"config daemon apply" restarts dockerd (not the VM) with it and with the
proxy and CA settings (proxy.*, ca.*).
`

func configUsageText() string {
	return fmt.Sprintf(configUsage, strings.Join(config.Names(), ", "), `%LOCALAPPDATA%\hyperbutler\daemon.json`)
}

func (in *install) env() config.Env {
	return config.Env{
		Home: in.l.Home, HostCPUs: runtime.NumCPU(), Getenv: os.Getenv,
		DiskExists: func(dir string) bool { return diskExists(engine.Layout{Home: in.l.Home, Data: dir}) },
		SaveCAFile: func(b []byte) error { return engine.SaveCAExtra(in.l, b) },
		Policy:     machinePolicy(),
	}
}

// diskExists reports whether the data disk (or its metadata), or a sandbox session's disk,
// is in l.Data.
func diskExists(l engine.Layout) bool {
	for _, p := range []string{l.DiskPath(), l.DiskMetaPath(), l.DiskPath() + ".new"} {
		if _, err := os.Lstat(p); err == nil {
			return true
		}
	}
	return len(sessionDisks(l)) > 0
}

func cmdConfig(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, _ = fmt.Fprint(stdout, configUsageText())
		if len(args) == 0 {
			return &shownError{err: usagef("config: no subcommand")}
		}
		return nil
	}
	switch args[0] {
	case "list":
		return configList(args[1:], stdout, stderr)
	case "get":
		return configGet(args[1:], stdout, stderr)
	case "set", "unset":
		return configSet(args[0], args[1:], stdout, stderr)
	case "path":
		return configPath(args[1:], stdout, stderr)
	case "daemon":
		return configDaemon(args[1:], stdout, stderr)
	}
	return usagef("config: unknown subcommand %q\n\n%s", args[0], configUsageText())
}

func configList(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("config list", stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	showSecrets := fs.Bool("show-secrets", false, "show proxy passwords instead of ***")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	in, err := openInstall()
	if err != nil {
		return err
	}
	env := in.env()
	env.ShowSecrets = *showSecrets
	items := config.List(in.settings, env)
	auto := autostartFor(in)
	if *asJSON {
		return writeJSON(stdout, ConfigListJSON{Schema: SchemaVersion, SettingsFile: in.l.SettingsPath(), Keys: items, Autostart: &auto})
	}
	w := newTable(stdout, "KEY", "VALUE", "DEFAULT", "SOURCE", "APPLIES")
	for _, it := range items {
		w.row(it.Key, it.Value, it.Default, string(it.Source), applyText(it.Apply))
	}
	w.flush()
	_, _ = fmt.Fprintln(stdout, "\n"+describeAutostart(auto, in.settings != nil && in.settings.Autostart))
	if in.settings == nil {
		_, _ = fmt.Fprintf(stdout, "\nNo settings file yet (%s): every value is a default.\n", in.l.SettingsPath())
	}
	return nil
}

func applyText(a config.ApplyTime) string {
	switch a {
	case config.ApplyLive:
		return "at once"
	case config.ApplyDockerd:
		return "dockerd restart"
	case config.ApplyVM:
		return "VM restart"
	case config.ApplyFirstStart:
		return "first start"
	}
	return string(a)
}

func configGet(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("config get", stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	showSecrets := fs.Bool("show-secrets", false, "show proxy passwords instead of ***")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("config get: want one KEY")
	}
	k, err := config.Lookup(pos[0])
	if err != nil {
		return err
	}
	in, err := openInstall()
	if err != nil {
		return err
	}
	env := in.env()
	env.ShowSecrets = *showSecrets
	it := k.Get(in.settings, env)
	if *asJSON {
		return writeJSON(stdout, ConfigGetJSON{Schema: SchemaVersion, Item: it})
	}
	_, _ = fmt.Fprintln(stdout, it.Value)
	return nil
}

func configPath(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("config path", stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	home, err := engine.DefaultHome()
	if err != nil {
		return err
	}
	l := engine.Layout{Home: home, Data: home}
	// The paths are shown even when settings.json is invalid: that is when they matter.
	if s, err := engine.LoadSettings(l); err == nil {
		l.Data = s.DataDir
	}
	p := ConfigPathJSON{Schema: SchemaVersion, Home: l.Home, SettingsFile: l.SettingsPath(), DaemonJSON: l.DaemonConfigPath(), DataDir: l.Data}
	if *asJSON {
		return writeJSON(stdout, p)
	}
	_, _ = fmt.Fprintf(stdout, "settings:    %s\ndaemon.json: %s\nstate:       %s\ndata:        %s\n", p.SettingsFile, p.DaemonJSON, p.Home, p.DataDir)
	return nil
}

func configSet(verb string, args []string, stdout, stderr io.Writer) error {
	return configSetWait(verb, args, opsLockWait, stdout, stderr)
}

// configSetWait is configSet waiting at most lockWait for the operations lock (the
// window waits briefly and says it is busy rather than hang).
func configSetWait(verb string, args []string, lockWait time.Duration, stdout, stderr io.Writer) error {
	fs := newFlagSet("config "+verb, stderr)
	apply := fs.Bool("apply", false, "do the restart the change needs now (VM restart: stop and start)")
	imageDir := fs.String("image-dir", "", "with --apply: the guest image for the new start (default: the running engine's)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	want := 2
	if verb == "unset" {
		want = 1
	}
	if len(pos) != want {
		if verb == "set" {
			return usagef("config set: want KEY VALUE")
		}
		return usagef("config unset: want KEY")
	}
	k, err := config.Lookup(pos[0])
	if err != nil {
		return err
	}
	in, err := openInstall()
	if err != nil {
		return err
	}
	ops, err := in.opsLockFor(lockWait)
	if err != nil {
		return err
	}
	locked := true
	unlock := func() {
		if locked {
			_ = ops.Unlock()
			locked = false
		}
	}
	defer unlock()
	// Read again under the lock; an invalid or unreadable file stops here, unchanged.
	if err := in.reload(); err != nil {
		return err
	}
	env := in.env()
	before := k.Get(in.settings, env)
	var next *engine.Settings
	if verb == "set" {
		next, err = k.Set(in.settings, pos[1], env)
	} else {
		next, err = k.Unset(in.settings, env)
	}
	if err != nil {
		return err
	}
	after := k.Get(next, env)
	switch k.Name {
	case "autostart":
		// The task first: settings.json records the change only once it is made.
		if err := applyAutostart(in, next.Autostart, stdout); err != nil {
			return err
		}
	case "pipe":
		warnDefaultPipe(stdout, next.PipeName())
	}
	if in.settings != nil && config.Equal(next, in.settings) {
		_, _ = fmt.Fprintf(stdout, "%s is already %s; nothing changed.\n", k.Name, after.Value)
		return nil
	}
	if err := engine.SaveSettings(in.l, next); err != nil {
		return fmt.Errorf("write %s: %w", in.l.SettingsPath(), err)
	}
	_, _ = fmt.Fprintf(stdout, "%s: %s -> %s (%s)\n", k.Name, before.Value, after.Value, after.Source)
	if after.Source == config.SourceEnv {
		_, _ = fmt.Fprintf(stdout, "Note: the environment overrides this setting in this shell.\n")
	}
	up, err := in.running()
	if err != nil {
		return err
	}
	switch k.Apply {
	case config.ApplyLive:
		if k.Engine && up {
			return reloadLive(in, stdout)
		}
		_, _ = fmt.Fprintln(stdout, "Applies at once; nothing restarts.")
		return nil
	case config.ApplyFirstStart:
		_, _ = fmt.Fprintln(stdout, "Used when the data disk is created, at the first start.")
		return nil
	case config.ApplyDockerd:
		if !up {
			_, _ = fmt.Fprintln(stdout, "Applies at the next hyperbutler start.")
			return nil
		}
		if !*apply {
			_, _ = fmt.Fprintln(stdout, "Applies when dockerd restarts: run `hyperbutler config daemon apply`, or repeat this with --apply. Nothing was restarted.")
			return nil
		}
		unlock()
		_, _ = fmt.Fprintln(stdout, "Restarting dockerd (--apply; the VM keeps running).")
		return daemonApply(nil, stdout, stderr)
	}
	if !up {
		_, _ = fmt.Fprintln(stdout, "Applies at the next hyperbutler start.")
		return nil
	}
	if !*apply {
		_, _ = fmt.Fprintln(stdout, "The VM must restart to apply it: run `hyperbutler restart`, or repeat this with --apply. Nothing was restarted.")
		return nil
	}
	unlock()
	_, _ = fmt.Fprintln(stdout, "Restarting the VM (--apply).")
	return restart(*imageDir, 2*time.Minute, "the VM restarts", stdout, stderr)
}

// reloadLive asks the running engine to apply the live settings it uses (hostGateway.*)
// and waits until its state.json shows the result.
func reloadLive(in *install, stdout io.Writer) error {
	st, p, err := in.liveState()
	if err != nil {
		return err
	}
	p.Close()
	if st.Phase != engine.PhaseRunning || st.HostGateway == nil {
		// The engine applies settings.json as it is once its guest network is up.
		_, _ = fmt.Fprintf(stdout, "hyperbutler is %s; it applies this once the guest is up. Nothing restarts.\n", st.Phase)
		return nil
	}
	prev := st.HostGateway.Reloads
	if err := engine.RequestSettingsReload(st.PID, st.PIDCreated); err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			// An engine from a release without live settings: settings.json is saved.
			_, _ = fmt.Fprintln(stdout, "The running engine cannot apply settings live; this applies at the next hyperbutler start.")
			return nil
		}
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		cur, err := engine.LoadState(in.l)
		if err == nil && (cur.PID != st.PID || cur.PIDCreated != st.PIDCreated || !cur.Phase.Live()) {
			return errors.New("the engine stopped while applying the setting; see `hyperbutler logs`")
		}
		if err == nil && cur.HostGateway != nil && cur.HostGateway.Reloads > prev {
			h := cur.HostGateway
			if h.Error != "" {
				return fmt.Errorf("the running engine did not apply it: %s", printable([]byte(h.Error)))
			}
			state := "off"
			if h.Enabled {
				state = "on, ports " + h.Ports
			}
			_, _ = fmt.Fprintf(stdout, "Applied to the running engine; nothing restarted. host.docker.internal (%s): %s.\n", h.Address, state)
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("the running engine did not confirm the change within 10 s; see `hyperbutler logs`")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// --- daemon.json ------------------------------------------------------------------------

func configDaemon(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usagef("config daemon: want validate or apply")
	}
	switch args[0] {
	case "validate":
		return daemonValidate(args[1:], stdout, stderr)
	case "apply":
		return daemonApply(args[1:], stdout, stderr)
	}
	return usagef("config daemon: unknown subcommand %q (want validate or apply)", args[0])
}

// guestSubnet is the checks a daemon.json goes through here, as in the engine: the guest
// subnet and the keys the machine's policy holds.
func guestSubnet() daemoncfg.Options {
	return daemoncfg.Options{GuestSubnet: netstack.DefaultSubnet, Policy: engine.DaemonPolicy(machinePolicy())}
}

func daemonValidate(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("config daemon validate", stderr)
	file := fs.String("file", "", "the file to check (default: the daemon.json hyperbutler uses)")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	path := *file
	if path == "" {
		home, err := engine.DefaultHome()
		if err != nil {
			return err
		}
		path = engine.Layout{Home: home}.DaemonConfigPath()
	}
	b, err := engine.ReadFileBounded(path)
	if errors.Is(err, os.ErrNotExist) {
		_, _ = fmt.Fprintf(stdout, "There is no %s: dockerd runs with its defaults.\n", path)
		return nil
	}
	if err != nil {
		return err
	}
	if err := daemoncfg.Check(b, guestSubnet()); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	_, _ = fmt.Fprintf(stdout, "%s is valid for hyperbutler (%d bytes). dockerd checks it again (dockerd --validate) when it is applied.\n", path, len(b))
	return nil
}

func daemonApply(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("config daemon apply", stderr)
	timeout := fs.Duration("timeout", 3*time.Minute, "how long to wait for dockerd to restart")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	in, err := openInstall()
	if err != nil {
		return err
	}
	path := in.l.DaemonConfigPath()
	// Check here first, for a clear message; the engine checks again.
	data, err := engine.ReadDaemonJSON(in.l, guestSubnet())
	if err != nil {
		return fmt.Errorf("%w\nNothing was applied; the previous daemon.json stays in effect", err)
	}
	ops, err := in.opsLock()
	if err != nil {
		return err
	}
	defer func() { _ = ops.Unlock() }()
	up, err := in.running()
	if err != nil {
		return err
	}
	if !up {
		if data == nil {
			_, _ = fmt.Fprintf(stdout, "There is no %s. hyperbutler is not running; dockerd starts with its defaults.\n", path)
		} else {
			_, _ = fmt.Fprintf(stdout, "%s is valid. hyperbutler is not running; dockerd starts with it at the next start.\n", path)
		}
		return nil
	}
	st, p, err := in.liveState()
	if err != nil {
		return err
	}
	p.Close()
	if st.Phase != engine.PhaseRunning {
		return fmt.Errorf("hyperbutler is %s; try again once it is running", st.Phase)
	}
	var gen uint64
	if st.Daemon != nil {
		gen = st.Daemon.Applies
	}
	noteContainers(st, stdout, "dockerd restarts", "when it is up again")
	if err := engine.RequestDaemonApply(st.PID, st.PIDCreated); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "Restarting dockerd with", describeDaemonFile(path, data), "(the VM keeps running)...")
	t0 := time.Now()
	deadline := t0.Add(*timeout)
	for {
		cur, err := engine.LoadState(in.l)
		if err == nil && (cur.PID != st.PID || cur.PIDCreated != st.PIDCreated || !cur.Phase.Live()) {
			return errors.New("the engine stopped while applying daemon.json; see `hyperbutler logs`")
		}
		if err == nil && cur.Daemon != nil && cur.Daemon.Applies > gen {
			d := cur.Daemon
			var envErr error
			if d.Env != nil && d.Env.Error != "" {
				envErr = fmt.Errorf("proxy and CA settings: %s", printable([]byte(d.Env.Error)))
			}
			if d.Error != "" {
				return errors.Join(fmt.Errorf("daemon.json not applied: %s", printable([]byte(d.Error))), envErr)
			}
			_, _ = fmt.Fprintf(stdout, "dockerd restarted with %s in %.1f s.\n", describeState(d), time.Since(t0).Seconds())
			if d.Env != nil {
				_, _ = fmt.Fprintf(stdout, "Proxy and CA: %s.\n", describeEnv(d.Env))
			}
			return envErr
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no result after %v; see `hyperbutler logs`", *timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func describeDaemonFile(path string, data []byte) string {
	if data == nil {
		return "no daemon.json (dockerd defaults, build cache limited to 8 GiB)"
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%s (%d bytes, sha256 %s)", path, len(data), hex.EncodeToString(sum[:6]))
}

func describeState(d *engine.DaemonState) string {
	switch d.Source {
	case engine.DaemonNone:
		return "no daemon.json (dockerd defaults, build cache limited to 8 GiB)"
	case engine.DaemonPrevious:
		return fmt.Sprintf("the previous daemon.json (%d bytes)", d.Bytes)
	}
	return fmt.Sprintf("daemon.json (%d bytes, sha256 %s)", d.Bytes, d.SHA256[:12])
}

// describeEnv summarizes dockerd's environment; the proxies in it are redacted.
func describeEnv(e *engine.EnvState) string {
	var parts []string
	if e.HTTPProxy != "" {
		parts = append(parts, "HTTP_PROXY "+string(printable([]byte(e.HTTPProxy))))
	}
	if e.HTTPSProxy != "" {
		parts = append(parts, "HTTPS_PROXY "+string(printable([]byte(e.HTTPSProxy))))
	}
	if len(parts) == 0 {
		parts = append(parts, "no proxy")
	}
	ca := fmt.Sprintf("%d extra CA certificates", e.CACerts)
	if !e.CAImport {
		ca += " (ca.import off)"
	}
	if e.CASkipped > 0 {
		ca += fmt.Sprintf(", %d left out", e.CASkipped)
	}
	return strings.Join(append(parts, ca), ", ")
}

// daemonStatusLine summarizes the daemon.json delivery for `hyperbutler status`.
func daemonStatusLine(l engine.Layout, st *engine.State) string {
	b, err := engine.ReadFileBounded(l.DaemonConfigPath())
	file := "none"
	if err == nil {
		file = fmt.Sprintf("%d bytes", len(b))
	}
	if st == nil || st.Daemon == nil || !st.Phase.Live() {
		return fmt.Sprintf("%s (%s)", l.DaemonConfigPath(), file)
	}
	d := st.Daemon
	s := "in effect: " + describeState(d)
	if err == nil && d.Source == engine.DaemonFile {
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != d.SHA256 {
			s += "; the file changed since (hyperbutler config daemon apply)"
		}
	} else if err == nil && d.Source == engine.DaemonNone && len(bytes.TrimSpace(b)) > 0 {
		s += "; the file is not applied yet (hyperbutler config daemon apply)"
	}
	if d.Error != "" {
		s += "; last problem: " + string(printable([]byte(d.Error)))
	}
	return s
}

// --- restart ------------------------------------------------------------------------------

func cmdRestart(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("restart", stderr)
	imageDir := fs.String("image-dir", "", "the guest image for the new start (default: the running engine's)")
	timeout := fs.Duration("timeout", 2*time.Minute, "how long to wait for the Docker API")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	return restart(*imageDir, *timeout, "hyperbutler restart", stdout, stderr)
}

// restartImageDir is the image directory a restart without --image-dir uses: the one
// the engine ran (state.json), which may have come from an explicit --image-dir. A
// release build boots only the image it is pinned to, so an image there that fails
// check (engine.CheckImageDirPin: after a side-by-side upgrade, the old folder's) would
// only be refused: the restart then uses the build's own image (""), and says why
// (ignored). An image that passes is kept, wherever it is. ownDir is the build's own
// image folder (defaultImageDir).
func restartImageDir(stateDir, ownDir string, pinned bool, check func(dir string) error) (dir string, ignored error) {
	if !pinned || stateDir == "" || (ownDir != "" && engine.SamePath(stateDir, ownDir)) {
		return stateDir, nil
	}
	if err := check(stateDir); err != nil {
		return "", err
	}
	return stateDir, nil
}

// restart stops hyperbutler if it runs and starts it again, with the same guest image
// unless imageDir says otherwise. what names the restart in the container list.
func restart(imageDir string, timeout time.Duration, what string, stdout, stderr io.Writer) error {
	in, err := openInstall()
	if err != nil {
		return err
	}
	if imageDir == "" {
		if st, err := engine.LoadState(in.l); err == nil && st.ImageDir != "" {
			_, pinned := engine.ImagePin()
			var ignored error
			imageDir, ignored = restartImageDir(st.ImageDir, defaultImageDir(), pinned, engine.CheckImageDirPin)
			if ignored != nil {
				_, _ = fmt.Fprintf(stderr, "hyperbutler: the engine ran the guest image in %s, which this release build does not boot (%v);\n"+
					"        restarting with the image released with it, in %s. Pass --image-dir to choose another.\n", st.ImageDir, ignored, defaultImageDir())
			}
		}
	}
	if err := stopCommand(nil, stdout, stderr, what); err != nil {
		return err
	}
	startArgs := []string{"--timeout", timeout.String()}
	if imageDir != "" {
		startArgs = append(startArgs, "--image-dir", imageDir)
	}
	return cmdStart(startArgs, stdout, stderr)
}
