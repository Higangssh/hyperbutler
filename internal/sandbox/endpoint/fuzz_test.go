package endpoint

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
)

// Whatever passes is one entry of the table, and only its own parameters are sent.
func FuzzTarget(f *testing.F) {
	for _, s := range []string{
		"/v1/messages?beta=true", "/v1/messages/count_tokens", "/v1/models?limit=1&after_id=a&before_id=b", "/v1/models?limit=1&limit=2",
		"/v1%2Fmessages", "/v1/./messages", "/v1/messages/../files", "https://api.anthropic.com/v1/messages", "http://evil/v1/messages",
		"/v1/messages?beta=true#x", "/v1/messages?beta=true%0d%0aX:y", "//v1/messages", "*", "", "/v1/messages?key=a&access_token=b", "/v1/models?after_id=a%26x=y",
	} {
		f.Add("POST", s)
		f.Add("GET", s)
	}
	f.Fuzz(func(t *testing.T, method, target string) {
		for _, p := range providers {
			r, query := p.find(method, target)
			path, _, _ := strings.Cut(target, "?")
			i := slices.IndexFunc(p.routes, func(x route) bool { return x.method == method && x.path == path })
			if (r != nil) != (i >= 0) {
				t.Fatalf("%q %q: %v", method, target, r)
			}
			if r == nil {
				if query != "" {
					t.Fatalf("a query without a route: %q", query)
				}
				continue
			}
			if r != &p.routes[i] {
				t.Fatalf("%q %q is %v", method, target, r)
			}
			seen := map[string]bool{}
			for pair := range strings.SplitSeq(query, "&") {
				if query == "" {
					break
				}
				k, v, ok := strings.Cut(pair, "=")
				if !ok || r.query[k] == nil || !r.query[k](v) || seen[k] || strings.ContainsAny(v, "%#&=?/ \r\n") {
					t.Fatalf("%q became %q", target, query)
				}
				seen[k] = true
			}
		}
	})
}

// The result holds only listed names, one credential and no line break.
func FuzzHeaders(f *testing.F) {
	f.Add("Authorization: a\r\nx-api-key: b\r\nanthropic-version: 1\r\nConnection: anthropic-version, authorization")
	f.Add("AUTHORIZATION: a\r\nauthorization: b\r\nanthropic-workspace-id: c\r\nanthropic_workspace_id: d\r\nanthropic-workspace_id: e")
	f.Add("x-forwarded-for: a\r\nx-stainless-os: b\r\nx-claude-code-: c\r\nanthropic-: d\r\nUser-Agent:")
	f.Fuzz(func(t *testing.T, raw string) {
		// As Go's server reads them.
		req, err := http.ReadRequest(newReader("POST / HTTP/1.1\r\nHost: h\r\n" + raw + "\r\n\r\n"))
		if err != nil {
			return
		}
		for _, p := range providers {
			drops := 0
			h := p.request(req.Header, func(name string, known bool) {
				if drops++; known && !slices.Contains(never, name) {
					t.Fatalf("%q is not one of never", name)
				}
			})
			for k := range h {
				low := strings.ToLower(k)
				if low == "user-agent" || low == "accept-encoding" {
					continue
				}
				if match(low, commonHeaders, p.headers) == "" || match(low, never) != "" || strings.Contains(low, "auth") && low != "authorization" && !strings.HasPrefix(low, "anthropic-") && !strings.HasPrefix(low, "x-") {
					t.Fatalf("%q passed", k)
				}
			}
			p.authorize(h, testKey, "wrkspc_1")
			var b bytes.Buffer
			if err := h.Write(&b); err != nil {
				t.Fatal(err)
			}
			keys, spaces := 0, 0
			for line := range strings.SplitSeq(strings.TrimSuffix(b.String(), "\r\n"), "\r\n") {
				name, value, ok := strings.Cut(line, ": ")
				switch name = strings.ToLower(name); {
				case !ok || strings.ContainsAny(value, "\r\n"):
					t.Fatalf("the line %q", line)
				case name == "authorization":
					if keys++; value != "Bearer "+testKey {
						t.Fatalf("authorization %q", value)
					}
				case name == "anthropic-workspace-id":
					if spaces++; value != "wrkspc_1" {
						t.Fatalf("workspace %q", value)
					}
				case match(name, never) != "" || strings.Contains(name, "_"):
					t.Fatalf("%q passed", name)
				}
			}
			if keys != 1 || spaces != 1 {
				t.Fatalf("%d credentials, %d workspaces", keys, spaces)
			}
		}
	})
}

