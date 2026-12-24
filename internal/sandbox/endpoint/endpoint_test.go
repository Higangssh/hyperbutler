package endpoint

import (
	"bufio"
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
)

// want checks an answer of hyperbutler's own.
func want(t *testing.T, out string, status, code int, text string) {
	t.Helper()
	if status != code || !strings.Contains(out, `"type":"error"`) || !strings.Contains(strings.ReplaceAll(out, `\"`, `"`), "hyperbutler: "+text) {
		t.Errorf("want %d %q, got %q", code, text, out)
	}
}

func TestMessage(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("request-id", "req_1")
		w.Header().Set("Anthropic-Organization-Id", "org")
		w.Header().Set("Anthropic-Workspace-Id", "ws")
		w.Header().Set("Set-Cookie", "a=b")
		w.Header().Set("Alt-Svc", "h3")
		_, _ = w.Write(b)
	}, nil)
	const body = `{"model":"m","safeguards":{"a":1}}`
	out, code := r.ask("POST", "/v1/messages?beta=true&key=x", []string{
		"Authorization: Bearer " + cred.Placeholder, "Content-Type: application/json", "User-Agent: claude-cli/2",
		"anthropic-version: 2023-06-01", "anthropic-beta: a,dangerous-tool-use-2026-09-03", "x-claude-code-session-id: s", "x-stainless-os: Linux", "x-app: cli",
	}, body)
	if code != 200 || !strings.HasSuffix(out, "\r\n\r\n"+body) || !strings.Contains(out, "Request-Id: req_1") {
		t.Fatalf("%q", out)
	}
	for _, h := range []string{"Organization", "Workspace", "Cookie", "Alt-Svc"} {
		if strings.Contains(out, h) {
			t.Errorf("%s in %q", h, out)
		}
	}
	q := r.requests()[0]
	if q.Host != "api.anthropic.com" || q.RequestURI != "/v1/messages?beta=true" || q.Proto != "HTTP/1.1" || q.ContentLength != int64(len(body)) {
		t.Errorf("%s %s %s %d", q.Host, q.RequestURI, q.Proto, q.ContentLength)
	}
	for k, v := range map[string]string{
		"Authorization": "Bearer " + testKey, "User-Agent": "claude-cli/2", "Anthropic-Version": "2023-06-01", "Accept-Encoding": "identity",
		"Anthropic-Beta": "a,dangerous-tool-use-2026-09-03", "X-Claude-Code-Session-Id": "s", "X-Stainless-Os": "Linux", "Content-Type": "application/json",
	} {
		if len(q.Header[k]) != 1 || q.Header.Get(k) != v {
			t.Errorf("%s: %q", k, q.Header[k])
		}
		delete(q.Header, k)
	}
	delete(q.Header, "Content-Length")
	if len(q.Header) != 0 {
		t.Errorf("also sent: %v", q.Header)
	}
	u := r.use()
	if len(u.Requests) != 1 || u.Requests[0] != (cred.RequestCount{Path: "POST /v1/messages", Answer: "2xx", Count: 1}) || u.Sent != int64(len(body)) || u.Received != int64(len(body)) {
		t.Errorf("%+v", u)
	}
	if count(u.Dropped, "authorization") != 1 || count(u.Dropped, "x-app") != 1 || len(u.Dropped) != 2 || len(u.Refused) != 0 {
		t.Errorf("%+v", u)
	}
}

