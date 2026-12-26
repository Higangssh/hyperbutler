//go:build windows

package manager

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/winipc"
)

// idleExit is how long the manager stays after its last session stopped.
const idleExit = 5 * time.Minute

// PipeName is the manager's pipe for an installation, by Layout.Tag.
func PipeName(tag string) string { return `\\.\pipe\hyperbutler_sandbox_` + tag }

// Run is the manager's process. It serves the sessions recorded in dir on pipe until ctx ends,
// somebody calls End, a client asks it to quit, or no session has run for idleExit. Then it
// ends the sessions and returns. ready gets the manager before its first client.
//
// It has the pipe before it reads a record and until it has written the last one, so that no
// two managers work on the same files, and a client that finds no pipe knows that all is done.
func Run(ctx context.Context, pipe string, host Host, dir string, log *slog.Logger, ready func(*Manager)) error {
	l, err := listen(pipe)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	m, err := New(host, dir, log)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.mu.Lock()
	m.quit = cancel
	m.mu.Unlock()
	closed := make(chan struct{})
	context.AfterFunc(ctx, func() {
		defer close(closed)
		m.Close()
		_ = l.Close()
	})
	ready(m)
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if since := m.IdleSince(); !since.IsZero() && time.Since(since) > idleExit {
					_, _ = m.quitIfIdle(0)
				}
			}
		}
	}()
	var clients sync.WaitGroup
	for {
		c, aerr := l.Accept()
		if aerr != nil {
			if ctx.Err() == nil {
				err = aerr
			}
			break
		}
		clients.Go(func() { m.Serve(ctx, c) })
	}
	cancel()
	<-closed
	// A client that is being answered finishes; one that hangs does not hold the exit.
	done := make(chan struct{})
	go func() { clients.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
	return err
}

// listen makes the pipe, which fails if another manager has it. Only this user can open it:
// whoever can, can run commands in their sessions.
func listen(pipe string) (net.Listener, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return winipc.ListenPipe(pipe, &winipc.PipeConfig{
		SecurityDescriptor: "O:" + tu.User.Sid.String() + "D:P(A;;GA;;;" + tu.User.Sid.String() + ")",
	})
}

// ErrNotRunning says no manager serves the pipe.
var ErrNotRunning = errors.New("the sandbox manager is not running")

// errEnding says that the manager is about to end.
var errEnding = errors.New("the sandbox manager is ending")

// Client is one request's connection to the manager.
type Client struct {
	c  net.Conn
	br *bufio.Reader
	// protocol is the manager's, by its answer to a ping. busy names the sessions that keep an
	// older one from ending.
	protocol int
	busy     []string
}

