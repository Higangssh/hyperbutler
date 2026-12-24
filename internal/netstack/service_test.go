package netstack

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

// A service answers on its port of the gateway, whatever the egress hook says, and ends with the
// stack.
func TestService(t *testing.T) {
	const port = 8702
	served, accepted := make(chan struct{}), make(chan net.Conn, 1)
	n := newTestStack(t, func(c *Config) {
		c.Services = []Service{{Port: port, Serve: func(ctx context.Context, l net.Listener) {
			defer close(served)
			if got := l.Addr().String(); got != netip.AddrPortFrom(c.withDefaults().Gateway(), port).String() {
				t.Errorf("it listens on %s", got)
			}
			c, err := l.Accept()
			if err != nil {
				t.Error(err)
				return
			}
			accepted <- c
			_, _ = c.Write([]byte("hello"))
			<-ctx.Done()
			if _, err := l.Accept(); err == nil {
				t.Error("it accepts after the end")
			}
			_ = c.Close()
		}}}
	})
	g := newFakeGuest(t, n)
	gw := n.Config().Gateway()
	c, err := guestDial(t, g, netip.AddrPortFrom(gw, port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b := make([]byte, 5)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "hello" {
		t.Fatalf("%q %v", b, err)
	}
	<-accepted
	if c, err := guestDial(t, g, netip.AddrPortFrom(gw, port+1)); err == nil {
		_ = c.Close()
		t.Fatal("the next port answers")
	}
	start := time.Now()
	n.Close()
	select {
	case <-served:
	default:
		t.Fatal("Close did not wait for the service")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Close took %s", d)
	}
}

func TestServicePorts(t *testing.T) {
	serve := func(context.Context, net.Listener) {}
	for _, s := range [][]Service{
		{{Port: 0, Serve: serve}},
		{{Port: 53, Serve: serve}},
		{{Port: 80}},
		{{Port: 80, Serve: serve}, {Port: 80, Serve: serve}},
	} {
		if (Config{Services: s}).Validate() == nil {
			t.Errorf("%+v passes", s)
		}
	}
	if err := (Config{Services: []Service{{Port: 80, Serve: serve}, {Port: 81, Serve: serve}}}).Validate(); err != nil {
		t.Error(err)
	}
}
