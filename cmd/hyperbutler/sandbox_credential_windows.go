//go:build windows

package main

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
	"github.com/Higangssh/hyperbutler/internal/schema"
)

// Credentials that stay on this computer (ADR 0015): `sandbox credential`, and the flags of run
// and start. The key goes from here to Windows Credential Manager and nowhere else: not to the
// manager's pipe, and not into a message.

func sandboxCredential(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 2, errors.New("sandbox credential takes add, ls or rm (`hyperbutler sandbox help`)")
	}
	sub, rest := args[0], args[1:]
	run := map[string]func(*install, *cred.Store) (int, error){
		"add": func(in *install, s *cred.Store) (int, error) {
			return credentialAdd(in, s, rest, stdin, stdout, stderr)
		},
		"ls": func(in *install, s *cred.Store) (int, error) { return credentialList(in, s, rest, stdout, stderr) },
		"rm": func(in *install, s *cred.Store) (int, error) { return credentialRemove(in, s, rest, stdout, stderr) },
	}[sub]
	if run == nil {
		return 2, fmt.Errorf("unknown command \"sandbox credential %s\": it is add, ls or rm", sub)
	}
	if sub == "add" {
		if err := policyRefuses("hyperbutler sandbox", policy.NameDisableSandbox, machinePolicy().Mandatory.DisableSandbox.V); err != nil {
			return 1, err
		}
	}
	// ls and rm clean up, so they work under that policy, and with settings that cannot be read.
	in, err := openInstallLenient()
	if err != nil {
		return 1, err
	}
	return run(in, cred.NewStore(in.l.Tag()))
}

// credentialAdvice is what add prints: hyperbutler's own limit counts requests, not money.
//
//nolint:gosec // G101: a text about keys, no key
const credentialAdvice = `Use a key that is only for this, and set a spending limit for it at the provider.
Other programs that run as you can read it from Windows Credential Manager.
`

func credentialAdd(in *install, store *cred.Store, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	fs := newFlagSet("sandbox credential add", stderr)
	provider := fs.String("provider", "", "whose key it is: anthropic")
	workspace := fs.String("workspace", "", "the workspace of an Anthropic key that belongs to the whole organization")
	replace := fs.Bool("replace", false, "store another key under a name that exists")
	asJSON := jsonFlag(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) != 1 {
		// More of them can be a key, so they are not repeated.
		return 2, errors.New("sandbox credential add takes one name; it asks for the key, or reads it from standard input")
	}
	e := cred.Entry{Name: pos[0]}
	if err := cred.CheckName(e.Name); err != nil {
		return 2, err
	}
	old, _, err := store.Read(e.Name)
	exists := !errors.Is(err, cred.ErrNotFound)
	switch {
	case errors.Is(err, cred.ErrNoStore):
		return 1, err
	case exists && !*replace:
		return 1, fmt.Errorf("the credential %s exists; --replace stores another key in it", e.Name)
	case err == nil:
		e.Provider, e.Workspace = old.Provider, old.Workspace
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if given["provider"] || e.Provider == "" {
		if *provider == "" {
			return 2, errors.New("sandbox credential add needs --provider anthropic")
		}
		p, err := cred.ParseProvider(*provider)
		if err != nil {
			return 2, err
		}
		if e.Provider != "" && p != e.Provider {
			return 1, fmt.Errorf("the credential %s is for %s; remove it first, or use another name", e.Name, e.Provider)
		}
		e.Provider = p
	}
	if given["workspace"] {
		e.Workspace = *workspace
	}
	if err := cred.CheckWorkspace(e.Provider, e.Workspace); err != nil {
		return 2, err
	}
	if f, ok := stdin.(*os.File); ok && *asJSON && isConsole(f) {
		return 2, errors.New("--json asks nothing: give the key on standard input, or leave out --json")
	}
	key, err := readKey(stdin, stderr, fmt.Sprintf("The API key for %s (it is not shown): ", e.Provider))
	if err != nil {
		return 1, err
	}
	if err := store.Write(e, key); err != nil {
		return 1, err
	}
	if *asJSON {
		e.Written = time.Now().UTC().Truncate(time.Second)
		users, _ := manager.CredentialUsers(in.sandboxDir())
		return printJSON(stdout, schema.SandboxCredentialAdd{Schema: SchemaVersion, Credential: credentialJSON(e, users), Replaced: exists}, 0)
	}
	_, _ = fmt.Fprint(stderr, credentialAdvice)
	_, _ = fmt.Fprintf(stdout, "stored %s. `hyperbutler sandbox run --credential %s DIR` uses it.\n", e.Name, e.Name)
	return 0, nil
}

func credentialJSON(e cred.Entry, users map[string][]string) schema.SandboxCredential {
	return schema.SandboxCredential{
		Name: e.Name, Provider: string(e.Provider), Workspace: e.Workspace, Stored: e.Written, Sessions: append([]string{}, users[e.Name]...),
	}
}

func credentialList(in *install, store *cred.Store, args []string, stdout, stderr io.Writer) (int, error) {
	fs := newFlagSet("sandbox credential ls", stderr)
	asJSON := jsonFlag(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) > 0 {
		return 2, errors.New("sandbox credential ls takes no arguments")
	}
	list, err := store.List()
	if err != nil && len(list) == 0 {
		return 1, err
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
	}
	users, err := manager.CredentialUsers(in.sandboxDir())
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "cannot read every session:", err)
	}
	if *asJSON {
		doc := schema.SandboxCredentialList{Schema: SchemaVersion, Credentials: make([]schema.SandboxCredential, len(list))}
		for i, e := range list {
			doc.Credentials[i] = credentialJSON(e, users)
		}
		return printJSON(stdout, doc, 0)
	}
	if len(list) == 0 {
		_, _ = fmt.Fprintln(stdout, "no credentials")
		return 0, nil
	}
	t := newTable(stdout, "NAME", "PROVIDER", "WORKSPACE", "STORED", "SESSIONS")
	for _, e := range list {
		t.row(e.Name, string(e.Provider), cmp.Or(e.Workspace, "-"), e.Written.Local().Format("2006-01-02 15:04"), cmp.Or(strings.Join(users[e.Name], " "), "-"))
	}
	t.flush()
	return 0, nil
}

