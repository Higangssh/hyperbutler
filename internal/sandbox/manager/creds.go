//go:build windows

package manager

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/http/httpproxy"

	"github.com/Higangssh/hyperbutler/internal/netstack"
	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
	"github.com/Higangssh/hyperbutler/internal/sandbox/egress"
	"github.com/Higangssh/hyperbutler/internal/sandbox/endpoint"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

// Credentials that stay on the host (ADR 0015). A session has them from the start of its VM to
// its end.

// DefaultCredentialRequests is how many model requests a session may make each time it starts.
const DefaultCredentialRequests = 1000

// maxCredentialRequests is only a check of the number that a user gives.
const maxCredentialRequests = 1_000_000_000

const limitText = "--credential-requests needs a credential"

const openText = "--credential needs --egress dev or locked: in open, the agent could reach the provider with any key"

// attached is what a boot of a session has of its credentials. nil has none.
type attached struct {
	ep  *endpoint.Endpoint
	env []string // of every terminal and task
	// list has what is attached, in the order that the user gave.
	list []endpoint.Credential
	read func(name string) (cred.Entry, string, error)
}

// held is a provider's host that a session reaches only through a credential. name is empty if the
// session, an MCP client's, has none for it.
type held struct{ host, name string }

// network is what a boot gives a session.
type network struct {
	mode           string
	allow          []string
	names          []string // of the credentials
	limit          int64
	budget         *endpoint.Budget // nil: one of its own, with limit
	mcp            bool             // an MCP client's session
	proxy, noProxy string
	// gone says what to do if a credential is not in the store.
	gone func(name string) string
}

// attach prepares the credentials for a boot of a session, with its policy. left are the entries of
// allow that are kept out of it.
func (m *Manager) attach(n network) (a *attached, hook netstack.Egress, pol *egress.Policy, left []string, err error) {
	var hosts []held
	if n.mcp {
		hosts = providerHosts()
	}
	if len(n.names) == 0 {
		hook, pol, left, err = policyFor(n.mode, n.allow, hosts)
		return nil, hook, pol, left, err
	}
	fail := func(err error) (*attached, netstack.Egress, *egress.Policy, []string, error) {
		return nil, nil, nil, nil, err
	}
	if n.mode == string(egress.Open) {
		return fail(errors.New(openText))
	}
	if n.limit < 0 || n.limit > maxCredentialRequests {
		return fail(fmt.Errorf("--credential-requests takes 0, for no limit, to %d", maxCredentialRequests))
	}
	a = &attached{read: m.host.Credential}
	for _, name := range n.names {
		if err := cred.CheckName(name); err != nil {
			return fail(err)
		}
		e, _, err := a.read(name)
		if errors.Is(err, cred.ErrNotFound) {
			return fail(errors.New(n.gone(name)))
		}
		if err != nil {
			return fail(err)
		}
		a.list = append(a.list, endpoint.Credential{Name: name, Provider: e.Provider})
	}
	// Those with a name first: covers takes the first.
	if hook, pol, left, err = policyFor(n.mode, n.allow, append(a.hosts(), hosts...)); err != nil {
		return fail(err)
	}
	roots, err := m.host.CredentialRoots()
	if err != nil {
		return fail(err)
	}
	if !usableProxy(n.proxy) {
		// The address is not in the text: it can have a password.
		return fail(errors.New("the proxy for https (proxy.https, or HTTPS_PROXY) is not an address that hyperbutler can use"))
	}
	via := (&httpproxy.Config{HTTPSProxy: n.proxy, NoProxy: n.noProxy}).ProxyFunc()
	a.ep, err = endpoint.New(endpoint.Config{
		Credentials: a.list, Read: a.read, Budget: cmp.Or(n.budget, endpoint.NewBudget(n.limit)), Proxy: via, Roots: roots, Refused: pol.Refused, Log: m.log,
	})
	if err != nil {
		return fail(err)
	}
	a.env = a.ep.Env(netstack.Config{Subnet: netstack.DefaultSubnet}.Gateway().String())
	return a, hook, pol, left, nil
}

// usableProxy reports whether httpproxy and net/http can use a proxy. Of one that it cannot read,
// httpproxy makes another host or none, without an error.
func usableProxy(proxy string) bool {
	if proxy == "" {
		return true
	}
	if !strings.Contains(proxy, "://") {
		proxy = "http://" + proxy // as httpproxy does
	}
	u, err := url.Parse(proxy)
	return err == nil && u.Hostname() != "" && slices.Contains([]string{"http", "https", "socks5", "socks5h"}, u.Scheme)
}