func TestTargets(t *testing.T) {
	r := newRig(t, echoOK, nil)
	for _, tc := range []struct {
		method, target, sent string
	}{
		{"POST", "/v1/messages", "/v1/messages"},
		{"POST", "/v1/messages?", "/v1/messages"},
		{"POST", "/v1/messages?beta=true", "/v1/messages?beta=true"},
		{"POST", "/v1/messages?beta=true&beta=true", "/v1/messages?beta=true"},
		{"POST", "/v1/messages?beta=false&access_token=x&b%65ta=true", "/v1/messages"},
		{"POST", "/v1/messages/count_tokens?beta=true", "/v1/messages/count_tokens?beta=true"},
		{"GET", "/v1/models?limit=5&after_id=m-1&before_id=a%2Fb&x=1", "/v1/models?limit=5&after_id=m-1"},
		{"GET", "/v1/messages", ""},
		{"POST", "/v1/models", ""},
		{"POST", "/v1/messages/", ""},
		{"POST", "//v1/messages", ""},
		{"POST", "/v1/./messages", ""},
		{"POST", "/v1/x/../messages", ""},
		{"POST", "/v1%2Fmessages", ""},
		{"POST", "/v1/messages;a=b", ""},
		{"POST", "/v1/messages#x", ""},
		{"POST", `/v1\messages`, ""},
		{"POST", "/V1/messages", ""},
		{"POST", "/v1/messages/batches", ""},
		{"GET", "/v1/files", ""},
		{"POST", "https://api.anthropic.com/v1/messages", ""},
		{"POST", "http://" + r.addr + "/v1/messages", ""},
		{"POST", "http://evil.example/v1/messages", ""},
		{"post", "/v1/messages", ""},
		{"OPTIONS", "*", ""},
		{"CONNECT", "api.anthropic.com:443", ""},
		{"DELETE", "/v1/models", ""},
	} {
		before := len(r.requests())
		out, code := r.ask(tc.method, tc.target, nil, "")
		got := r.requests()[before:]
		if tc.sent == "" {
			if len(got) != 0 || code < 400 || code >= 500 {
				t.Errorf("%s %s: %d, sent %d: %q", tc.method, tc.target, code, len(got), out)
			}
			continue
		}
		if code != 200 || len(got) != 1 || got[0].RequestURI != tc.sent || got[0].Method != tc.method {
			t.Errorf("%s %s: %d, %v", tc.method, tc.target, code, got)
		}
	}
	out, code := r.ask("POST", "/v1/files?secret=1", nil, "{}")
	want(t, out, code, 404, "POST /v1/files is not available through a sandbox credential")
	if !strings.Contains(out, "X-Should-Retry: false") || strings.Contains(out, "secret") {
		t.Errorf("%q", out)
	}
	if n := len(r.refused); n == 0 || r.refused[n-1] != "POST /v1/files" {
		t.Errorf("refused: %q", r.refused)
	}
	n := count(r.use().Refused, "path")
	if _, code := r.ask("HEAD", "/api/hello", nil, ""); code != 404 || count(r.use().Refused, "path") != n {
		t.Errorf("the probe of Claude Code: %d", code)
	}
}

// Every way to give a credential or an account, alone, twice, in odd case and named in Connection.
func TestOneCredential(t *testing.T) {
	r := newRig(t, echoOK, nil)
	r.store.set(func(s *store) { s.e.Workspace = "wrkspc_mine" })
	names := []string{
		"Authorization", "x-api-key", "api-key", "x-goog-api-key", "Cookie", "Proxy-Authorization", "anthropic-workspace-id", "anthropic_workspace_id",
		"anthropic-workspace_id", "anthropic-organization-id", "OpenAI-Organization", "OpenAI-Project", "x-goog-user-project", "X-HTTP-Method-Override",
		"Forwarded", "X-Forwarded-Host", "X-Forwarded-For", "Range", "TE", "Upgrade",
	}
	for _, n := range names {
		for _, head := range [][]string{
			{n + ": evil"},
			{n + ": evil", n + ": evil2"},
			{strings.ToUpper(n) + ": evil", strings.ToLower(n) + ": evil"},
			{n + ": evil", "Connection: " + n},
			{n + ": evil", "Connection: authorization, x-api-key, anthropic-workspace-id"},
		} {
			before := len(r.requests())
			if out, code := r.ask("POST", "/v1/messages", head, "{}"); code != 200 {
				t.Fatalf("%q: %q", head, out)
			}
			q := r.requests()[before]
			if a := q.Header["Authorization"]; len(a) != 1 || a[0] != "Bearer "+testKey {
				t.Errorf("%q: Authorization %q", head, a)
			}
			if a := q.Header["Anthropic-Workspace-Id"]; len(a) != 1 || a[0] != "wrkspc_mine" {
				t.Errorf("%q: workspace %q", head, a)
			}
			if s := fmt.Sprint(q.Header); strings.Contains(s, "evil") {
				t.Errorf("%q reached the provider: %s", head, s)
			}
		}
	}
	// A listed header that Connection names is this hop's own.
	before := len(r.requests())
	r.ask("POST", "/v1/messages", []string{"anthropic-beta: x", "Connection: Anthropic-Beta"}, "{}")
	if q := r.requests()[before]; q.Header["Anthropic-Beta"] != nil || q.Header["User-Agent"] != nil {
		t.Errorf("%v", q.Header)
	}
}