func credentialRemove(in *install, store *cred.Store, args []string, stdout, stderr io.Writer) (int, error) {
	fs := newFlagSet("sandbox credential rm", stderr)
	asJSON := jsonFlag(fs)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2, err
	}
	if len(pos) != 1 {
		return 2, errors.New("sandbox credential rm takes one name")
	}
	name := pos[0]
	names, err := store.Names()
	if err != nil {
		return 1, err
	}
	if !slices.Contains(names, name) {
		if err := cred.CheckName(name); err != nil {
			return 1, err // and not the text, which can be a key
		}
		return 1, fmt.Errorf("no credential named %s; \"hyperbutler sandbox credential ls\" shows them", name)
	}
	if err := store.Remove(name); err != nil {
		return 1, err
	}
	users, err := manager.CredentialUsers(in.sandboxDir())
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "cannot read every session:", err)
	}
	if *asJSON {
		return printJSON(stdout, schema.SandboxCredentialRemove{Schema: SchemaVersion, Name: name, Sessions: append([]string{}, users[name]...)}, 0)
	}
	_, _ = fmt.Fprintf(stdout, "removed %s\n", name)
	if l := users[name]; len(l) > 0 {
		_, _ = fmt.Fprintf(stdout, "These sessions used it, and their next request to the provider fails: %s\n", strings.Join(l, " "))
	}
	return 0, nil
}

// maxKeyLine is more than any key has, with room for spaces around it.
const maxKeyLine = 4096

// readKey asks for a key without showing it, or takes one line if stdin is no console.
func readKey(stdin io.Reader, stderr io.Writer, prompt string) (string, error) {
	var line string
	var err error
	if f, ok := stdin.(*os.File); ok && isConsole(f) {
		line, err = hiddenLine(f, stderr, prompt)
	} else if stdin != nil {
		line, err = firstLine(stdin)
	}
	if err != nil {
		return "", err
	}
	if line = strings.TrimSpace(line); line == "" {
		return "", errors.New("no key was given; nothing is stored")
	}
	return line, cred.CheckKey(line)
}

