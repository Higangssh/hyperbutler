// Package endpoint lets a sandbox session use an API key that never enters it (ADR 0015). It serves
// plain HTTP on the gateway of the session's own network, one port for each provider. It drops
// whatever key the guest sends, adds the stored one, and calls one fixed host over TLS.
//
// # Trust
//
// The guest is hostile, and so is all that it sends. It chooses one of the listed paths, a few
// listed headers and the body; everything else of the request upstream is built here. The key is in
// nothing that the guest gets, and neither it nor a body, a header's value or a query is in a log,
// an error or a record. The provider's answers are searched for the key as well.
//
// One process holds all of a user's sessions, so a fault here must not end it: each goroutine that
// runs this package's code recovers. No buffer grows with what the guest sends.
package endpoint

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Higangssh/hyperbutler/internal/netstack"
	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
)

// Budget is the number of model requests that sessions may still make. Endpoints can share one.
type Budget struct {
	limit, used atomic.Int64
}

// NewBudget returns a budget of n requests, or one without an end for 0.
func NewBudget(n int64) *Budget {
	b := &Budget{}
	b.limit.Store(n)
	return b
}

func (b *Budget) take() bool {
	if n := b.limit.Load(); b.used.Add(1) > n && n > 0 {
		b.used.Add(-1)
		return false
	}
	return true
}

// Credential is what a session was started with.
type Credential struct {
	Name     string
	Provider cred.Provider
}

// Config is what New takes.
type Config struct {
	Credentials []Credential // one for each provider at most
	// Read reads a credential and its key. It is asked for each request, so a credential that is
	// removed or replaced on the host is so for the next request.
	Read   func(name string) (cred.Entry, string, error)
	Budget *Budget
	// Proxy picks the proxy for a URL, or nil for none. nil is no proxy at all.
	Proxy func(*url.URL) (*url.URL, error)
	// Roots are the certificates that a provider's is checked against; nil is Windows' own.
	Roots *x509.CertPool
	// Refused, if set, gets the method and path of a request that is not on the list, as the guest
	// sent it.
	Refused func(what string)
	Log     *slog.Logger
}

// limits are ADR 0015's. Only tests have others.
type limits struct {
	conns, requests int
	head            int           // bytes of a request's headers
	headTime        time.Duration // until they are there
	idle            time.Duration // of a connection between two requests
	body            int64
	upload          time.Duration // the longest quiet time while the guest sends
	first           time.Duration // until the provider's headers arrive
	quiet           time.Duration // the longest quiet time inside an answer
	total           time.Duration
}

var defaults = limits{
	conns: 64, requests: 16,
	head: 64 << 10, headTime: 10 * time.Second, idle: 90 * time.Second,
	body: 128 << 20, upload: 60 * time.Second,
	first: 10 * time.Minute, quiet: 10 * time.Minute, total: 60 * time.Minute,
}

const (
	// maxAnswerHead bounds the headers of a provider's answer.
	maxAnswerHead = 256 << 10
	// maxDropped is how many names of dropped headers are kept, besides those of never.
	maxDropped = 32
	maxShown   = 80 // of such a name, or of a path in a refusal
)

// Endpoint serves one session's credentials from its start to its end.
type Endpoint struct {
	c      Config
	lim    limits
	up     *http.Transport
	conns  chan struct{}
	active chan struct{}
	used   []*account

	mu      sync.Mutex
	closing bool
	serving sync.WaitGroup

	// trip lets a test break a goroutine at a named place.
	trip func(where string)
}

// account is one credential with its counts.
type account struct {
	Credential
	p *provider

	mu       sync.Mutex
	requests map[[2]string]uint64
	refused  map[string]uint64
	dropped  map[string]uint64 // names of never, then maxDropped others
	others   int
	left     uint64
	sent     int64
	received int64
	found    uint64
	faults   uint64
	logged   sync.Once
}

// New makes the endpoint of a session that starts. It opens nothing yet.
func New(c Config) (*Endpoint, error) { return newEndpoint(c, defaults) }