func TestDroppedNames(t *testing.T) {
	r := newRig(t, echoOK, nil)
	var head []string
	for i := range 40 {
		head = append(head, fmt.Sprintf("x-made-up-%d: v", i))
	}
	head = append(head, "x-"+strings.Repeat("l", 300)+": v")
	r.ask("POST", "/v1/messages", head, "{}")
	r.ask("POST", "/v1/messages", []string{"anthropic-workspace-id: theirs", "X-Forwarded-Host: a", "X-Forwarded-Proto: b"}, "{}")
	u := r.use()
	if count(u.Dropped, "anthropic-workspace-id") != 1 || count(u.Dropped, "x-forwarded-*") != 2 {
		t.Errorf("%+v", u.Dropped)
	}
	if len(u.Dropped) != maxDropped+2 || u.DroppedLeftOut != 41-maxDropped {
		t.Errorf("%d names, %d left out", len(u.Dropped), u.DroppedLeftOut)
	}
	for _, d := range u.Dropped {
		if len(d.Name) > maxShown+3 {
			t.Errorf("%q", d.Name)
		}
	}
}

func TestNoWebPages(t *testing.T) {
	r := newRig(t, echoOK, nil)
	for _, head := range [][]string{{"Origin: http://evil.example"}, {"Origin: null"}, {"Origin:"}} {
		out, code := r.ask("POST", "/v1/messages", head, "{}")
		want(t, out, code, 403, "this endpoint does not serve web pages")
	}
	for _, host := range []string{"evil.example", "localhost:8702", strings.Split(r.addr, ":")[0], ""} {
		out := r.raw("POST /v1/messages HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\nContent-Length: 2\r\n\r\n{}")
		want(t, out, 403, 403, "this endpoint does not serve web pages")
	}
	for _, head := range []string{"Host: " + r.addr + "\r\nHost: " + r.addr, "X: y"} {
		if out := r.raw("POST /v1/messages HTTP/1.1\r\n" + head + "\r\nConnection: close\r\nContent-Length: 2\r\n\r\n{}"); !strings.HasPrefix(out, "HTTP/1.1 400") {
			t.Errorf("%q: %q", head, out)
		}
	}
	out, code := r.ask("GET", "/v1/messages", []string{"Upgrade: websocket", "Sec-WebSocket-Key: x"}, "")
	want(t, out, code, 426, "WebSocket is not supported here; use HTTP")
	if !strings.Contains(out, "Upgrade: HTTP/1.1") {
		t.Errorf("%q", out)
	}
	if n := len(r.requests()); n != 0 {
		t.Errorf("%d requests reached the provider", n)
	}
	if u := r.use(); count(u.Refused, "web-page") != 7 || count(u.Refused, "websocket") != 1 {
		t.Errorf("%+v", u.Refused)
	}
}

