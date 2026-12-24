//go:build windows

package manager

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
	"github.com/Higangssh/hyperbutler/internal/sandbox/ctl"
	"github.com/Higangssh/hyperbutler/internal/sandbox/egress"
	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

const (
	aKey     = "sk-ant-manager-test-0123456789"
	provider = "api.anthropic.com"
)

// guestSide makes HTTP requests as a program in the session does, without a network.
type guestSide struct {
	conns chan net.Conn
	over  chan struct{}
	once  sync.Once
	c     *http.Client
}

func (g *guestSide) Accept() (net.Conn, error) {
	select {
	case c := <-g.conns:
		return c, nil
	case <-g.over:
		return nil, net.ErrClosed
	}
}
func (g *guestSide) Close() error { g.once.Do(func() { close(g.over) }); return nil }
func (g *guestSide) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 168, 127, 1), Port: 8702}
}

// guestSide serves the session's endpoint until the test ends.
func (r *rig) guestSide(name string) *guestSide {
	r.t.Helper()
	l := r.vm(name).request.Services
	if len(l) != 1 || l[0].Port != 8702 {
		r.t.Fatalf("%+v", l)
	}
	g := &guestSide{conns: make(chan net.Conn), over: make(chan struct{})}
	g.c = &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(context.Context, string, string) (net.Conn, error) {
		a, b := net.Pipe()
		g.conns <- b
		return a, nil
	}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l[0].Serve(ctx, g) }()
	r.t.Cleanup(func() { cancel(); _ = g.Close(); <-done })
	return g
}