func newEndpoint(c Config, lim limits) (*Endpoint, error) {
	e := &Endpoint{c: c, lim: lim}
	if e.c.Log == nil {
		e.c.Log = slog.New(slog.DiscardHandler)
	}
	if c.Read == nil || c.Budget == nil || len(c.Credentials) == 0 {
		return nil, errors.New("endpoint: a credential, the store and a budget are needed")
	}
	for _, x := range c.Credentials {
		p := providerOf(x.Provider)
		if p == nil {
			return nil, fmt.Errorf("the credential %s is for a provider that this version does not have", x.Name)
		}
		for _, a := range e.used {
			if a.p == p {
				return nil, fmt.Errorf("%s and %s are both for %s; a session takes one", a.Name, x.Name, p.id)
			}
		}
		e.used = append(e.used, &account{Credential: x, p: p, requests: map[[2]string]uint64{}, refused: map[string]uint64{}, dropped: map[string]uint64{}})
	}
	e.conns = make(chan struct{}, e.lim.conns)
	e.active = make(chan struct{}, e.lim.requests)
	http1 := new(http.Protocols)
	http1.SetHTTP1(true) // Go can print every header of an HTTP/2 connection
	e.up = &http.Transport{
		Proxy: func(r *http.Request) (*url.URL, error) {
			if c.Proxy == nil {
				return nil, nil
			}
			return c.Proxy(r.URL)
		},
		DialContext:            (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
		TLSClientConfig:        &tls.Config{RootCAs: c.Roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    15 * time.Second,
		Protocols:              http1,
		DisableCompression:     true,
		MaxIdleConnsPerHost:    e.lim.requests,
		IdleConnTimeout:        defaults.idle,
		MaxResponseHeaderBytes: maxAnswerHead,
		// Go's own error for this has the proxy's words.
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
			if res.StatusCode != http.StatusOK {
				return errProxy
			}
			return nil
		},
	}
	return e, nil
}

// Services are what the session's network stack has to serve.
func (e *Endpoint) Services() []netstack.Service {
	out := make([]netstack.Service, len(e.used))
	for i, a := range e.used {
		out[i] = netstack.Service{Port: a.p.port, Serve: func(ctx context.Context, l net.Listener) { e.serve(ctx, l, a) }}
	}
	return out
}

// Env returns the variables that the guest's tools find the endpoint with. gateway is the address
// of the session's gateway.
func (e *Endpoint) Env(gateway string) []string {
	var out []string
	for _, a := range e.used {
		out = append(out, a.p.env("http://"+net.JoinHostPort(gateway, strconv.Itoa(int(a.p.port))))...)
	}
	return out
}

// Use returns the counts so far, in the order of Config.Credentials.
func (e *Endpoint) Use() []cred.Use {
	out := make([]cred.Use, len(e.used))
	for i, a := range e.used {
		out[i] = a.use()
	}
	return out
}

func (a *account) use() cred.Use {
	a.mu.Lock()
	defer a.mu.Unlock()
	u := cred.Use{
		Name: a.Name, Provider: string(a.p.id), Host: a.p.host, Requests: []cred.RequestCount{},
		Sent: a.sent, Received: a.received, KeyFound: a.found, Faults: a.faults,
		Refused: cred.Counts(a.refused), Dropped: cred.Counts(a.dropped), DroppedLeftOut: a.left,
	}
	for k, n := range a.requests {
		u.Requests = append(u.Requests, cred.RequestCount{Path: k[0], Answer: k[1], Count: n})
	}
	slices.SortFunc(u.Requests, func(a, b cred.RequestCount) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Answer, b.Answer))
	})
	return u
}

func (a *account) add(n *uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	*n++
}

func (a *account) refuse(why string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refused[why]++
}

// drop counts a header that was not passed on. The guest chooses the names, so those that it could
// change the account with never have to share their room.
func (a *account) drop(name string, known bool) {
	name = shorten(name)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !known && a.dropped[name] == 0 {
		if a.others >= maxDropped {
			a.left++
			return
		}
		a.others++
	}
	a.dropped[name]++
}

// shorten makes one line of printable ASCII of what the guest sent.
func shorten(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if b.Len() >= maxShown {
			b.WriteString("...")
			break
		}
		if c := s[i]; c > ' ' && c <= '~' && c != '\\' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String()
}

