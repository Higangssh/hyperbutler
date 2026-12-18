//go:build windows

package broker

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/broker/proto"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/winipc"
)

// TestClientEndToEnd drives a broker on a real pipe (fake backend) through the client,
// as the engine's broker provider does, and checks that closing the client ends the
// VM's lease.
func TestClientEndToEnd(t *testing.T) {
	e, _, be := serveEndpoints(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, e.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if v, _, err := c.Version(); err != nil || v != proto.Version {
		t.Fatalf("version %d, %v", v, err)
	}
	if _, err := c.Start(proto.Request{}); !IsCode(err, proto.CodeNoDataLocation) {
		t.Fatalf("start without a data location: %v", err)
	}
	f, err := os.Open(goodDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetDataLocation(windows.Handle(f.Fd())); err != nil {
		t.Fatal(err)
	}
	f.Close()
	r, err := c.Start(proto.Request{CPUs: 2, MemoryMB: 4096, Features: proto.FeatureNet,
		NetAddr: [4]byte{192, 168, 127, 0}, NetPrefix: 24, NetMTU: 9000, NetFlags: proto.NetOffload})
	if err != nil || r.State != proto.StateRunning || r.VMID == ([16]byte{}) {
		t.Fatalf("start: %+v, %v", r, err)
	}
	me := currentSID(t)
	if be.Specs[me].Net == nil || be.Specs[me].Net.MTU != 9000 {
		t.Fatalf("spec %+v", be.Specs[me])
	}
	if r, err := c.Pause(false); err != nil || r.State != proto.StatePaused {
		t.Fatalf("pause: %+v, %v", r, err)
	}
	if r, err := c.Pause(true); err != nil || r.State != proto.StateRunning {
		t.Fatalf("resume: %+v, %v", r, err)
	}
	if r, err := c.Status(); err != nil || r.State != proto.StateRunning {
		t.Fatalf("status: %+v, %v", r, err)
	}
	c.Close()
	if _, err := c.Status(); err == nil {
		t.Fatal("a closed client answered")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		be.mu.Lock()
		stops := be.Stops[me]
		be.mu.Unlock()
		if stops == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closing the lease did not stop the VM")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTrustedPipeOwner(t *testing.T) {
	const self = "S-1-5-21-1-2-3-1001"
	for owner, want := range map[string]bool{
		"S-1-5-18":                 true,
		self:                       true,
		"S-1-5-80-1-2-3-4-5":       true,
		"S-1-5-80-":                false,
		"S-1-5-21-1-2-3-1002":      false,
		"S-1-5-32-544":             false,
		"S-1-5-19":                 false,
		"S-1-5-21-1-2-3-10010":     false,
		"S-1-5-83-1-1-2-3-4":       false,
		"S-1-5-80":                 false,
		"S-1-5-18-1":               false,
		"S-1-5-21-1-2-3-1001-1001": false,
	} {
		if got := trustedPipeOwner(owner, self); got != want {
			t.Errorf("%s: %v, want %v", owner, got, want)
		}
	}
}

// Dial learns the broker's capabilities on the shared endpoint's connection: none from
// a broker that reads no policy, CapPolicy1 from one that does.
func TestClientCapabilities(t *testing.T) {
	for _, withPolicy := range []bool{false, true} {
		var cfg Config
		if withPolicy {
			cfg.Policy = &fakePolicy{pol: &policy.Policy{}}
		}
		e, _, _ := serveEndpointsWith(t, cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, err := Dial(ctx, e.Name())
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Capabilities()&proto.CapPolicy1 != 0; got != withPolicy {
			t.Errorf("policy %v: capabilities %#x", withPolicy, c.Capabilities())
		}
		if v, _, err := c.Version(); err != nil || v != proto.Version {
			t.Fatalf("version %d, %v", v, err)
		}
		_ = c.Close()
	}
}

// scriptedShared serves a fake shared endpoint on a fresh pipe: each connection gets an
// open-endpoint reply, then afterOpen decides what the capabilities request gets
// (a reply frame, or nil to end the connection without one). It counts connections.
func scriptedShared(t *testing.T, afterOpen func(n int) []byte) (string, *atomic.Int32) {
	t.Helper()
	name := testPipeName(t)
	// Owned by this user, as a broker run by the same user is: the default owner of an
	// elevated process's pipe is Administrators, which the client rejects.
	me := currentSID(t)
	ln, err := winipc.ListenPipe(name, &winipc.PipeConfig{SecurityDescriptor: PipeSDDL(me, me)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := int(conns.Add(1))
			go func() {
				defer c.Close()
				var buf [proto.MaxFrameSize]byte
				if _, err := proto.ReadFrame(c, &buf); err != nil {
					return
				}
				b, _ := proto.EncodeReply(proto.Reply{Type: proto.ReplyFlag | uint8(proto.OpOpenEndpoint), PipeName: `\.\pipe\x`})
				if _, err := c.Write(b); err != nil {
					return
				}
				if _, err := proto.ReadFrame(c, &buf); err != nil {
					return
				}
				if b := afterOpen(n); b != nil {
					_, _ = c.Write(b)
				}
			}()
		}
	}()
	return name, &conns
}

func errFrame(t *testing.T, code proto.Code) []byte {
	b, err := proto.EncodeReply(proto.Reply{Type: proto.TypeError, Code: code, Message: "x"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A broker from before OpCapabilities refuses the verb (CodeBadRequest) and ends the
// connection, with or without the reply read: no capabilities, one connection. A busy
// broker is asked again rather than taken for an old one.
func TestOpenEndpointCapabilities(t *testing.T) {
	for name, c := range map[string]struct {
		after     func(n int) []byte
		caps      uint32
		wantConns int32
	}{
		"old broker":       {func(int) []byte { return errFrame(t, proto.CodeBadRequest) }, 0, 1},
		"old broker, gone": {func(int) []byte { return nil }, 0, 1},
		"current broker": {func(int) []byte {
			b, _ := proto.EncodeReply(proto.Reply{Type: proto.ReplyFlag | uint8(proto.OpCapabilities), Capabilities: proto.CapPolicy1})
			return b
		}, proto.CapPolicy1, 1},
		"busy, then current": {func(n int) []byte {
			if n == 1 {
				return errFrame(t, proto.CodeBusy)
			}
			b, _ := proto.EncodeReply(proto.Reply{Type: proto.ReplyFlag | uint8(proto.OpCapabilities), Capabilities: proto.CapPolicy1})
			return b
		}, proto.CapPolicy1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			pipe, conns := scriptedShared(t, c.after)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, caps, _, err := openEndpoint(ctx, pipe)
			if err != nil || caps != c.caps || conns.Load() != c.wantConns {
				t.Fatalf("caps %#x, %d connections, %v", caps, conns.Load(), err)
			}
		})
	}
}