func (g *guestSide) post(t *testing.T, path string) (int, string) {
	t.Helper()
	q, err := http.NewRequest(http.MethodPost, "http://192.168.127.1:8702"+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	q.Header.Set("Content-Type", "application/json")
	p, err := g.c.Do(q)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Body.Close()
	b, err := io.ReadAll(p.Body)
	if err != nil {
		t.Fatal(err)
	}
	return p.StatusCode, string(b)
}

// told is do with what the manager prints meanwhile.
func (r *rig) told(req Request) (Reply, string, error) {
	var said []string
	rep, err := r.m.Handle(context.Background(), &req, func(p string) { said = append(said, p) })
	return rep, strings.Join(said, "\n"), err
}

// asks reports whether the session may look up a name.
func (r *rig) asks(session, name string) bool {
	r.t.Helper()
	return r.sess(session).policy.AllowQuery(name, 1)
}

func placeholderIn(env []string) bool {
	return slices.Contains(env, "ANTHROPIC_AUTH_TOKEN="+cred.Placeholder) && slices.Contains(env, "ANTHROPIC_BASE_URL=http://192.168.127.1:8702")
}

// TestCredentialOfASession: a session with a credential reaches its provider only through the
// endpoint, also after a stop and a start and after the manager's end (REQ-SBX-019).
func TestCredentialOfASession(t *testing.T) {
	r := newRig(t)
	r.h.creds.set("work", aKey)
	_, said, err := r.told(Request{Op: OpRun, Name: "s", Kept: true, Dir: r.project, Allow: []string{"other.example"}, Credentials: []string{"work"}})
	if err != nil || !strings.Contains(said, "attached credentials: work (anthropic); up to 1000 model requests until it stops") {
		t.Fatalf("%v %q", err, said)
	}
	closed := func() {
		t.Helper()
		for _, n := range []string{provider, "x." + provider, strings.ToUpper(provider), provider + "."} {
			if r.asks("s", n) {
				t.Errorf("the session may look up %s", n)
			}
		}
		if !r.asks("s", "other.example") || !r.asks("s", "github.com") {
			t.Error("the rest of the list is gone")
		}
		if code, body := r.guestSide("s").post(t, "/v1/files"); code != 404 || !strings.Contains(body, "hyperbutler: POST /v1/files is not available") {
			t.Errorf("%d %s", code, body)
		}
	}
	closed()
	rep := r.must(Request{Op: OpBlocked, Name: "s"})
	if !slices.Contains(rep.Blocked, Blocked{Name: "POST /v1/files", Kind: egress.KindCredentialPath, Count: 1}) {
		t.Errorf("%+v", rep.Blocked)
	}
	for _, e := range []string{provider, provider + ":8443", "*.anthropic.com", "x." + provider, "*." + provider, "lan:" + provider} {
		_, err := r.do(Request{Op: OpAllow, Name: "s", Allow: []string{"fine.example", e}})
		if err == nil || err.Error() != provider+" is reached only through the credential work in this session" {
			t.Errorf("allow %s: %v", e, err)
		}
	}
	if r.asks("s", "fine.example") {
		t.Error("a refused command allowed a part")
	}
	if l := r.must(Request{Op: OpList}).Sessions; !slices.Equal(l[0].Credentials, []string{"work"}) {
		t.Errorf("%+v", l)
	}
	for _, req := range []Request{{Credentials: []string{"work"}}, {NoCredentials: true}, {CredentialRequests: new(int64)}} {
		req.Op, req.Name = OpStart, "s"
		if _, err := r.do(req); err == nil || !strings.Contains(err.Error(), `stop it first, then "hyperbutler sandbox start --credential NAME s"`) {
			t.Errorf("while it runs: %v", err)
		}
	}
	r.must(Request{Op: OpStart, Name: "s"}) // it runs already, and nothing was asked

	r.must(Request{Op: OpStop, Name: "s"})
	for range 2 {
		if _, err := r.do(Request{Op: OpAllow, Name: "s", Allow: []string{"*.anthropic.com"}}); err == nil || !strings.Contains(err.Error(), "only through the credential work") {
			t.Errorf("allow while it is stopped: %v", err)
		}
		r.m.Close()
		r.reload()
	}
	if _, said, err = r.told(Request{Op: OpStart, Name: "s"}); err != nil || !strings.Contains(said, "attached credentials: work") {
		t.Fatalf("%v %q", err, said)
	}
	closed()

	// Without it in the store the session does not start, and never quietly without it.
	r.must(Request{Op: OpStop, Name: "s"})
	r.h.creds.set("work", "")
	boots := r.h.boots
	if _, err := r.do(Request{Op: OpStart, Name: "s"}); err == nil || !strings.Contains(err.Error(), "--no-credential s") || r.h.boots != boots {
		t.Fatalf("%v", err)
	}
	r.must(Request{Op: OpStart, Name: "s", NoCredentials: true})
	if v := r.vm("s"); len(v.request.Services) != 0 || !r.asks("s", provider) {
		t.Error("the credential is still there")
	}
	r.must(Request{Op: OpStop, Name: "s"})
	r.must(Request{Op: OpStart, Name: "s"}) // for good
}

// TestCredentialAddedLater: an entry that the session has from before is left out, and said.
func TestCredentialAddedLater(t *testing.T) {
	r := newRig(t)
	r.h.creds.set("work", aKey)
	r.must(Request{Op: OpRun, Name: "s", Kept: true, Dir: r.project, Mode: "locked", Allow: []string{"*.anthropic.com", "other.example"}})
	if !r.asks("s", provider) {
		t.Fatal("not allowed without a credential")
	}
	r.must(Request{Op: OpStop, Name: "s"})
	five := int64(5)
	_, said, err := r.told(Request{Op: OpStart, Name: "s", Credentials: []string{"work"}, CredentialRequests: &five})
	if err != nil || !strings.Contains(said, "not allowed while the credential is attached: *.anthropic.com") || !strings.Contains(said, "up to 5 model") {
		t.Fatalf("%v %q", err, said)
	}
	if r.asks("s", provider) || r.asks("s", "console.anthropic.com") || !r.asks("s", "other.example") {
		t.Error("the wrong names are allowed")
	}
	// The limit stays the session's, and goes with the credential.
	r.must(Request{Op: OpStop, Name: "s"})
	if _, said, err = r.told(Request{Op: OpStart, Name: "s"}); err != nil || !strings.Contains(said, "up to 5 model") {
		t.Fatalf("%v %q", err, said)
	}
	r.must(Request{Op: OpStop, Name: "s"})
	if _, said, err = r.told(Request{Op: OpStart, Name: "s", CredentialRequests: new(int64)}); err != nil || !strings.Contains(said, "no limit on requests") {
		t.Fatalf("%v %q", err, said)
	}
	r.must(Request{Op: OpStop, Name: "s"})
	r.must(Request{Op: OpStart, Name: "s", NoCredentials: true})
	if !r.asks("s", provider) {
		t.Error("the entry from before did not come back")
	}
}

func TestCredentialRefused(t *testing.T) {
	r := newRig(t)
	r.h.creds.set("work", aKey)
	r.h.creds.set("other", aKey+"x")
	less := int64(-1)
	for name, tc := range map[string]struct {
		req  Request
		want string
	}{
		"open":            {Request{Mode: "open", Credentials: []string{"work"}}, openText},
		"unknown":         {Request{Credentials: []string{"no-such"}}, `no credential named no-such; "hyperbutler sandbox credential ls" shows them`},
		"two of one":      {Request{Credentials: []string{"work", "other"}}, "work and other are both for anthropic; a session takes one"},
		"allow":           {Request{Credentials: []string{"work"}, Allow: []string{"*.anthropic.com"}}, provider + " is reached only through the credential work in this session"},
		"variable":        {Request{Credentials: []string{"work"}, Env: []string{"ANTHROPIC_BASE_URL=x"}}, "ANTHROPIC_BASE_URL is set by the credential work; leave out --env ANTHROPIC_BASE_URL"},
		"key in command":  {Request{Credentials: []string{"work"}, Argv: []string{"agent", "--key=" + aKey}}, "has the key of the credential work in it"},
		"key in variable": {Request{Credentials: []string{"work"}, Env: []string{"X=a" + aKey}}, "has the key of the credential work in it"},
		"negative":        {Request{Credentials: []string{"work"}, CredentialRequests: &less}, "--credential-requests takes 0"},
		"limit alone":     {Request{CredentialRequests: new(int64)}, limitText},
		"proxy":           {Request{Credentials: []string{"work"}, Proxy: "http://user:hunter2@bad host:1"}, "the proxy for https"},
		"proxy, exempt":   {Request{Credentials: []string{"work"}, Proxy: "http://user:hunter2@bad host:1", NoProxy: "*"}, "the proxy for https"},
		"proxy scheme":    {Request{Credentials: []string{"work"}, Proxy: "ftp://user:hunter2@proxy.example:1"}, "the proxy for https"},
	} {
		for _, op := range []Op{OpRun, OpTaskRun} {
			req := tc.req
			req.Op, req.Dir, req.Name, req.Kept = op, r.project, "s", true
			if op == OpTaskRun && req.Argv == nil {
				req.Argv = []string{"agent"}
			}
			_, err := r.do(req)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), aKey) || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("%s, %s: %v", name, op, err)
			}
		}
	}
	if r.h.boots != 0 || len(r.h.disks) != 0 || len(r.must(Request{Op: OpList}).Sessions) != 0 {
		t.Errorf("%d VMs, %d disks", r.h.boots, len(r.h.disks))
	}
}

