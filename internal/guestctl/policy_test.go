package guestctl

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
)

// policyHandler installs policy documents on top of the daemon.json handler.
type policyHandler struct {
	*daemonHandler
	pmu  sync.Mutex
	docs [][]byte
	res  PolicyResult
}

func (h *policyHandler) ApplyPolicy(_ context.Context, data []byte) PolicyResult {
	h.pmu.Lock()
	defer h.pmu.Unlock()
	h.docs = append(h.docs, bytes.Clone(data))
	return h.res
}

func TestPolicyMessages(t *testing.T) {
	for _, m := range []Msg{
		PolicyChunk{Offset: 0, Data: []byte("hyperbutler")},
		PolicyChunk{Offset: MaxPolicyDoc - 1, Data: []byte("x")},
		PolicyCommit{Size: MaxPolicyDoc, SHA256: [32]byte{1}},
		PolicyResult{Code: PolicyMismatch, Message: "hash"},
		PolicyResult{},
	} {
		f, err := Encode(5, m)
		if err != nil {
			t.Fatalf("%#v: %v", m, err)
		}
		seq, got, err := Decode(f[4:], dirOf(m))
		if err != nil || seq != 5 || !reflect.DeepEqual(got, m) {
			t.Fatalf("got %d %#v %v, want %#v", seq, got, err, m)
		}
	}
	for _, m := range []Msg{
		PolicyChunk{}, PolicyChunk{Offset: MaxPolicyDoc, Data: []byte("x")},
		PolicyCommit{Size: MaxPolicyDoc + 1}, PolicyResult{Code: maxPolicyCode + 1},
	} {
		if _, err := Encode(1, m); err == nil {
			t.Errorf("Encode(%#v) succeeded", m)
		}
	}
	// A commit with flags, or a result with flags or a duration, is not canonical.
	for _, m := range []Msg{
		DaemonCommit{Size: 1, Flags: DaemonRestart},
		DaemonResult{Flags: DaemonChanged},
		DaemonResult{Duration: 5e6},
	} {
		f, err := Encode(1, m)
		if err != nil {
			t.Fatal(err)
		}
		dir := FromHost
		switch m.(type) {
		case DaemonCommit:
			f[5] = byte(TPolicyCommit)
		default:
			f[5], dir = byte(RPolicy), FromGuest
		}
		if _, got, err := Decode(f[4:], dir); !errors.Is(err, ErrMalformed) {
			t.Errorf("decoded %#v from %#v", got, m)
		}
	}
}

// TestPolicyTransfer sends a 1 MiB document; a guest without FeaturePolicy is never
// sent a policy frame.
func TestPolicyTransfer(t *testing.T) {
	h := &policyHandler{daemonHandler: &daemonHandler{fakeHandler: &fakeHandler{}}, res: PolicyResult{Code: PolicyMismatch, Message: "m"}}
	c, _ := startPairHandler(t, h, &Server{Features: FeaturePolicy})
	ctx := context.Background()
	big := bytes.Repeat([]byte("0123456789abcdef"), MaxPolicyDoc/16)
	r, err := c.Policy(ctx, big)
	if err != nil || r != h.res {
		t.Fatalf("%+v, %v", r, err)
	}
	h.pmu.Lock()
	if len(h.docs) != 1 || !bytes.Equal(h.docs[0], big) {
		t.Fatalf("documents: %d", len(h.docs))
	}
	h.pmu.Unlock()
	for _, bad := range [][]byte{nil, make([]byte, MaxPolicyDoc+1)} {
		if _, err := c.Policy(ctx, bad); err == nil {
			t.Fatalf("a %d-byte document was sent", len(bad))
		}
	}
	c2, _ := startPairHandler(t, h, &Server{Features: FeatureDaemonConfig})
	var re *RefusedError
	if _, err := c2.Policy(ctx, []byte("doc")); !errors.As(err, &re) || re.Code != ErrUnsupported {
		t.Fatalf("err = %v", err)
	}
}