// serve answers the guest's connections to one provider's port until ctx ends, which is the end of
// the session's network. It returns when nothing of it runs any more.
func (e *Endpoint) serve(ctx context.Context, l net.Listener, a *account) {
	http1 := new(http.Protocols)
	http1.SetHTTP1(true)
	srv := &http.Server{
		Handler:                      http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.answer(w, r, a, l.Addr().String()) }),
		BaseContext:                  func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout:            e.lim.headTime,
		IdleTimeout:                  e.lim.idle,
		MaxHeaderBytes:               e.lim.head,
		Protocols:                    http1,
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     slog.NewLogLogger(slog.DiscardHandler, slog.LevelError), // it would have the guest's words
	}
	defer context.AfterFunc(ctx, func() { _ = srv.Close() })()
	_ = srv.Serve(&capped{Listener: l, room: e.conns, full: func() { a.refuse("too-many-connections") }})
	<-ctx.Done()
	_ = srv.Close()
	e.mu.Lock()
	e.closing = true
	e.mu.Unlock()
	e.serving.Wait()
	e.up.CloseIdleConnections()
}

// capped closes the connections that there is no room for.
type capped struct {
	net.Listener
	room chan struct{}
	full func()
}

func (l *capped) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.room <- struct{}{}:
			return &cappedConn{Conn: c, leave: sync.OnceFunc(func() { <-l.room })}, nil
		default:
			l.full()
			_ = c.Close()
		}
	}
}

type cappedConn struct {
	net.Conn
	leave func()
}

func (c *cappedConn) Close() error {
	defer c.leave()
	return c.Conn.Close()
}

// CloseWrite lets the server end a connection so that the guest still reads the last answer.
func (c *cappedConn) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return nil
}

// enter counts a request that runs. After the network has ended there is none.
func (e *Endpoint) enter() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return false
	}
	e.serving.Add(1)
	return true
}

// refusal is an answer of hyperbutler's own.
type refusal struct {
	status int
	why    string // the word for it in the record
	text   string
	// again says that the same request can work later.
	again bool
}

func (e *Endpoint) answer(w http.ResponseWriter, r *http.Request, a *account, self string) {
	if !e.enter() {
		panic(http.ErrAbortHandler) // closes the connection, and the server takes it for that
	}
	defer e.serving.Done()
	x := &exchange{e: e, a: a, w: w, r: r, rc: http.NewResponseController(w)}
	defer func() {
		if v := recover(); v != nil && v != http.ErrAbortHandler { //nolint:errorlint // it is this value
			x.fault()
			if !x.begun {
				x.refuse(&refusal{status: http.StatusBadGateway, why: "fault", text: "internal error", again: true})
				return
			}
			x.gone = true
		}
		if x.gone {
			panic(http.ErrAbortHandler)
		}
	}()
	defer x.end()
	x.up = &upload{x: x, r: r.Body, left: e.lim.body, until: time.Now().Add(e.lim.total)}
	if r.Body == http.NoBody {
		x.up.err = io.EOF
	}
	e.at("request")
	if no := x.run(self); no != nil {
		x.refuse(no)
	}
}

func (e *Endpoint) at(where string) {
	if e.trip != nil {
		e.trip(where)
	}
}

// exchange is one request of the guest's and its answer.
type exchange struct {
	e  *Endpoint
	a  *account
	w  http.ResponseWriter
	r  *http.Request
	rc *http.ResponseController
	up *upload
	// begun says that the answer's headers are out, and gone that the connection must end without
	// a proper end of the answer: the guest must not take a part of it for all.
	begun, gone bool
	after       []func()
}

// end runs what run left for the end, the last one first.
func (x *exchange) end() {
	for _, f := range slices.Backward(x.after) {
		f()
	}
	x.after = nil
}

func (x *exchange) fault() {
	x.a.add(&x.a.faults)
	x.a.logged.Do(func() { // a guest that can cause one can cause many
		x.e.c.Log.Error("a fault in the endpoint of a sandbox credential; that request ended", "credential", x.a.Name)
	})
}

// refuse answers with a text of hyperbutler's own.
func (x *exchange) refuse(no *refusal) {
	x.end()
	if x.begun || x.gone || x.r.Context().Err() != nil {
		x.gone = true
		return
	}
	h := x.w.Header()
	clear(h)
	// A client that still sends does not read an answer yet, and may never see one on a connection
	// that ends under it. So its body is taken first, within the same bounds.
	if x.r.Header.Get("Expect") == "" {
		x.up.drain()
	}
	if !x.up.stop() {
		h.Set("Connection", "close")
	}
	b := x.a.p.failure(no.status, "hyperbutler: "+no.text)
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	if !no.again {
		h.Set("X-Should-Retry", "false")
	}
	switch no.status {
	case http.StatusTooManyRequests:
		h.Set("Retry-After", "1")
	case http.StatusUpgradeRequired:
		h.Set("Upgrade", "HTTP/1.1") // RFC 9110, section 15.5.22
		h.Add("Connection", "Upgrade")
	}
	_ = x.rc.SetWriteDeadline(time.Now().Add(x.e.lim.quiet))
	x.begun = true
	x.w.WriteHeader(no.status)
	_, _ = x.w.Write(b)
}