// TestCredentialVariables: every terminal and task gets the placeholder and not the key, and the
// record has the user's variables alone.
func TestCredentialVariables(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		r.h.creds.set("work", aKey)
		r.h.program = func(p *fakeProcess) int32 { p.sleep(time.Minute); return 0 }
		many := func(n int) []string {
			var l []string
			for i := range n {
				l = append(l, fmt.Sprintf("V%d=x", i))
			}
			return l
		}
		left := task.MaxEnv - 3
		run := Request{Op: OpTaskRun, Name: "s", Dir: r.project, Argv: []string{"agent"}, Credentials: []string{"work"}, Env: many(left + 1)}
		if _, err := r.do(run); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%d are left", left)) {
			t.Fatal(err)
		}
		run.Env = many(left)
		rep := r.must(run)
		if len(rep.Task.EnvNames) != left {
			t.Errorf("%d names in the record", len(rep.Task.EnvNames))
		}
		c, _, err := r.m.Term(t.Context(), &Request{Op: OpTerm, Name: "s", Env: []string{"MINE=1"}})
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
		if _, _, err := r.m.Term(t.Context(), &Request{Op: OpTerm, Name: "s", Env: many(ctl.MaxEnv - 2)}); err == nil {
			t.Error("a terminal took too many variables")
		}
		if _, _, err := r.m.Term(t.Context(), &Request{Op: OpTerm, Name: "s", Argv: []string{aKey}}); err == nil || strings.Contains(err.Error(), aKey) {
			t.Errorf("%v", err)
		}
		time.Sleep(time.Second)
		sent := r.vm("s").seen().started
		if len(sent) != 2 {
			t.Fatalf("%d terminals", len(sent))
		}
		for _, s := range sent {
			if !placeholderIn(s.Env) || strings.Contains(fmt.Sprint(s), aKey) {
				t.Errorf("%+v", s)
			}
		}
	})
}

