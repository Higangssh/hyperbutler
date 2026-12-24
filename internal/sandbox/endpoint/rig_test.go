package endpoint

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
)

const testKey = "sk-ant-test-0123456789-abcdefghij"

var testCert = sync.OnceValues(func() (tls.Certificate, *x509.CertPool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	c := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, DNSNames: []string{anthropic.host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	c, err = x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(c)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
})

// store is a stand-in for Windows Credential Manager.
type store struct {
	mu  sync.Mutex
	e   cred.Entry
	key string
	err error
}

func (s *store) read(name string) (cred.Entry, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return cred.Entry{}, "", s.err
	}
	if name != s.e.Name {
		return cred.Entry{}, "", cred.ErrNotFound
	}
	return s.e, s.key, nil
}

func (s *store) set(fn func(*store)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// rig is an endpoint between a fake guest and a fake provider.
type rig struct {
	t     testing.TB
	e     *Endpoint
	store *store
	addr  string
	cut   context.CancelFunc
	over  chan struct{} // closed when serve has returned
	logs  *lockedBuffer
	mem   memory

	mu      sync.Mutex
	seen    []*http.Request // what the provider got, with its body read or not
	refused []string
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newRig(t testing.TB, h http.HandlerFunc, mod func(*Config, *limits)) *rig {
	t.Helper()
	r := &rig{t: t, store: &store{e: cred.Entry{Name: "work", Provider: cred.Anthropic}, key: testKey}, logs: &lockedBuffer{}, over: make(chan struct{})}
	cert, pool := testCert()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.mu.Lock()
		r.seen = append(r.seen, q)
		r.mu.Unlock()
		h(w, q)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}} //nolint:gosec // G402: a test server
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	c := Config{
		Credentials: []Credential{{Name: "work", Provider: cred.Anthropic}}, Read: r.store.read, Budget: NewBudget(1000), Roots: pool,
		Refused: func(s string) { r.mu.Lock(); defer r.mu.Unlock(); r.refused = append(r.refused, s) },
		Log:     slog.New(slog.NewTextHandler(r.logs, nil)),
	}
	lim := defaults
	if mod != nil {
		mod(&c, &lim)
	}
	e, err := newEndpoint(c, lim)
	if err != nil {
		t.Fatal(err)
	}
	r.e = e
	if c.Proxy == nil {
		e.up.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != anthropic.host+":443" {
				t.Errorf("it dials %s", addr)
				return nil, errors.New("wrong host")
			}
			return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
		}
	}
	var l net.Listener
	if _, fuzz := t.(*testing.F); fuzz {
		r.mem = memory{conns: make(chan net.Conn), over: make(chan struct{}), once: new(sync.Once)}
		l = r.mem
	} else if l, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	r.addr = l.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	r.cut = cancel
	context.AfterFunc(ctx, func() { _ = l.Close() })
	go func() {
		defer close(r.over)
		e.Services()[0].Serve(ctx, l)
	}()
	t.Cleanup(func() {
		r.end()
		srv.CloseClientConnections()
		srv.Close()
		r.clean()
	})
	return r
}

// end cuts the network and waits for the endpoint, for no longer than REQ-SBX-012 gives it.
func (r *rig) end() {
	r.t.Helper()
	r.cut()
	select {
	case <-r.over:
	case <-time.After(5 * time.Second):
		r.t.Fatal("the endpoint still runs 5 s after the network was cut")
	}
}

// clean checks that nothing the host keeps has the key.
func (r *rig) clean() {
	r.t.Helper()
	b, err := json.Marshal(r.e.Use())
	if err != nil {
		r.t.Fatal(err)
	}
	for _, u := range r.e.Use() {
		if err := u.Check(); err != nil {
			r.t.Errorf("the counts: %v", err)
		}
	}
	if s := string(b) + r.logs.String(); strings.Contains(s, r.store.key) {
		r.t.Errorf("the key is in the record or the log: %s", s)
	}
}

func (r *rig) requests() []*http.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*http.Request(nil), r.seen...)
}

func (r *rig) use() cred.Use { return r.e.Use()[0] }

// raw sends bytes as they are and returns all that comes back until the end of the connection.
func (r *rig) raw(send string) string {
	r.t.Helper()
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		r.t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.WriteString(c, send); err != nil {
		r.t.Fatal(err)
	}
	b, err := io.ReadAll(c)
	if err != nil && len(b) == 0 {
		r.t.Logf("the connection ended with %v", err)
	}
	return string(b)
}

// ask sends one request with these header lines and returns the raw answer and its status. The key
// is in no answer.
func (r *rig) ask(method, target string, head []string, body string) (string, int) {
	r.t.Helper()
	var b strings.Builder
	b.WriteString(method + " " + target + " HTTP/1.1\r\nHost: " + r.addr + "\r\nConnection: close\r\n")
	for _, h := range head {
		b.WriteString(h + "\r\n")
	}
	if body != "" || method == http.MethodPost {
		b.WriteString("Content-Length: " + itoa(len(body)) + "\r\n")
	}
	b.WriteString("\r\n" + body)
	out := r.raw(b.String())
	if strings.Contains(out, r.store.key) {
		r.t.Errorf("%s %s: the guest got the key: %q", method, target, out)
	}
	res, err := http.ReadResponse(bufio.NewReader(strings.NewReader(out)), &http.Request{Method: method})
	if err != nil {
		return out, 0
	}
	_ = res.Body.Close()
	return out, res.StatusCode
}

// message sends an ordinary model request.
func (r *rig) message(body string) (string, int) {
	r.t.Helper()
	return r.ask("POST", "/v1/messages", []string{"Content-Type: application/json", "Authorization: Bearer " + cred.Placeholder}, body)
}

func itoa(n int) string { return big.NewInt(int64(n)).String() }

// echoOK is a provider that reads the request and answers with a small document.
func echoOK(w http.ResponseWriter, q *http.Request) {
	_, _ = io.Copy(io.Discard, q.Body)
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

func count(l []cred.Count, name string) uint64 {
	for _, c := range l {
		if c.Name == name {
			return c.Count
		}
	}
	return 0
}

func failingDial(context.Context, string, string) (net.Conn, error) {
	return nil, &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", IsNotFound: true}}
}

func newReader(s string) *bufio.Reader { return bufio.NewReader(strings.NewReader(s)) }

// memory is a listener without ports: a fuzz test would run out of them.
type memory struct {
	conns chan net.Conn
	over  chan struct{}
	once  *sync.Once
}

func (m memory) Accept() (net.Conn, error) {
	select {
	case c := <-m.conns:
		return c, nil
	case <-m.over:
		return nil, net.ErrClosed
	}
}

func (m memory) dial() net.Conn {
	a, b := net.Pipe()
	m.conns <- b
	return a
}

func (m memory) Close() error {
	m.once.Do(func() { close(m.over) })
	return nil
}

func (m memory) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(192, 168, 127, 1), Port: 8702} }