func (x *exchange) no(status int, why, text string) *refusal {
	x.a.refuse(why)
	return &refusal{status: status, why: why, text: text}
}

func (x *exchange) later(status int, why, text string) *refusal {
	n := x.no(status, why, text)
	n.again = true
	return n
}

// run checks a request, sends it on and passes the answer back.
func (x *exchange) run(self string) *refusal {
	e, a, p, r := x.e, x.a, x.a.p, x.r
	// A web page in the session's browser can send a request here, but not without these.
	if r.Host != self || r.Header["Origin"] != nil {
		return x.no(http.StatusForbidden, "web-page", "this endpoint does not serve web pages")
	}
	if wantsWebSocket(r.Header) {
		return x.no(http.StatusUpgradeRequired, "websocket", "WebSocket is not supported here; use HTTP")
	}
	rt, query := p.find(r.Method, r.RequestURI)
	if rt == nil {
		path, _, _ := strings.Cut(r.RequestURI, "?")
		what := shorten(r.Method) + " " + shorten(path)
		no := &refusal{status: http.StatusNotFound, text: what + " is not available through a sandbox credential"}
		if !slices.Contains(p.quiet, what) {
			a.refuse("path")
			if e.c.Refused != nil {
				e.c.Refused(r.Method + " " + path)
			}
		}
		return no
	}
	if r.ContentLength > e.lim.body {
		return x.tooLarge()
	}
	select {
	case e.active <- struct{}{}:
		x.after = append(x.after, func() { <-e.active })
	default:
		return x.later(http.StatusTooManyRequests, "busy", fmt.Sprintf("%d requests are already running", cap(e.active)))
	}

	entry, key, err := e.c.Read(a.Name)
	switch {
	case errors.Is(err, cred.ErrNotFound) || err == nil && entry.Provider != a.Provider:
		return x.no(http.StatusForbidden, "removed", fmt.Sprintf("the credential %s was removed on the host; add it again with \"hyperbutler sandbox credential add\"", a.Name))
	case err != nil:
		return x.later(http.StatusServiceUnavailable, "store", fmt.Sprintf("cannot read the credential %s from Windows Credential Manager", a.Name))
	}
	if rt.model && !e.c.Budget.take() {
		return x.no(http.StatusForbidden, "limit", fmt.Sprintf("this session has used its %d model requests; stop and start it on the host for more (--credential-requests)", e.c.Budget.limit.Load()))
	}

	ctx, cancel := context.WithTimeout(r.Context(), e.lim.total)
	x.after = append(x.after, cancel)
	out, err := http.NewRequestWithContext(ctx, rt.method, (&url.URL{Scheme: "https", Host: p.host, Path: rt.path, RawQuery: query}).String(), nil)
	if err != nil {
		panic(err) // the table's, so it is this package's fault
	}
	out.Header = p.request(r.Header, a.drop)
	p.authorize(out.Header, key, entry.Workspace)
	if rt.method == http.MethodPost {
		// Go repeats a request that has an Idempotency-Key if it can read the body again. It cannot
		// read this one, and it is not http.NoBody even if it is empty.
		out.Body, out.ContentLength = x.up, r.ContentLength
		if r.ContentLength == 0 {
			out.ContentLength = -1
		}
	}

	x.up.wait(cancel, rt.method != http.MethodPost)
	in, err := e.up.RoundTrip(out) //nolint:bodyclose // x.after closes it when the exchange ends
	x.up.wait(nil, false)
	if err != nil {
		a.count(rt, "none")
		return x.failed(err)
	}
	x.after = append(x.after, func() { _ = in.Body.Close() })
	a.count(rt, strconv.Itoa(in.StatusCode/100)+"xx")
	return x.pass(in, key, cancel)
}

func (a *account) count(rt *route, answer string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests[[2]string{rt.String(), answer}]++
}

func (x *exchange) tooLarge() *refusal {
	return x.no(http.StatusRequestEntityTooLarge, "too-large", fmt.Sprintf("the request is larger than %d MiB", x.e.lim.body>>20))
}