// TestCredentialInTheRecord: a task's record has what was asked while it ran, next to everything
// since the session was started (REQ-SBX-022).
func TestCredentialInTheRecord(t *testing.T) {
	taskTest(t, func(t *testing.T, r *rig) {
		r.h.creds.set("work", aKey)
		r.must(Request{Op: OpRun, Name: "s", Kept: true, Dir: r.project, Credentials: []string{"work"}})
		g := r.guestSide("s")
		ask := func(n int) {
			for range n {
				if code, _ := g.post(t, "/v1/files"); code != 404 {
					t.Errorf("status %d", code)
				}
			}
		}
		check := func(n int, task, all uint64) {
			t.Helper()
			f := r.facts("s", n)
			if len(f.Credentials) != 1 {
				t.Fatalf("%+v", f)
			}
			c := f.Credentials[0]
			if c.Session.Name != "work" || c.Session.Host != provider || len(c.Task.Refused) != 1 || c.Task.Refused[0].Count != task || c.Session.Refused[0].Count != all {
				t.Errorf("task %d: %+v", n, c)
			}
		}
		ask(1)
		r.start("s", func(p *fakeProcess) int32 { p.sleep(time.Second); ask(2); p.sleep(time.Minute); return 0 })
		time.Sleep(10 * time.Second)
		check(1, 2, 3)
		r.wait("s")
		ask(4)
		check(1, 2, 3) // the task has ended
		r.start("s", func(p *fakeProcess) int32 { ask(1); return 0 })
		r.wait("s")
		check(2, 1, 8)
		r.must(Request{Op: OpStop, Name: "s"})
		r.m.Close()
		r.reload()
		check(1, 2, 3)
		check(2, 1, 8)
		r.must(Request{Op: OpStart, Name: "s", NoCredentials: true})
		r.start("s", func(*fakeProcess) int32 { return 0 })
		r.wait("s")
		if f := r.facts("s", 3); len(f.Credentials) != 0 {
			t.Errorf("%+v", f.Credentials)
		}
	})
}

// TestCredentialLimitAndProxy: requests go through the proxy that the command sent, and the limit
// holds across tasks until the session is started again (REQ-SBX-020).
func TestCredentialLimitAndProxy(t *testing.T) {
	asked := make(chan string, 10)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		asked <- q.Method + " " + q.Host
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer proxy.Close()
	r := newRig(t)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1") // the manager's own is never used
	r.h.creds.set("work", aKey)
	two := int64(2)
	r.must(Request{Op: OpRun, Name: "s", Kept: true, Dir: r.project, Credentials: []string{"work"}, CredentialRequests: &two, Proxy: proxy.URL})
	for range 2 {
		g := r.guestSide("s")
		for i := range 3 {
			code, body := g.post(t, "/v1/messages")
			if i < 2 && (code != 502 || !strings.Contains(body, "cannot reach "+provider+" from the host: proxy refused")) || i == 2 && (code != 403 || !strings.Contains(body, "has used its 2 model requests")) {
				t.Errorf("request %d: %d %s", i, code, body)
			}
			if i < 2 {
				if a := <-asked; a != "CONNECT "+provider+":443" {
					t.Error(a)
				}
			}
		}
		if len(asked) != 0 {
			t.Error("a request over the limit was sent")
		}
		r.must(Request{Op: OpStop, Name: "s"})
		r.must(Request{Op: OpStart, Name: "s", Proxy: proxy.URL})
	}
	b, err := os.ReadFile(filepath.Join(r.state, "s.json"))
	if err != nil || strings.Contains(string(b), proxy.URL) {
		t.Errorf("%s %v", b, err)
	}
}