// With the key anywhere and any cuts the output never has it, and without it nothing changes.
func FuzzMask(f *testing.F) {
	f.Add("sk-ant-test-0123456789", []byte("a sk-ant-test-0123456789sk-ant-test-0123456789 b sk-ant-"), []byte{3, 1, 9})
	f.Add("aaaaaaaaaaaaaaaaaaaa", []byte(strings.Repeat("a", 70)), []byte{1})
	f.Add("abababababababababab", []byte("ababababababababababab\n\nabab"), []byte{5, 0, 2})
	f.Fuzz(func(t *testing.T, key string, data []byte, cuts []byte) {
		if cred.CheckKey(key) != nil || len(data) > 1<<16 {
			return
		}
		m := newMask(key)
		var out []byte
		rest := data
		for i := 0; len(rest) > 0; i++ {
			n := len(rest)
			if len(cuts) > 0 {
				n = min(n, int(cuts[i%len(cuts)])+1)
			}
			out = append(out, m.next(bytes.Clone(rest[:n]))...)
			rest = rest[n:]
			if held := len(m.held); held >= len(key) || !strings.HasPrefix(key, string(m.held)) || len(out)+held != len(data)-len(rest) {
				t.Fatalf("%q is held back", m.held)
			}
		}
		out = append(out, m.rest()...)
		if bytes.Contains(out, []byte(key)) {
			t.Fatalf("the key is in %q", out)
		}
		if want := strings.ReplaceAll(string(data), key, strings.Repeat("*", len(key))); string(out) != want {
			t.Fatalf("%q became %q, want %q", data, out, want)
		}
	})
}

// Raw bytes in: no crash, the provider sees only its host, listed paths and the stored key, and
// the guest never sees that key.
func FuzzEndpoint(f *testing.F) {
	const host = "Host: HOST\r\n"
	for _, s := range []string{
		"POST /v1/messages HTTP/1.1\r\n" + host + "Content-Length: 2\r\n\r\n{}",
		"POST /v1/messages?beta=true HTTP/1.1\r\n" + host + "Transfer-Encoding: chunked\r\nx-api-key: a\r\n\r\n2\r\n{}\r\n0\r\nX: y\r\n\r\nGET /v1/models HTTP/1.1\r\n" + host + "\r\n",
		"POST http://evil/v1/messages HTTP/1.1\r\n" + host + "Content-Length: 0\r\n\r\n",
		"GET /v1/models?limit=1 HTTP/1.0\r\n" + host + "Connection: x, authorization\r\n\r\n",
		"POST /v1/messages HTTP/1.1\r\n" + host + "Content-Length: 5\r\nExpect: 100-continue\r\n\r\n{}",
		"POST /v1/messages HTTP/1.1\r\n" + host + host + "Content-Length: 2\r\nContent-Length: 3\r\n\r\n{}x",
		"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n",
		"GET / HTTP/1.1\r\n" + host + "Upgrade: websocket\r\nConnection: upgrade\r\n\r\n",
		"\x16\x03\x01\x00\x01",
	} {
		f.Add([]byte(s))
	}
	r := newRig(f, func(w http.ResponseWriter, q *http.Request) {
		body, _ := io.ReadAll(q.Body)
		for k, v := range q.Header {
			w.Header()["Anthropic-Ratelimit-"+k] = v
			for _, x := range v {
				w.Header().Add("Request-Id", x)
			}
		}
		_, _ = w.Write(body)
		_, _ = io.WriteString(w, q.Header.Get("Authorization"))
	}, func(c *Config, l *limits) {
		c.Budget = NewBudget(0)
		l.upload, l.headTime, l.idle, l.first = 30*time.Millisecond, 30*time.Millisecond, 10*time.Millisecond, 5*time.Second
	})
	f.Fuzz(func(t *testing.T, in []byte) {
		c := r.mem.dial()
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			_, _ = c.Write(bytes.ReplaceAll(in, []byte("HOST"), []byte(r.addr)))
		}()
		out, err := io.ReadAll(c)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("the endpoint does not end the connection")
		}
		_ = c.Close()
		<-sent
		if bytes.Contains(out, []byte(testKey)) {
			t.Fatalf("the guest got the key: %q", out)
		}
		r.mu.Lock()
		seen := r.seen
		r.seen, r.refused = nil, nil
		r.mu.Unlock()
		for _, q := range seen {
			rt, query := anthropic.find(q.Method, q.RequestURI)
			if q.Host != anthropic.host || rt == nil || query != q.URL.RawQuery {
				t.Fatalf("the provider got %s %s for %s", q.Method, q.RequestURI, q.Host)
			}
			if a := q.Header["Authorization"]; len(a) != 1 || a[0] != "Bearer "+testKey {
				t.Fatalf("the provider got the credential %q", a)
			}
			for k := range q.Header {
				if n := strings.ToLower(k); n != "authorization" && n != "accept-encoding" && n != "content-length" && match(n, commonHeaders, anthropic.headers) == "" {
					t.Fatalf("the provider got %q", k)
				}
			}
		}
		if n := r.use().Faults; n != 0 {
			t.Fatalf("%d faults", n)
		}
	})
}