// failed makes the answer for a request that got none from the provider. Go's error can have a
// proxy's address with its password, so only a word of it goes on.
func (x *exchange) failed(err error) *refusal {
	host := x.a.p.host
	switch why := x.up.failure(); {
	case errors.Is(why, errTooLarge):
		return x.tooLarge()
	case errors.Is(why, errFault):
		return &refusal{status: http.StatusBadGateway, text: "internal error", again: true}
	case why != nil || x.r.Context().Err() != nil:
		x.gone = true // the guest is
		return nil
	}
	word := reason(err)
	switch word {
	case tookTooLong:
		return x.no(http.StatusGatewayTimeout, "too-long", fmt.Sprintf("the request took longer than %d minutes", int(x.e.lim.total/time.Minute)))
	case "":
		return x.later(http.StatusGatewayTimeout, "no-answer", fmt.Sprintf("%s did not answer in %d minutes", host, int(x.e.lim.first/time.Minute)))
	}
	return x.later(http.StatusBadGateway, strings.ReplaceAll(word, " ", "-"), fmt.Sprintf("cannot reach %s from the host: %s", host, word))
}

const tookTooLong = "took too long"

// reason is a word for why the provider was not reached, or "" if it was and did not answer.
func reason(err error) string {
	var op *net.OpError
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	proxied := errors.Is(err, errProxy) || errors.As(err, &op) && op.Op == "proxyconnect"
	switch {
	case errors.As(err, &cert):
		return "certificate not trusted"
	case proxied:
		return "proxy refused"
	case errors.As(err, &dns):
		return "name not found"
	case errors.Is(err, context.Canceled):
		return "" // by one of the timers
	case errors.Is(err, context.DeadlineExceeded) && op == nil:
		return tookTooLong // the limit of the whole request, and not the first timer
	}
	return "connection failed"
}

// pass gives the guest what of the provider's answer it may have.
func (x *exchange) pass(in *http.Response, key string, cancel context.CancelFunc) *refusal {
	a, host := x.a, x.a.p.host
	bad := func(what string) *refusal {
		n := x.no(http.StatusBadGateway, "answer", fmt.Sprintf("%s sent an answer that is not passed on: %s", host, what))
		n.again = true
		return n
	}
	enc := in.Header["Content-Encoding"]
	switch {
	case in.StatusCode >= 300 && in.StatusCode < 400:
		return bad("redirect")
	case in.StatusCode < 200 || in.StatusCode > 599:
		return bad("status")
	case len(enc) > 0 && !slices.Equal(enc, []string{"identity"}):
		return bad("compressed")
	case in.StatusCode == http.StatusUnauthorized:
		// Such a text can quote a part of the key.
		return &refusal{status: http.StatusUnauthorized, text: fmt.Sprintf("%s refused the credential %s; replace it on the host with \"hyperbutler sandbox credential add %s --replace\"", a.p.name, a.Name, a.Name)}
	}
	h := x.w.Header()
	a.p.answer(h, in.Header, key, func() { a.add(&a.found) })
	if h["Content-Type"] == nil {
		h["Content-Type"] = nil // or Go guesses one
	}
	if in.ContentLength >= 0 && in.StatusCode != http.StatusNoContent {
		h.Set("Content-Length", strconv.FormatInt(in.ContentLength, 10))
	}
	if !x.up.done() {
		// The provider answered before it had all. The guest still sends, and can read meanwhile.
		h.Set("Connection", "close")
		_ = x.rc.EnableFullDuplex()
	}
	_ = x.rc.SetWriteDeadline(time.Now().Add(x.e.lim.quiet))
	x.begun = true
	x.w.WriteHeader(in.StatusCode)
	_ = x.rc.Flush()

	quiet := time.AfterFunc(x.e.lim.quiet, cancel)
	defer quiet.Stop()
	m := newMask(key)
	defer func() {
		a.mu.Lock()
		a.found += m.found
		a.mu.Unlock()
		x.up.stop()
	}()
	buf := make([]byte, 32<<10)
	for {
		x.e.at("answer")
		n, err := in.Body.Read(buf)
		quiet.Reset(x.e.lim.quiet)
		a.mu.Lock()
		a.received += int64(n)
		a.mu.Unlock()
		out := m.next(buf[:n])
		if err != nil {
			out = append(out, m.rest()...)
		}
		if len(out) > 0 {
			_ = x.rc.SetWriteDeadline(time.Now().Add(x.e.lim.quiet))
			if _, werr := x.w.Write(out); werr != nil {
				x.gone = true
				return nil
			}
			if x.rc.Flush() != nil {
				x.gone = true
				return nil
			}
		}
		if err != nil {
			x.gone = !errors.Is(err, io.EOF)
			return nil
		}
	}
}