// A provider that sends back all it got: the key is in no byte that the guest gets. ask checks it.
func TestEcho(t *testing.T) {
	mode := ""
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		_, _ = io.Copy(io.Discard, q.Body)
		h := w.Header()
		auth := q.Header.Get("Authorization")
		switch mode {
		case "headers":
			for _, n := range []string{"request-id", "Content-Type", "X-Echo", "anthropic-ratelimit-x", "retry-after"} {
				h.Set(n, auth)
			}
			h.Set("anthropic-ratelimit-"+testKey, "1")
			h.Set("x-should-retry", "true")
			_, _ = io.WriteString(w, "body")
		case "redirect":
			h.Set("Location", "https://evil.example/?k="+testKey)
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "trailer":
			h.Set("Trailer", "X-Key")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "body")
			h.Set("X-Key", testKey)
		case "gzip":
			h.Set("Content-Encoding", "gzip")
			_, _ = io.WriteString(w, testKey)
		case "401":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "invalid key "+testKey[:12]+"...")
		case "400":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"`+testKey+testKey+`"}`)
		}
	}, nil)
	set := func(m string) { mode = m }

	set("headers")
	out, code := r.message("{}")
	if code != 200 || !strings.HasSuffix(out, "\r\n\r\nbody") || !strings.Contains(out, "X-Should-Retry: true") {
		t.Errorf("%q", out)
	}
	if n := r.use().KeyFound; n != 5 {
		t.Errorf("the key was found %d times", n)
	}
	set("redirect")
	out, code = r.message("{}")
	want(t, out, code, 502, "api.anthropic.com sent an answer that is not passed on: redirect")
	if strings.Contains(out, "evil") {
		t.Errorf("%q", out)
	}
	set("trailer")
	if out, code = r.message("{}"); code != 200 || strings.Contains(out, "X-Key") {
		t.Errorf("%q", out)
	}
	set("gzip")
	out, code = r.message("{}")
	want(t, out, code, 502, "api.anthropic.com sent an answer that is not passed on: compressed")
	set("401")
	out, code = r.message("{}")
	want(t, out, code, 401, `Anthropic refused the credential work; replace it on the host with "hyperbutler sandbox credential add work --replace"`)
	if strings.Contains(out, testKey[:12]) || !strings.Contains(out, "authentication_error") {
		t.Errorf("%q", out)
	}
	set("400")
	if out, code = r.message("{}"); code != 400 || !strings.HasSuffix(out, `{"error":"`+strings.Repeat("*", 2*len(testKey))+`"}`) {
		t.Errorf("%q", out)
	}
}

// The body with the key, cut at every place.
func TestEchoCut(t *testing.T) {
	full := "data: a" + testKey + "b\n\n"
	cut := 0
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		_, _ = io.Copy(io.Discard, q.Body)
		_, _ = io.WriteString(w, full[:cut])
		_ = http.NewResponseController(w).Flush()
		time.Sleep(2 * time.Millisecond)
		_, _ = io.WriteString(w, full[cut:])
	}, nil)
	for cut = range len(full) + 1 {
		out, code := r.message("{}")
		if code != 200 || !strings.Contains(out, "*") {
			t.Fatalf("%d: %q", cut, out)
		}
	}
}

// Each event arrives before the provider sends the next one, also where one ends like the key
// begins, and without the key the answer is the same to the byte.
func TestStream(t *testing.T) {
	next := make(chan struct{})
	events := []string{"data: 1\n\n", "data: " + testKey[:10] + "\n\n", "data: s\n\n", ": \n\n", "data: end\n\n"}
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		_, _ = io.Copy(io.Discard, q.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			_, _ = io.WriteString(w, e)
			_ = http.NewResponseController(w).Flush()
			select {
			case <-next:
			case <-q.Context().Done():
				return
			}
		}
	}, nil)
	res, err := http.Post("http://"+r.addr+"/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	defer http.DefaultClient.CloseIdleConnections()
	if res.Header.Get("Content-Type") != "text/event-stream" {
		t.Errorf("%v", res.Header)
	}
	br := bufio.NewReader(res.Body)
	for _, e := range events {
		got := make([]byte, len(e))
		if _, err := io.ReadFull(br, got); err != nil || string(got) != e {
			t.Fatalf("%q, %v; want %q", got, err, e)
		}
		next <- struct{}{}
	}
	if b, err := io.ReadAll(br); err != nil || len(b) != 0 {
		t.Fatalf("%q %v", b, err)
	}
}

func TestBodiesUnchanged(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex() // the answer starts before the request is whole
		_, _ = io.Copy(w, q.Body)
	}, nil)
	defer http.DefaultClient.CloseIdleConnections()
	src := rand.NewChaCha8([32]byte{1})
	for _, n := range []int{0, 1, 32 << 10, 3<<20 + 7} {
		b := make([]byte, n)
		_, _ = src.Read(b)
		for _, chunked := range []bool{false, true} {
			var body io.Reader = bytes.NewReader(b)
			if chunked {
				body = struct{ io.Reader }{body}
			}
			res, err := http.Post("http://"+r.addr+"/v1/messages", "application/octet-stream", body)
			if err != nil {
				t.Fatal(n, err)
			}
			got, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil || !bytes.Equal(got, b) {
				t.Errorf("%d bytes, chunked %v: %d came back, %v", n, chunked, len(got), err)
			}
		}
	}
}

func TestStoreChanges(t *testing.T) {
	r := newRig(t, echoOK, nil)
	if _, code := r.message("{}"); code != 200 {
		t.Fatal(code)
	}
	r.store.set(func(s *store) { s.err = cred.ErrNotFound })
	out, code := r.message("{}")
	want(t, out, code, 403, `the credential work was removed on the host; add it again with "hyperbutler sandbox credential add"`)
	r.store.set(func(s *store) { s.err = errors.New("detail") })
	out, code = r.message("{}")
	want(t, out, code, 503, "cannot read the credential work from Windows Credential Manager")
	if strings.Contains(out, "detail") || strings.Contains(out, "X-Should-Retry") {
		t.Errorf("%q", out)
	}
	r.store.set(func(s *store) { s.err, s.e.Provider = nil, "other" })
	if _, code = r.message("{}"); code != 403 {
		t.Error("a key for another provider went out")
	}
	r.store.set(func(s *store) { s.e.Provider, s.key = cred.Anthropic, testKey+"-new" })
	if _, code = r.message("{}"); code != 200 {
		t.Error(code)
	}
	q := r.requests()
	if len(q) != 2 || q[1].Header.Get("Authorization") != "Bearer "+testKey+"-new" {
		t.Errorf("%d requests", len(q))
	}
}

func TestBudget(t *testing.T) {
	r := newRig(t, echoOK, func(c *Config, _ *limits) { c.Budget = NewBudget(5) })
	var ok, refused atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			switch out, code := r.message("{}"); code {
			case 200:
				ok.Add(1)
			case 403:
				refused.Add(1)
				want(t, out, code, 403, "this session has used its 5 model requests; stop and start it on the host for more (--credential-requests)")
			default:
				t.Errorf("%q", out)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 5 || refused.Load() != 11 || len(r.requests()) != 5 {
		t.Errorf("%d passed, %d refused, %d arrived", ok.Load(), refused.Load(), len(r.requests()))
	}
	// Counting tokens and listing models cost nothing.
	if _, code := r.ask("POST", "/v1/messages/count_tokens", nil, "{}"); code != 200 {
		t.Error(code)
	}
	if _, code := r.ask("GET", "/v1/models", nil, ""); code != 200 {
		t.Error(code)
	}
	free := NewBudget(0)
	for range 3000 {
		if !free.take() {
			t.Fatal("0 is a limit")
		}
	}
}

func TestBusy(t *testing.T) {
	in, out := make(chan struct{}), make(chan struct{})
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) { in <- struct{}{}; <-out; echoOK(w, q) }, func(_ *Config, l *limits) { l.requests = 2 })
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, code := r.message("{}"); code != 200 {
				t.Error(code)
			}
		})
		<-in
	}
	text, code := r.message("{}")
	want(t, text, code, 429, "2 requests are already running")
	if !strings.Contains(text, "Retry-After: 1") || strings.Contains(text, "X-Should-Retry") {
		t.Errorf("%q", text)
	}
	close(out)
	wg.Wait()
	go func() { <-in }()
	if _, code := r.message("{}"); code != 200 {
		t.Error("no room after the others ended")
	}
}

func TestConnections(t *testing.T) {
	r := newRig(t, echoOK, func(_ *Config, l *limits) { l.conns = 2 })
	var held []net.Conn
	for range 2 {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
		_, _ = io.WriteString(c, "G")
	}
	for i := 0; len(r.e.conns) < 2 && i < 500; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if b, _ := io.ReadAll(c); len(b) != 0 {
		t.Errorf("%q", b)
	}
	_ = c.Close()
	for _, c := range held {
		_ = c.Close()
	}
	for i := 0; len(r.e.conns) > 0 && i < 500; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if _, code := r.message("{}"); code != 200 || count(r.use().Refused, "too-many-connections") != 1 {
		t.Errorf("%d %+v", code, r.use())
	}
}

func TestSizes(t *testing.T) {
	r := newRig(t, echoOK, func(_ *Config, l *limits) { l.body = 1 << 20 })
	big := strings.Repeat("x", 1<<20)
	if _, code := r.message(big); code != 200 {
		t.Error("the largest was refused")
	}
	out, code := r.message(big + "x")
	want(t, out, code, 413, "the request is larger than 1 MiB")
	if len(r.requests()) != 1 {
		t.Error("it went out")
	}
	// Without a length, only the reading shows it.
	out = r.raw("POST /v1/messages HTTP/1.1\r\nHost: " + r.addr + "\r\nTransfer-Encoding: chunked\r\n\r\n100001\r\n" + big + "x\r\n0\r\n\r\n")
	want(t, out, 413, 413, "the request is larger than 1 MiB")
	if out := r.raw("POST /v1/messages HTTP/1.1\r\nHost: " + r.addr + "\r\nx: " + strings.Repeat("h", 80<<10) + "\r\n\r\n"); !strings.HasPrefix(out, "HTTP/1.1 431") {
		t.Errorf("%.80q", out)
	}
}

func TestTimes(t *testing.T) {
	block := func(_ http.ResponseWriter, q *http.Request) {
		_, _ = io.Copy(io.Discard, q.Body)
		<-q.Context().Done()
	}
	r := newRig(t, block, func(_ *Config, l *limits) { l.first = 200 * time.Millisecond; l.upload = 200 * time.Millisecond })
	out, code := r.message("{}")
	want(t, out, code, 504, "api.anthropic.com did not answer in 0 minutes")
	out, code = r.ask("GET", "/v1/models", nil, "")
	want(t, out, code, 504, "api.anthropic.com did not answer in 0 minutes")
	// A guest that stops in the middle.
	if out := r.raw("POST /v1/messages HTTP/1.1\r\nHost: " + r.addr + "\r\nContent-Length: 100\r\n\r\n{"); out != "" {
		t.Errorf("%q", out)
	}

	r = newRig(t, func(w http.ResponseWriter, q *http.Request) {
		_, _ = io.Copy(io.Discard, q.Body)
		_, _ = io.WriteString(w, "data: 1\n\n")
		_ = http.NewResponseController(w).Flush()
		<-q.Context().Done()
	}, func(_ *Config, l *limits) { l.quiet = 200 * time.Millisecond })
	if out, _ := r.message("{}"); !strings.Contains(out, "data: 1") || strings.HasSuffix(out, "0\r\n\r\n") {
		t.Errorf("a part of an answer looks whole: %q", out)
	}
	r = newRig(t, block, func(_ *Config, l *limits) { l.total = 200 * time.Millisecond })
	out, code = r.message("{}")
	want(t, out, code, 504, "the request took longer than 0 minutes")
}

// A provider that reads a request on a used connection and hangs up gets no second one.
func TestPostOnce(t *testing.T) {
	var n atomic.Int32
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		if n.Add(1) == 1 {
			echoOK(w, q)
			return
		}
		_, _ = io.Copy(io.Discard, q.Body)
		panic(http.ErrAbortHandler)
	}, nil)
	head := []string{"Idempotency-Key: a"}
	if _, code := r.ask("POST", "/v1/messages", head, "{}"); code != 200 {
		t.Fatal(code)
	}
	for i, body := range []string{"{}", ""} {
		out, code := r.ask("POST", "/v1/messages", head, body)
		want(t, out, code, 502, "cannot reach api.anthropic.com from the host: connection failed")
		if n.Load() != int32(i+2) {
			t.Fatalf("%q: the provider got %d", body, n.Load())
		}
	}
}

func TestFaults(t *testing.T) {
	for _, where := range []string{"request", "upload", "answer"} {
		t.Run(where, func(t *testing.T) {
			var on atomic.Bool
			on.Store(true)
			r := newRig(t, echoOK, nil)
			r.e.trip = func(at string) {
				if at == where && on.Load() {
					panic("a fault")
				}
			}
			out, code := r.message(`{"a":1}`)
			if where != "answer" {
				want(t, out, code, 502, "internal error")
			} else if strings.Contains(out, `"ok"`) {
				t.Errorf("%q", out)
			}
			if r.use().Faults == 0 || !strings.Contains(r.logs.String(), "a fault in the endpoint") {
				t.Errorf("%+v %s", r.use(), r.logs)
			}
			on.Store(false)
			if _, code := r.message("{}"); code != 200 {
				t.Error("the endpoint does not work any more")
			}
		})
	}
}

// The network is cut during an upload, before the answer's headers, and during a stream.
func TestCut(t *testing.T) {
	for _, when := range []string{"upload", "headers", "stream"} {
		t.Run(when, func(t *testing.T) {
			at, gone := make(chan struct{}), make(chan struct{})
			r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
				defer close(gone)
				one := make([]byte, 1)
				_, _ = io.ReadFull(q.Body, one)
				if when == "upload" {
					close(at)
					_, _ = io.Copy(io.Discard, q.Body)
					return
				}
				_, _ = io.Copy(io.Discard, q.Body)
				if when == "stream" {
					_, _ = io.WriteString(w, "data: 1\n\n")
					_ = http.NewResponseController(w).Flush()
				}
				close(at)
				<-q.Context().Done()
			}, nil)
			c, err := net.Dial("tcp", r.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			n := "2"
			if when == "upload" {
				n = "1000"
			}
			_, _ = io.WriteString(c, "POST /v1/messages HTTP/1.1\r\nHost: "+r.addr+"\r\nContent-Length: "+n+"\r\n\r\n{}")
			<-at
			r.end()
			select {
			case <-gone:
			case <-time.After(5 * time.Second):
				t.Error("the request at the provider goes on")
			}
		})
	}
}

// A guest that hangs up ends its request at the provider.
func TestGuestLeaves(t *testing.T) {
	at, gone := make(chan struct{}), make(chan struct{})
	r := newRig(t, func(_ http.ResponseWriter, q *http.Request) {
		_, _ = io.Copy(io.Discard, q.Body)
		close(at)
		<-q.Context().Done()
		close(gone)
	}, nil)
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "POST /v1/messages HTTP/1.1\r\nHost: "+r.addr+"\r\nContent-Length: 2\r\n\r\n{}")
	<-at
	_ = c.Close()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("the request at the provider goes on")
	}
}

// A provider that answers before it has the whole request.
func TestEarlyAnswer(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, q *http.Request) {
		c := http.NewResponseController(w)
		_ = c.EnableFullDuplex()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "no")
		_ = c.Flush()
		_, _ = io.Copy(io.Discard, q.Body)
	}, nil)
	for _, n := range []int{100 << 10, 8 << 20} {
		if out, _ := r.message(strings.Repeat("x", n)); !strings.HasPrefix(out, "HTTP/1.1 400") || !strings.Contains(out, "no") {
			t.Errorf("%d bytes: %.200q", n, out)
		}
	}
	if _, code := r.message("{}"); code != 400 {
		t.Error(code)
	}
}

func TestNotReached(t *testing.T) {
	const secret = "proxy-password"
	refusing, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer refusing.Close()
	go func() {
		for {
			c, err := refusing.Accept()
			if err != nil {
				return
			}
			_, _ = http.ReadRequest(bufio.NewReader(c))
			_, _ = io.WriteString(c, "HTTP/1.1 407 "+secret+"\r\nContent-Length: 0\r\n\r\n")
			_ = c.Close()
		}
	}()
	for _, tc := range []struct {
		name, text string
		mod        func(*Config, *limits)
		dial       bool
	}{
		{"certificate", "certificate not trusted", func(c *Config, _ *limits) { c.Roots = x509.NewCertPool() }, false},
		{"proxy", "proxy refused", func(c *Config, _ *limits) {
			c.Proxy = func(*url.URL) (*url.URL, error) {
				return url.Parse("http://u:" + secret + "@" + refusing.Addr().String())
			}
		}, false},
		{"name", "name not found", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, echoOK, tc.mod)
			if tc.dial {
				r.e.up.DialContext = failingDial
			}
			out, code := r.message("{}")
			want(t, out, code, 502, "cannot reach api.anthropic.com from the host: "+tc.text)
			if s := out + r.logs.String() + fmt.Sprint(r.use()); strings.Contains(s, secret) {
				t.Errorf("the proxy's password is in %q", s)
			}
			if len(r.requests()) != 0 {
				t.Error("the provider got it")
			}
		})
	}
}

func TestNew(t *testing.T) {
	read := func(string) (cred.Entry, string, error) { return cred.Entry{}, "", cred.ErrNotFound }
	b := NewBudget(1)
	one := Credential{"a", cred.Anthropic}
	if _, err := New(Config{Credentials: []Credential{one, {"b", cred.Anthropic}}, Read: read, Budget: b}); err == nil || err.Error() != "a and b are both for anthropic; a session takes one" {
		t.Error(err)
	}
	if _, err := New(Config{Credentials: []Credential{{"a", "openai"}}, Read: read, Budget: b}); err == nil {
		t.Error("an unknown provider passes")
	}
	e, err := New(Config{Credentials: []Credential{one}, Read: read, Budget: b})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(e.Env("192.168.127.1"), " "); got != "ANTHROPIC_AUTH_TOKEN=hyperbutler-placeholder ANTHROPIC_BASE_URL=http://192.168.127.1:8702 ANTHROPIC_API_BASE=http://192.168.127.1:8702" {
		t.Error(got)
	}
	if s := e.Services(); len(s) != 1 || s[0].Port != 8702 {
		t.Errorf("%+v", s)
	}
}

func TestSince(t *testing.T) {
	r := newRig(t, echoOK, nil)
	r.message("{}")
	before := r.use()
	r.message("{}")
	r.ask("GET", "/v1/models", nil, "")
	r.ask("GET", "/x", nil, "")
	d := r.use().Since(before)
	if len(d.Requests) != 2 || d.Requests[1].Count != 1 || d.Sent != 2 || len(d.Refused) != 1 || len(d.Dropped) != 1 {
		t.Errorf("%+v", d)
	}
}
