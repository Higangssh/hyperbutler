// Package regate is the guest's registry gate (ADR 0013, phase 2): the HTTP proxy that
// dockerd, and the containerd and BuildKit it runs, reach registries through when the
// machine's policy has a registry allow-list. It connects to allowed hosts only, directly
// or through the corporate proxy, and it never looks inside TLS: dockerd itself checks
// the registry's certificate, against a CA bundle the policy locks.
//
// Firewall rules (guest/cmd/hyperbutlerd) keep dockerd from going around it.
package regate

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/proxy"
)

const (
	dialTimeout = 30 * time.Second
	// maxConns bounds the connections served at once; more wait in the listen backlog.
	maxConns = 512
)

// Rules decides what dockerd may reach (policy.GateRules).
type Rules interface {
	Allows(host string, port uint16) bool
}

// Upstream is how the gate itself reaches registries: the corporate proxy, if any.
type Upstream struct {
	HTTPProxy, HTTPSProxy, NoProxy string
	// Roots verifies an https:// proxy; nil means the system's roots.
	Roots *x509.CertPool
}

// Gate is the proxy. Make it with New.
type Gate struct {
	rules Rules
	why   string // names the policy, for refusals
	logf  func(format string, a ...any)
	res   *net.Resolver
	up    atomic.Pointer[upstream]
}

type upstream struct {
	res   *net.Resolver
	proxy func(*url.URL) (*url.URL, error)
	tls   *tls.Config
	rt    *http.Transport
}

// New returns a gate with no upstream proxy. why names the policy in refusals, such as
// "RegistryAllowList". res resolves names; nil is the system's resolver.
func New(rules Rules, why string, res *net.Resolver, logf func(string, ...any)) *Gate {
	g := &Gate{rules: rules, why: why, res: res, logf: logf}
	g.SetUpstream(Upstream{})
	return g
}

// SetUpstream replaces the upstream proxy for new connections.
func (g *Gate) SetUpstream(u Upstream) {
	cfg := httpproxy.Config{HTTPProxy: u.HTTPProxy, HTTPSProxy: u.HTTPSProxy, NoProxy: u.NoProxy}
	n := &upstream{res: g.res, proxy: cfg.ProxyFunc(), tls: &tls.Config{RootCAs: u.Roots, MinVersion: tls.VersionTLS12}}
	n.rt = &http.Transport{
		Proxy:               func(r *http.Request) (*url.URL, error) { return n.proxy(r.URL) },
		DialContext:         n.dialer().DialContext,
		TLSClientConfig:     n.tls,
		TLSHandshakeTimeout: dialTimeout,
		DisableCompression:  true, // pass bodies on as they are
		MaxIdleConns:        16,
		IdleConnTimeout:     30 * time.Second,
	}
	if old := g.up.Swap(n); old != nil {
		old.rt.CloseIdleConnections()
	}
}

func (u *upstream) dialer() *net.Dialer {
	return &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second, Resolver: u.res}
}

// Serve serves ln until it fails.
func (g *Gate) Serve(ln net.Listener) error {
	s := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: dialTimeout,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    64 << 10, // registry tokens can be several KiB
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	return s.Serve(&limitListener{Listener: ln, slots: make(chan struct{}, maxConns)})
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		g.connect(w, r)
		return
	}
	// A plain-HTTP registry (InsecureRegistries): an absolute http:// URL.
	if r.URL.Scheme != "http" || r.URL.Host == "" || r.URL.User != nil {
		http.Error(w, "this is hyperbutler's registry gate, an HTTP proxy for dockerd", http.StatusBadRequest)
		return
	}
	port := r.URL.Port()
	if port == "" {
		port = "80"
	}
	if msg := g.check(r.URL.Hostname(), port); msg != "" {
		http.Error(w, msg, http.StatusForbidden)
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			// The checked URL's host, never the client's Host header.
			pr.Out.Host = pr.In.URL.Host
		},
		Transport:     g.up.Load().rt,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "registry gate: "+err.Error(), http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

// check returns why host:port is refused, or "".
func (g *Gate) check(host, port string) string {
	n, err := strconv.ParseUint(port, 10, 16)
	if err == nil && g.rules.Allows(host, uint16(n)) {
		return ""
	}
	shown := printable(net.JoinHostPort(host, port))
	g.logf("registry gate: refused %s", shown)
	return fmt.Sprintf("%s is not allowed by your organization's policy (%s)", shown, g.why)
}

// printable is s fit for a status line and a log: short, printable ASCII.
func printable(s string) string {
	if len(s) > 300 {
		s = s[:300]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x21 || r > 0x7e {
			return '?'
		}
		return r
	}, s)
}