// Connect returns a connection to the manager for one request. It calls start if no manager
// runs. One that is older than this program, or that is bound to a job object while a manager
// that this program starts would not be (free), is replaced if it is idle. If it is not, the
// connection is to that one. A manager that this call started is never replaced: the next one
// would be bound like it.
func Connect(ctx context.Context, pipe string, free bool, start func() error) (*Client, error) {
	started, replaced := false, false
	late := func() error {
		if started {
			return errors.New("the sandbox manager did not start")
		}
		return errors.New("the sandbox manager did not end")
	}
	for {
		c, err := connect(ctx, pipe, free && !started && !replaced)
		switch {
		case err == nil:
			return c, nil
		case errors.Is(err, errEnding):
			replaced = true
		case errors.Is(err, ErrNotRunning):
			if !started {
				started = true
				if err := start(); err != nil {
					return nil, err
				}
			}
		case ctx.Err() != nil && (started || replaced):
			return nil, late() // the time was up during the try
		default:
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, late()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// connect is one try of Connect. It returns errEnding for a manager that ends, also because
// this asked it to.
func connect(ctx context.Context, pipe string, free bool) (_ *Client, err error) {
	c, err := Dial(ctx, pipe)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer func() {
		if stop(); err != nil {
			_ = c.Close()
		}
	}()
	r, err := c.Do(&Request{Op: OpPing}, nil)
	if err != nil {
		return nil, errEnding // it hung up
	}
	if r.Protocol == 0 {
		_ = c.Close()
		return connectOld(ctx, pipe)
	}
	c.protocol = r.Protocol
	if r.Protocol >= Protocol && (!r.JobBound || !free) {
		return c, nil
	}
	r, err = c.Do(&Request{Op: OpQuitIfIdle}, nil)
	if err == nil || r.Error == "" {
		return nil, errEnding
	}
	c.keptBy(r.Sessions)
	return c, nil
}

// connectOld is connect for the manager of v0.4. It answers one request per connection, and
// quits without asking whether a session has started since it was asked for a list.
func connectOld(ctx context.Context, pipe string) (*Client, error) {
	ask := func(op Op) (Reply, error) {
		c, err := Dial(ctx, pipe)
		if err != nil {
			return Reply{}, err
		}
		defer func() { _ = c.Close() }()
		defer context.AfterFunc(ctx, func() { _ = c.Close() })()
		r, err := c.Do(&Request{Op: op}, nil)
		if err != nil && r.Error == "" {
			err = errEnding
		}
		return r, err
	}
	r, err := ask(OpList)
	if err != nil {
		return nil, err
	}
	old := &Client{}
	if old.keptBy(r.Sessions); len(old.busy) == 0 {
		if _, err := ask(OpQuit); err != nil {
			return nil, err
		}
		return nil, errEnding
	}
	c, err := Dial(ctx, pipe)
	if err != nil {
		return nil, err
	}
	c.busy = old.busy
	return c, nil
}

func (c *Client) keptBy(all []Info) {
	for _, s := range all {
		if s.Running {
			c.busy = append(c.busy, s.Name)
		}
	}
}

// tooOld is the error for a request that this manager does not know, or whose reply would not
// have what the client needs.
func (c *Client) tooOld(op Op, needs int) error {
	what := "does not know this command"
	switch {
	case needs >= needsMCP:
		what = "does not know MCP clients"
	case needs >= NeedsCredentials:
		what = "does not know credentials"
	case op.needs() <= c.protocol:
		what = "cannot answer this command with --json, only without it"
	}
	if len(c.busy) == 0 {
		return fmt.Errorf("the running sandbox manager is from an older hyperbutler, which %s, and it is busy; run this again", what)
	}
	return fmt.Errorf("the running sandbox manager is from an older hyperbutler, which %s. It is replaced once no session runs: `hyperbutler sandbox stop` these first: %s", what, strings.Join(c.busy, ", "))
}

// Dial connects to the manager, whichever it is, for a request that every one knows. A pipe
// another account made first is refused before any byte of the request crosses it: requests
// carry project paths and environment variables.
func Dial(ctx context.Context, pipe string) (*Client, error) {
	c, err := winipc.DialPipe(ctx, pipe)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil, ErrNotRunning
		}
		return nil, err
	}
	if err := checkOwner(c); err != nil {
		_ = c.Close()
		return nil, err
	}
	return &Client{c: c, br: bufio.NewReader(c)}, nil
}

func checkOwner(c net.Conn) error {
	h, ok := c.(interface{ Fd() uintptr })
	if !ok {
		return errors.New("the sandbox manager's pipe has no handle")
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(h.Fd()), windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read the pipe's owner: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return fmt.Errorf("read the pipe's owner: %w", err)
	}
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if !owner.Equals(tu.User.Sid) {
		return fmt.Errorf("the sandbox manager's pipe belongs to %s, not to this account: another program holds its name", owner)
	}
	return nil
}

// Close ends the connection.
func (c *Client) Close() error { return c.c.Close() }

// Do sends req and returns its reply, telling progress what the manager says meanwhile.
func (c *Client) Do(req *Request, progress func(string)) (Reply, error) {
	needs := req.Needs
	if req.MCP != nil {
		needs = max(needs, needsMCP)
	}
	if max(req.Op.needs(), needs) > c.protocol {
		return Reply{}, c.tooOld(req.Op, needs)
	}
	j, err := json.Marshal(req)
	if err != nil {
		return Reply{}, err
	}
	if _, err := c.c.Write(append(j, '\n')); err != nil {
		return Reply{}, err
	}
	for {
		// A reply is one line. Nothing past its end may be taken from c.br: it belongs to the
		// next reply or to a terminal.
		line, err := c.br.ReadBytes('\n')
		if err != nil {
			return Reply{}, fmt.Errorf("the sandbox manager: %w", err)
		}
		var r Reply
		if err := json.Unmarshal(line, &r); err != nil {
			return Reply{}, fmt.Errorf("the sandbox manager: %w", err)
		}
		if r.Progress != "" {
			if progress != nil {
				progress(r.Progress)
			}
			continue
		}
		if r.Error != "" {
			return r, errors.New(r.Error)
		}
		return r, nil
	}
}

// Stream is the connection after OpTerm's reply: reads get the guest's ctl frames, writes
// go to the guest.
func (c *Client) Stream() io.ReadWriter {
	return struct {
		io.Reader
		io.Writer
	}{c.br, c.c}
}
