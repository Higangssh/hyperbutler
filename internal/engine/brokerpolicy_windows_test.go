//go:build windows

package engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/broker/proto"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// bootPolicy boots through the fake broker c with a policy source that returns docs[0],
// then docs[1], ... on each read (the last one repeating).
func bootPolicy(t *testing.T, c *fakeBrokerClient, docs ...[]byte) (RuntimeInfo, int, error) {
	t.Helper()
	saved := dialBroker
	dialBroker = func(context.Context, string) (brokerClient, error) { return c, nil }
	t.Cleanup(func() { dialBroker = saved })
	p := &brokerProvider{pipe: `\\.\pipe\x`, dataDir: t.TempDir(), log: slog.New(slog.DiscardHandler), poll: 1 << 40}
	reads := 0
	bs := BootSpec{CPUs: 1, MemoryMB: 1024, Policy: func() ([]byte, error) {
		d := docs[min(reads, len(docs)-1)]
		reads++
		return d, nil
	}}
	l, info, err := p.Boot(context.Background(), bs)
	if err == nil {
		t.Cleanup(func() { _ = l.Close() })
	}
	return info, reads, err
}

func encodedDoc(t *testing.T, d *policy.GuestDoc) []byte {
	t.Helper()
	b, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBrokerPolicyEnforced(t *testing.T) {
	doc := encodedDoc(t, &policy.GuestDoc{BlockImageLoad: true})
	c := &fakeBrokerClient{state: proto.StateRunning, caps: proto.CapPolicy1, brokerHashes: []policy.Hash{policy.HashOf(doc)}}
	info, reads, err := bootPolicy(t, c, doc)
	if err != nil {
		t.Fatal(err)
	}
	if reads != 1 || !bytes.Equal(info.PolicyDoc, doc) || info.PolicyHash != policy.HashOf(doc) || info.PolicyAdvisory {
		t.Fatalf("reads %d, info %+v", reads, info)
	}
	if len(c.starts) != 1 || c.starts[0].Features&proto.FeaturePolicy == 0 || c.starts[0].PolicyHash != policy.HashOf(doc) {
		t.Fatalf("starts %+v", c.starts)
	}
}

// No document: the start still says the client delivers documents, with no hash, so a
// broker that has one refuses it rather than boot a VM that waits forever.
func TestBrokerPolicyNone(t *testing.T) {
	c := &fakeBrokerClient{state: proto.StateRunning, caps: proto.CapPolicy1}
	info, _, err := bootPolicy(t, c, nil)
	if err != nil || info.PolicyDoc != nil || !info.PolicyHash.IsZero() {
		t.Fatalf("%+v, %v", info, err)
	}
	if c.starts[0].Features&proto.FeaturePolicy == 0 || !c.starts[0].PolicyHash.IsZero() {
		t.Fatalf("start %+v", c.starts[0])
	}
}

// The policy changed since the engine read it: the start fails with a clear code, and
// nothing is retried with a policy the engine's own checks do not use.
func TestBrokerPolicyChanged(t *testing.T) {
	old := encodedDoc(t, &policy.GuestDoc{BlockImageLoad: true})
	cur := encodedDoc(t, &policy.GuestDoc{Mirrors: &[]string{}})
	c := &fakeBrokerClient{state: proto.StateRunning, caps: proto.CapPolicy1, brokerHashes: []policy.Hash{policy.HashOf(cur)}}
	_, reads, err := bootPolicy(t, c, old)
	var ce *CodedError
	if !errors.As(err, &ce) || ce.Code != CodePolicyChanged || len(c.starts) != 1 || reads != 1 {
		t.Fatalf("err %v, starts %d, reads %d", err, len(c.starts), reads)
	}
}

// A reply whose hash is not the one asked for ends the boot before a lease exists.
func TestBrokerPolicyReplyHash(t *testing.T) {
	doc := encodedDoc(t, &policy.GuestDoc{BlockImageLoad: true})
	c := &fakeBrokerClient{state: proto.StateRunning, caps: proto.CapPolicy1, brokerHashes: []policy.Hash{policy.HashOf(doc)}, replyHash: &policy.Hash{2}}
	_, _, err := bootPolicy(t, c, doc)
	var ce *CodedError
	if !errors.As(err, &ce) || ce.Code != CodePolicyChanged || !c.closed {
		t.Fatalf("err %v, closed %v", err, c.closed)
	}
}

// A broker from before phase 2: a plain start, and the policy is advisory.
func TestBrokerPolicyOldBroker(t *testing.T) {
	doc := encodedDoc(t, &policy.GuestDoc{BlockImageLoad: true})
	c := &fakeBrokerClient{state: proto.StateRunning}
	info, _, err := bootPolicy(t, c, doc)
	if err != nil {
		t.Fatal(err)
	}
	if !info.PolicyAdvisory || info.PolicyDoc != nil || c.starts[0].Features&proto.FeaturePolicy != 0 {
		t.Fatalf("info %+v, start %+v", info, c.starts[0])
	}
}
