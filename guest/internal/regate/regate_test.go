package regate

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type ruleFunc func(string, uint16) bool

func (f ruleFunc) Allows(h string, p uint16) bool { return f(h, p) }

const why = `RegistryAllowList under HKLM\SOFTWARE\Policies\hyperbutler`

// startGate serves a gate with rules and returns it and its proxy URL.
func startGate(t *testing.T, rules ruleFunc) (*Gate, *url.URL) {
	t.Helper()
	g := New(rules, why, nil, t.Logf)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = g.Serve(ln); close(done) }()
	t.Cleanup(func() { _ = ln.Close(); <-done; g.SetUpstream(Upstream{}) })
	return g, &url.URL{Scheme: "http", Host: ln.Addr().String()}
}

// client is an HTTP client that uses proxy for everything, as dockerd does.
func client(t *testing.T, proxy *url.URL, srv *httptest.Server) *http.Client {
	t.Helper()
	tr := &http.Transport{Proxy: http.ProxyURL(proxy)}
	if srv != nil && srv.TLS != nil {
		tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

func registry(t *testing.T, withTLS bool) *httptest.Server {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "host=%s body=%d proxyauth=%q", r.Host, len(b), r.Header.Get("Proxy-Authorization"))
	})
	var s *httptest.Server
	if withTLS {
		s = httptest.NewTLSServer(h)
	} else {
		s = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s
}

func portOf(t *testing.T, raw string) uint16 {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return uint16(n)
}