// unknownCredential is attach's gone for names that the user has just given.
func unknownCredential(name string) string {
	return fmt.Sprintf("no credential named %s; \"hyperbutler sandbox credential ls\" shows them", name)
}

func (a *attached) services() []netstack.Service {
	if a == nil {
		return nil
	}
	return a.ep.Services()
}

func (a *attached) use() []cred.Use {
	if a == nil {
		return nil
	}
	return a.ep.Use()
}

// said is what a start prints of the credentials.
func (a *attached) said(limit int64) string {
	var l []string
	for _, c := range a.list {
		l = append(l, fmt.Sprintf("%s (%s)", c.Name, c.Provider))
	}
	most := fmt.Sprintf("up to %d model requests until it stops", limit)
	if limit == 0 {
		most = "no limit on requests"
	}
	return "attached credentials: " + strings.Join(l, ", ") + "; " + most
}

// variables adds the credentials' variables to the user's, for a terminal or a task that takes at
// most room of them. It refuses the user's own values for them, and a key in the command or in a
// variable: that is a mistake, which would put the key where this keeps it out of.
func (a *attached) variables(argv, env []string, room int) ([]string, error) {
	if a == nil {
		return env, nil
	}
	if left := room - len(a.env); len(env) > left {
		return nil, fmt.Errorf("%d variables; with this session's credentials, %d are left", len(env), left)
	}
	for _, e := range env {
		name, _, _ := strings.Cut(e, "=")
		if slices.ContainsFunc(a.env, func(x string) bool { return strings.HasPrefix(x, name+"=") }) {
			return nil, fmt.Errorf("%s is set by the credential %s; leave out --env %s", name, a.owner(name), name)
		}
	}
	for _, c := range a.list {
		_, key, err := a.read(c.Name)
		if err != nil {
			continue // the endpoint says so when it is used
		}
		has := func(s string) bool { return strings.Contains(s, key) }
		if slices.ContainsFunc(argv, has) || slices.ContainsFunc(env, has) {
			return nil, fmt.Errorf("the command or a variable has the key of the credential %s in it; the session does not need the key", c.Name)
		}
	}
	return slices.Concat(env, a.env), nil
}

// owner names the credential that sets a variable.
func (a *attached) owner(variable string) string {
	for _, c := range a.list {
		if endpoint.Sets(c.Provider, variable) {
			return c.Name
		}
	}
	return ""
}

// heldBy is the error for an entry of the allow-list that covers an attached provider's host.
func heldBy(h held) error {
	if h.name == "" {
		return fmt.Errorf("%s is a model provider's: a session that an MCP client makes reaches one only through a credential (hyperbutler mcp --sandbox-credential)", h.host)
	}
	return fmt.Errorf("%s is reached only through the credential %s in this session", h.host, h.name)
}

func (a *attached) hosts() []held {
	if a == nil {
		return nil
	}
	var out []held
	for _, c := range a.list {
		out = append(out, held{endpoint.Host(c.Provider), c.Name})
	}
	return out
}

// heldHosts are the hosts that the session's credentials keep out of its allow-list, now or when it
// starts again. The caller holds s.mu.
func (m *Manager) heldHosts(s *sess) []held {
	var out []held
	if s.vm != nil {
		out = s.creds.hosts()
	} else {
		for _, n := range s.rec.Credentials {
			// Without the entry nobody knows the provider. The start says that it is gone, and
			// leaves out what does not go with another one.
			if e, _, err := m.host.Credential(n); err == nil {
				out = append(out, held{endpoint.Host(e.Provider), n})
			}
		}
	}
	if s.rec.MCP {
		out = append(out, providerHosts()...)
	}
	return out
}

func covers(e egress.Entry, hosts []held) (held, bool) {
	for _, h := range hosts {
		if e.Covers(h.host) {
			return h, true
		}
	}
	return held{}, false
}

// credentialUse is what the task's record says of the credentials: since its start, and since the
// VM's.
func credentialUse(before, now []cred.Use) []task.CredentialUse {
	out := make([]task.CredentialUse, len(now))
	for i, u := range now {
		out[i] = task.CredentialUse{Task: u, Session: u}
		if i < len(before) {
			out[i].Task = u.Since(before[i])
		}
	}
	return out
}
