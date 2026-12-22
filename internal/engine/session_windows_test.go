//go:build windows

package engine

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// TestCutNetwork: a session's network ends without a word to the VM, for good, and Close still
// works after it (REQ-SBX-012).
func TestCutNetwork(t *testing.T) {
	g, _, _ := netDoc(t, NetConfig{NoDiag: true})
	m := &fakeMachine{}
	ctx, cancel := context.WithCancel(context.Background())
	s := &SessionVM{Lease: &hcsLease{m: m, revoke: func() {}, gone: make(chan struct{})}, net: g, stop: cancel}
	guest, host := net.Pipe()
	served := make(chan error, 1)
	go func() { served <- g.st.ServeOffload(host) }()
	if _, err := guest.Read(make([]byte, 64)); err != nil { // the stack's hello
		t.Fatal(err)
	}

	s.CutNetwork()
	s.CutNetwork()
	_ = guest.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.Copy(io.Discard, guest); err != nil {
		t.Fatalf("the guest's link is still open: %v", err)
	}
	<-served
	guest, host = net.Pipe()
	go func() { _, _ = io.Copy(io.Discard, guest) }()
	if err := g.st.ServeOffload(host); err == nil {
		t.Fatal("the guest got a new link")
	}
	if _, _, n := m.counts(); n != 0 || ctx.Err() == nil {
		t.Fatalf("%d calls to end the VM; the network's context: %v", n, ctx.Err())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