func wantsWebSocket(h http.Header) bool {
	return slices.ContainsFunc(h["Upgrade"], func(v string) bool { return strings.Contains(strings.ToLower(v), "websocket") })
}

var (
	errTooLarge = errors.New("the request is too large")
	errFault    = errors.New("internal error")
	errProxy    = errors.New("the proxy refused")
	errStopped  = errors.New("the request has ended")
)

// upload is the guest's body on its way to the provider. The transport reads it from a goroutine of
// its own, which can still do so when the answer is there, and must not once the request has ended.
type upload struct {
	x    *exchange
	r    io.Reader
	left int64
	// until ends the reading, however little comes at a time.
	until time.Time

	reading sync.Mutex // held during a read
	mu      sync.Mutex
	err     error // the first one, io.EOF for the proper end
	stopped bool
	// late ends the request if the provider's headers do not come in time after the last byte of
	// the body. It runs once timer is set.
	late  func()
	timer *time.Timer
	// waste says that nobody gets what is read.
	waste bool
}

// wait sets what happens if the provider does not answer, or nil once it has. now says that the
// provider gets no body.
func (u *upload) wait(late func(), now bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.late = late
	if u.timer != nil {
		u.timer.Stop()
	}
	if late != nil && (now || errors.Is(u.err, io.EOF)) {
		u.timer = time.AfterFunc(u.x.e.lim.first, late)
	}
}

func (u *upload) Read(b []byte) (n int, err error) {
	u.reading.Lock()
	defer u.reading.Unlock()
	defer func() {
		if recover() != nil {
			u.x.fault()
			n, err = 0, u.fail(errFault)
		}
	}()
	u.x.e.at("upload")
	u.mu.Lock()
	if u.stopped || u.err != nil {
		defer u.mu.Unlock()
		return 0, cmp.Or(u.err, errStopped)
	}
	by := time.Now().Add(u.x.e.lim.upload)
	if u.until.Before(by) {
		by = u.until
	}
	_ = u.x.rc.SetReadDeadline(by)
	waste := u.waste
	u.mu.Unlock()
	if len(b) == 0 {
		return 0, nil
	}
	n, err = u.r.Read(b)
	if u.left -= int64(n); u.left < 0 {
		return 0, u.fail(errTooLarge)
	}
	if !waste {
		u.x.a.mu.Lock()
		u.x.a.sent += int64(n)
		u.x.a.mu.Unlock()
	}
	if err != nil {
		return n, u.fail(err)
	}
	return n, nil
}

// fail keeps the first error and returns it.
func (u *upload) fail(err error) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.err == nil {
		u.err = err
	}
	if errors.Is(u.err, io.EOF) {
		if !u.stopped {
			// The server now waits for the guest to hang up. This limit is not for that.
			_ = u.x.rc.SetReadDeadline(time.Time{})
		}
		if u.late != nil {
			u.timer = time.AfterFunc(u.x.e.lim.first, u.late)
			u.late = nil
		}
	}
	return u.err
}

// Close is the transport's. The server closes the body.
func (u *upload) Close() error { return nil }

// done reports whether the whole body has been read.
func (u *upload) done() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return errors.Is(u.err, io.EOF)
}

// failure returns why the body did not come whole, if that is why.
func (u *upload) failure() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if errors.Is(u.err, io.EOF) {
		return nil
	}
	return u.err
}

// drain reads what is left of the body, for nobody.
func (u *upload) drain() {
	u.mu.Lock()
	u.waste = true
	u.mu.Unlock()
	_, _ = io.Copy(io.Discard, struct{ io.Reader }{u})
}

// stop ends the reading, and reports whether the whole body was read. Nothing reads the guest's
// connection for this request afterwards.
func (u *upload) stop() bool {
	u.mu.Lock()
	u.stopped = true
	whole := errors.Is(u.err, io.EOF)
	if !whole {
		_ = u.x.rc.SetReadDeadline(time.Unix(1, 0))
	}
	u.mu.Unlock()
	u.reading.Lock()
	defer u.reading.Unlock()
	return whole
}