func get(t *testing.T, c *http.Client, u string, body []byte) (int, string) {
	t.Helper()
	resp, err := c.Post(u, "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func TestAllowedDirect(t *testing.T) {
	for _, withTLS := range []bool{true, false} {
		srv := registry(t, withTLS)
		port := portOf(t, srv.URL)
		_, gate := startGate(t, func(h string, p uint16) bool { return h == "127.0.0.1" && p == port })
		code, b := get(t, client(t, gate, srv), srv.URL+"/v2/", bytes.Repeat([]byte("x"), 1<<20))
		if code != 200 || !strings.Contains(b, "host="+strings.SplitN(srv.URL, "//", 2)[1]+" body=1048576") {
			t.Errorf("tls=%v: %d %s", withTLS, code, b)
		}
	}
}

// getErr is the error of a GET that should fail.
func getErr(c *http.Client, u string) error {
	resp, err := c.Get(u)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

// A refused CONNECT is an error that names the host and the policy: dockerd passes the
// text on. Nothing is dialed.
func TestRefused(t *testing.T) {
	srv := registry(t, true)
	_, gate := startGate(t, func(string, uint16) bool { return false })
	err := getErr(client(t, gate, srv), srv.URL+"/v2/")
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:") || !strings.Contains(err.Error(), "is not allowed by your organization's policy ("+why+")") {
		t.Errorf("%v", err)
	}
	plain := registry(t, false)
	code, b := get(t, client(t, gate, nil), plain.URL+"/v2/", nil)
	if code != http.StatusForbidden || !strings.Contains(b, why) {
		t.Errorf("plain: %d %s", code, b)
	}
}

// raw sends req to the gate and returns what comes back.
func raw(t *testing.T, gate *url.URL, req string) string {
	t.Helper()
	c, err := net.Dial("tcp", gate.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(c)
	return string(b)
}

// The host that is checked is the host that is connected to, whatever else the request
// says.
func TestHostConfusion(t *testing.T) {
	srv := registry(t, false)
	addr := strings.TrimPrefix(srv.URL, "http://")
	port := portOf(t, srv.URL)
	var mu sync.Mutex
	var asked []string
	_, gate := startGate(t, func(h string, p uint16) bool {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, fmt.Sprintf("%s:%d", h, p))
		return h == "127.0.0.1" && p == port
	})
	// The Host header does not override the URL's host, in either direction.
	if got := raw(t, gate, "GET http://"+addr+"/ HTTP/1.1\r\nHost: evil.example\r\nConnection: close\r\n\r\n"); !strings.Contains(got, "host="+addr) {
		t.Errorf("allowed URL: %q", got)
	}
	if got := raw(t, gate, "GET http://evil.example/ HTTP/1.1\r\nHost: "+addr+"\r\nConnection: close\r\n\r\n"); !strings.HasPrefix(got, "HTTP/1.1 403") {
		t.Errorf("refused URL: %q", got)
	}
	if got := raw(t, gate, "CONNECT evil.example:443 HTTP/1.1\r\nHost: "+addr+"\r\n\r\n"); !strings.HasPrefix(got, "HTTP/1.1 403 evil.example:443 is not allowed") {
		t.Errorf("CONNECT: %q", got)
	}
	for _, req := range []string{
		"GET / HTTP/1.1\r\nHost: " + addr + "\r\nConnection: close\r\n\r\n",
		"GET https://" + addr + "/ HTTP/1.1\r\nHost: " + addr + "\r\nConnection: close\r\n\r\n",
		"GET http://u:p@" + addr + "/ HTTP/1.1\r\nHost: " + addr + "\r\nConnection: close\r\n\r\n",
		"CONNECT 127.0.0.1 HTTP/1.1\r\nHost: " + addr + "\r\n\r\n",
	} {
		if got := raw(t, gate, req); !strings.HasPrefix(got, "HTTP/1.1 400") {
			t.Errorf("%q: %q", req, got)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{fmt.Sprintf("127.0.0.1:%d", port), "evil.example:80", "evil.example:443"}
	if strings.Join(asked, " ") != strings.Join(want, " ") {
		t.Errorf("asked %v, want %v", asked, want)
	}
}

// corpProxy is a CONNECT proxy that records its requests and answers status; with
// "200 OK" it connects to target, whatever was asked.
func corpProxy(t *testing.T, status, target string) (addr string, got func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var reqs []string
	var wg sync.WaitGroup
	serve := func(c net.Conn) {
		defer wg.Done()
		defer func() { _ = c.Close() }()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		mu.Lock()
		reqs = append(reqs, req.Method+" "+req.Host+" "+req.Header.Get("Proxy-Authorization"))
		mu.Unlock()
		if status != "200 OK" {
			_, _ = io.WriteString(c, "HTTP/1.1 "+status+"\r\nContent-Length: 0\r\n\r\n")
			return
		}
		up, err := net.Dial("tcp", target)
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
		tunnel(c, br, up)
		_ = up.Close()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	return ln.Addr().String(), func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), reqs...) }
}

func TestChainsToTheCorporateProxy(t *testing.T) {
	srv := registry(t, true)
	target := strings.TrimPrefix(srv.URL, "https://")
	paddr, got := corpProxy(t, "200 OK", target)
	g, gate := startGate(t, func(h string, _ uint16) bool { return h == "example.com" })
	g.SetUpstream(Upstream{HTTPSProxy: "http://user:p%40ss@" + paddr})
	c := client(t, gate, srv)
	// The test server's certificate is for example.com.
	code, b := get(t, c, "https://example.com:8443/v2/", nil)
	if code != 200 || !strings.Contains(b, "host=example.com:8443") || !strings.Contains(b, `proxyauth=""`) {
		t.Errorf("%d %s", code, b)
	}
	want := "CONNECT example.com:8443 Basic " + base64.StdEncoding.EncodeToString([]byte("user:p@ss"))
	if r := got(); len(r) != 1 || r[0] != want {
		t.Errorf("the proxy got %q, want %q", r, want)
	}
	// The allow-list comes before the proxy.
	if err := getErr(c, "https://evil.example/v2/"); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("%v", err)
	}
	if r := got(); len(r) != 1 {
		t.Errorf("a refused host reached the proxy: %q", r)
	}
}