// TestCredentialRecordForOldManagers: one that does not know credentials refuses the session's
// mode, as it would start it with the provider open (REQ-SBX-024).
func TestCredentialRecordForOldManagers(t *testing.T) {
	r := newRig(t)
	r.h.creds.set("work", aKey)
	r.must(Request{Op: OpRun, Name: "s", Kept: true, Dir: r.project, Credentials: []string{"work"}})
	r.must(Request{Op: OpRun, Name: "plain", Kept: true, Dir: r.project})
	b, err := os.ReadFile(filepath.Join(r.state, "s.json"))
	if err != nil || !strings.Contains(string(b), `"mode":"dev+credential"`) || strings.Contains(string(b), aKey) {
		t.Fatalf("%s %v", b, err)
	}
	if _, err := egress.ParseMode("dev+credential"); err == nil {
		t.Error("the mode check of v0.4 takes it")
	}
	if rec, err := ParseRecord(b); err != nil || rec.Mode != "dev" {
		t.Errorf("%+v %v", rec, err)
	}
	for _, change := range [][2]string{
		{`"dev+credential"`, `"dev"`}, {`["work"]`, `["Work\u001b"]`}, {`"credentialRequests":1000`, `"credentialRequests":-1`},
	} {
		if !strings.Contains(string(b), change[0]) {
			t.Fatalf("%s is not in %s", change[0], b)
		}
		if _, err := ParseRecord([]byte(strings.Replace(string(b), change[0], change[1], 1))); err == nil {
			t.Errorf("%s for %s is taken", change[1], change[0])
		}
	}
	// v0.4 can save the record, for an allow of a stopped session, and drops what it does not know.
	r.m.Close()
	lost := strings.NewReplacer(`"credentials":["work"],`, ``, `"credentialRequests":1000,`, ``).Replace(string(b))
	if lost == string(b) || strings.Contains(lost, "credentialR") {
		t.Fatal(lost)
	}
	if err := os.WriteFile(filepath.Join(r.state, "s.json"), []byte(lost), 0o600); err != nil {
		t.Fatal(err)
	}
	r.reload()
	if l := r.must(Request{Op: OpList}).Sessions; !slices.ContainsFunc(l, func(i Info) bool { return i.Name == "s" && i.CredentialsLost }) {
		t.Errorf("%+v", l)
	}
	boots := r.h.boots
	for range 2 {
		if _, err := r.do(Request{Op: OpStart, Name: "s"}); err == nil || !strings.Contains(err.Error(), "lost which credential") || r.h.boots != boots {
			t.Fatal(err)
		}
		r.must(Request{Op: OpAllow, Name: "s", Allow: []string{"more.example"}}) // saves it
		r.m.Close()
		r.reload()
	}
	r.must(Request{Op: OpStart, Name: "s", Credentials: []string{"work"}})
	if r.asks("s", provider) || r.sess("s").rec.CredentialRequests != DefaultCredentialRequests {
		t.Error("it is not as before")
	}
	r.must(Request{Op: OpStop, Name: "s"})
	r.must(Request{Op: OpStart, Name: "s"})
	if u, err := CredentialUsers(r.state); err != nil || len(u) != 1 || !slices.Equal(u["work"], []string{"s"}) {
		t.Errorf("%v %v", u, err)
	}
	if u, err := CredentialUsers(filepath.Join(r.state, "none")); err != nil || len(u) != 0 {
		t.Errorf("%v %v", u, err)
	}
}