func firstLine(r io.Reader) (string, error) {
	b, err := bufio.NewReaderSize(io.LimitReader(r, maxKeyLine), maxKeyLine).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read the key: %w", err)
	}
	return string(bytes.TrimPrefix(b, []byte("\ufeff"))), nil // PowerShell can put that first
}

var errKeyCanceled = errors.New("canceled; nothing is stored")

// hiddenLine reads a line from the console f without echo. Ctrl+C gives an error, after the
// console is as it was: this window would not show any typing otherwise.
func hiddenLine(f *os.File, stderr io.Writer, prompt string) (string, error) {
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return "", err
	}
	canceled := make(chan os.Signal, 1)
	signal.Notify(canceled, os.Interrupt)
	defer signal.Stop(canceled)
	defer func() { _ = windows.SetConsoleMode(h, mode) }()
	if err := windows.SetConsoleMode(h, mode&^windows.ENABLE_ECHO_INPUT|windows.ENABLE_LINE_INPUT|windows.ENABLE_PROCESSED_INPUT); err != nil {
		return "", err
	}
	_, _ = fmt.Fprint(stderr, prompt)
	defer func() { _, _ = fmt.Fprintln(stderr) }()
	type result struct {
		line string
		err  error
	}
	read := make(chan result, 1)
	go func() {
		l, err := firstLine(f)
		read <- result{l, err}
	}()
	select {
	case <-canceled:
		return "", errKeyCanceled
	case r := <-read:
		return r.line, r.err
	}
}

// credentialFlags are the flags of run and start.
type credentialFlags struct {
	names    listFlag
	none     *bool
	requests *int64
	fs       *flag.FlagSet
}

func addCredentialFlags(fs *flag.FlagSet, start bool) *credentialFlags {
	f := &credentialFlags{fs: fs, none: new(bool)}
	fs.Var(&f.names, "credential", "let the session use this stored credential, without its key (repeat)")
	f.requests = fs.Int64("credential-requests", manager.DefaultCredentialRequests, "how many model requests the session may make until it stops; 0: no limit")
	if start {
		f.none = fs.Bool("no-credential", false, "start without the credentials that the session had")
	}
	return f
}

func (f *credentialFlags) fill(in *install, req *manager.Request) error {
	if *f.none && len(f.names) > 0 {
		return errors.New("--credential and --no-credential do not go together")
	}
	f.fs.Visit(func(g *flag.Flag) {
		if g.Name == "credential-requests" {
			req.CredentialRequests = f.requests
		}
	})
	req.Credentials, req.NoCredentials = f.names, *f.none
	if len(f.names) > 0 || *f.none || req.CredentialRequests != nil {
		req.Needs = max(req.Needs, manager.NeedsCredentials)
	}
	if !*f.none && (len(f.names) > 0 || req.Op == manager.OpStart) {
		req.Proxy, req.NoProxy = credentialProxy(in)
	}
	return nil
}

// credentialProxy is what this computer's requests to a provider go through: the proxy of a
// policy or of the settings, or that of this command's environment.
func credentialProxy(in *install) (proxy, noProxy string) {
	s := in.settings
	if s == nil {
		s = &engine.Settings{}
	}
	if s = s.WithPolicy(machinePolicy()); s.HTTPSProxy != "" {
		return s.HTTPSProxy, s.NoProxy
	}
	env := httpproxy.FromEnvironment()
	return env.HTTPSProxy, env.NoProxy
}

// notForManager are variables that the manager starts without: it needs no key that this shell
// happens to have, and the last two can make Go write memory to a file or change how it does TLS.
var notForManager = []string{
	"OPENAI_API_KEY", "CODEX_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
	"GEMINI_API_KEY", "GOOGLE_API_KEY", "GODEBUG", "GOTRACEBACK",
}

func managerEnv(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(e string) bool {
		name, _, _ := strings.Cut(e, "=")
		return slices.ContainsFunc(notForManager, func(n string) bool { return strings.EqualFold(n, name) })
	})
}