func TestProxyRefusal(t *testing.T) {
	paddr, _ := corpProxy(t, "407 Proxy Authentication Required", "")
	g, gate := startGate(t, func(string, uint16) bool { return true })
	g.SetUpstream(Upstream{HTTPSProxy: "http://user:secret@" + paddr})
	err := getErr(client(t, gate, nil), "https://reg.example/v2/")
	if err == nil || !strings.Contains(err.Error(), "the proxy answered 407 Proxy Authentication Required") || strings.Contains(err.Error(), "secret") {
		t.Errorf("%v", err)
	}
}

func TestNoProxy(t *testing.T) {
	srv := registry(t, true)
	port := portOf(t, srv.URL)
	paddr, got := corpProxy(t, "502 Bad Gateway", "")
	g, gate := startGate(t, func(_ string, p uint16) bool { return p == port })
	g.SetUpstream(Upstream{HTTPSProxy: "http://" + paddr, NoProxy: "127.0.0.1"})
	if code, _ := get(t, client(t, gate, srv), srv.URL, nil); code != 200 || len(got()) != 0 {
		t.Errorf("%d, the proxy got %q", code, got())
	}
}

// Data the proxy sends right behind its answer belongs to the tunnel.
func TestEarlyTunnelData(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = http.ReadRequest(bufio.NewReader(c))
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\nearly")
	}()
	g, gate := startGate(t, func(string, uint16) bool { return true })
	g.SetUpstream(Upstream{HTTPSProxy: "http://" + ln.Addr().String()})
	if got := raw(t, gate, "CONNECT reg.example:443 HTTP/1.1\r\nHost: reg.example:443\r\n\r\n"); !strings.HasSuffix(got, "\r\n\r\nearly") {
		t.Errorf("%q", got)
	}
	<-done
}

// Whatever a client sends, the gate connects to nothing the rules refuse.
func FuzzGateRequest(f *testing.F) {
	for _, s := range []string{
		"CONNECT evil.example:443 HTTP/1.1\r\nHost: ok.example:443\r\n\r\n",
		"CONNECT ok.example@evil.example:443 HTTP/1.1\r\nHost: a\r\n\r\n",
		"GET http://ok.example\\@evil.example/ HTTP/1.1\r\nHost: ok.example\r\n\r\n",
		"GET http://evil.example/ HTTP/1.1\r\nHost: ok.example\r\n\r\nGET http://b/ HTTP/1.1\r\nHost: b\r\n\r\n",
		"POST http://[::1%25eth0]:80/ HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
		"CONNECT a\x01b:443 HTTP/1.1\r\nHost: \r\n\r\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(b)))
		if err != nil {
			return
		}
		g := New(ruleFunc(func(string, uint16) bool { return false }), why, nil, func(string, ...any) {})
		rec := httptest.NewRecorder()
		c1, c2 := net.Pipe()
		out := make(chan []byte)
		go func() { b, _ := io.ReadAll(c2); out <- b }()
		g.ServeHTTP(&hijackRecorder{rec, c1}, req)
		_ = c1.Close()
		wire := <-out
		_ = c2.Close()
		if req.Method == http.MethodConnect {
			line, rest, ok := bytes.Cut(wire, []byte("\r\n"))
			if !ok || !bytes.HasPrefix(line, []byte("HTTP/1.1 403 ")) && !bytes.HasPrefix(line, []byte("HTTP/1.1 400 ")) ||
				string(rest) != "Content-Length: 0\r\nConnection: close\r\n\r\n" {
				t.Fatalf("answer %q", wire)
			}
			return
		}
		if rec.Code != 403 && rec.Code != 400 {
			t.Fatalf("code %d", rec.Code)
		}
	})
}

type hijackRecorder struct {
	*httptest.ResponseRecorder
	c net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.c, bufio.NewReadWriter(bufio.NewReader(h.c), bufio.NewWriter(h.c)), nil
}