func (g *Gate) connect(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "cannot hijack", http.StatusInternalServerError)
		return
	}
	host, port, err := net.SplitHostPort(r.Host)
	var up net.Conn
	code, msg := http.StatusForbidden, ""
	if err != nil {
		code, msg = http.StatusBadRequest, "CONNECT wants host:port"
	} else if msg = g.check(host, port); msg == "" {
		up, err = g.up.Load().dial(r.Context(), net.JoinHostPort(host, port))
		if err != nil {
			code, msg = http.StatusBadGateway, "registry gate: "+err.Error()
		}
	}
	c, rw, herr := hj.Hijack()
	if herr != nil {
		if up != nil {
			_ = up.Close()
		}
		return
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Time{})
	if msg != "" {
		// The message goes in the status line: that text, and not the body, is the error
		// Go's HTTP client (dockerd) reports for a refused CONNECT.
		_ = c.SetWriteDeadline(time.Now().Add(dialTimeout))
		_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", code, statusText(msg))
		return
	}
	defer func() { _ = up.Close() }()
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	tunnel(c, rw.Reader, up)
}

// statusText is msg on one line.
func statusText(msg string) string {
	if len(msg) > 1024 {
		msg = msg[:1024]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return ' '
		}
		return r
	}, msg)
}

// tunnel copies both ways between c (whose input is read through br) and up. An end of
// input is passed on as a half-close; an error ends both directions.
func tunnel(c net.Conn, br *bufio.Reader, up net.Conn) {
	var wg sync.WaitGroup
	pipe := func(dst net.Conn, src io.Reader) {
		defer wg.Done()
		_, err := io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok && err == nil && cw.CloseWrite() == nil {
			return
		}
		_ = c.Close()
		_ = up.Close()
	}
	wg.Add(2)
	go pipe(up, br)
	go pipe(c, up)
	wg.Wait()
}

// dial connects to addr (host:port), through the upstream proxy for https if there is
// one. Errors name hosts, never the proxy's credentials.
func (u *upstream) dial(ctx context.Context, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	p, err := u.proxy(&url.URL{Scheme: "https", Host: addr})
	if err != nil {
		return nil, errors.New("the proxy setting is not a valid URL")
	}
	if p == nil {
		return u.dialer().DialContext(ctx, "tcp", addr)
	}
	port := p.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443", "socks5": "1080"}[p.Scheme]
	}
	paddr := net.JoinHostPort(p.Hostname(), port)
	if p.Scheme == "socks5" {
		var auth *proxy.Auth
		if p.User != nil {
			pw, _ := p.User.Password()
			auth = &proxy.Auth{User: p.User.Username(), Password: pw}
		}
		d, err := proxy.SOCKS5("tcp", paddr, auth, u.dialer())
		if err != nil {
			return nil, err
		}
		return d.(proxy.ContextDialer).DialContext(ctx, "tcp", addr)
	}
	c, err := u.dialer().DialContext(ctx, "tcp", paddr)
	if err != nil {
		return nil, fmt.Errorf("the proxy: %w", err)
	}
	// Ends the handshakes below on a timeout or when dockerd gives up.
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	conn, err := u.handshake(ctx, c, p, addr)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return conn, nil
}

// handshake asks the HTTP proxy p, on c, for a tunnel to addr.
func (u *upstream) handshake(ctx context.Context, c net.Conn, p *url.URL, addr string) (net.Conn, error) {
	if p.Scheme == "https" {
		cfg := u.tls.Clone()
		cfg.ServerName = p.Hostname()
		tc := tls.Client(c, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("the proxy: %w", err)
		}
		c = tc
	}
	req := "CONNECT " + addr + " HTTP/1.1\r\nHost: " + addr + "\r\n"
	if p.User != nil {
		pw, _ := p.User.Password()
		req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(p.User.Username()+":"+pw)) + "\r\n"
	}
	if _, err := io.WriteString(c, req+"\r\n"); err != nil {
		return nil, fmt.Errorf("the proxy: %w", err)
	}
	// Bounded: a proxy that sends headers without end must not fill memory.
	lr := &io.LimitedReader{R: c, N: 64 << 10}
	br := bufio.NewReader(lr)
	//nolint:bodyclose // a 2xx answer to CONNECT has no body, and any other closes c
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, fmt.Errorf("the proxy's answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the proxy answered %s", printableText(resp.Status))
	}
	if n := br.Buffered(); n > 0 {
		b, _ := br.Peek(n)
		return &prefixConn{Conn: c, pre: append([]byte(nil), b...)}, nil
	}
	return c, nil
}

func printableText(s string) string {
	if len(s) > 200 {
		s = s[:200]
	}
	return statusText(s)
}

// prefixConn is a Conn whose first bytes were read already.
type prefixConn struct {
	net.Conn
	pre []byte
}

func (p *prefixConn) Read(b []byte) (int, error) {
	if len(p.pre) > 0 {
		n := copy(b, p.pre)
		p.pre = p.pre[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

func (p *prefixConn) CloseWrite() error {
	if cw, ok := p.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.New("no half-close")
}

// limitListener serves at most cap(slots) connections at once.
type limitListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	l.slots <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitConn{Conn: c, release: sync.OnceFunc(func() { <-l.slots })}, nil
}

type limitConn struct {
	net.Conn
	release func()
}

func (c *limitConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

func (c *limitConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.New("no half-close")
}
