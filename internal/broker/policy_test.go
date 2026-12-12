//go:build windows

package broker

import (
	"errors"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/broker/proto"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// fakePolicy is a PolicySource with a fixed policy and fixed stores.
type fakePolicy struct {
	pol   *policy.Policy
	roots policy.Roots
	err   error
	reads int
}

func (f *fakePolicy) Load() *policy.Policy { f.reads++; return f.pol }
func (f *fakePolicy) Roots() (policy.Roots, error) {
	return f.roots, f.err
}

func allowList(hosts ...string) *policy.Policy {
	return &policy.Policy{Mandatory: policy.Values{RegistryAllowList: policy.List{Set: true, V: hosts}}}
}

func docHash(t *testing.T, f *fakePolicy) policy.Hash {
	t.Helper()
	d, err := f.pol.GuestDoc(f.Roots)
	if err != nil || d == nil {
		t.Fatalf("document: %+v, %v", d, err)
	}
	b, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return policy.HashOf(b)
}

// CapPolicy1 comes in a capabilities reply, only from a broker that reads the policy;
// the version reply stays as protocol 1 had it (an older client refuses unknown tags).
func TestCapabilitiesAdvertisePolicy(t *testing.T) {
	s, _ := newTestServer(t, Config{Policy: &fakePolicy{pol: &policy.Policy{}}})
	if r := call1(t, s, &localPeer{sid: sidA}, proto.Request{Op: proto.OpCapabilities}); r.Capabilities&proto.CapPolicy1 == 0 {
		t.Fatalf("capabilities reply %+v", r)
	}
	if r := call1(t, s, &localPeer{sid: sidA}, proto.Request{Op: proto.OpVersion}); r.Capabilities != 0 {
		t.Fatalf("version reply %+v", r)
	}
	s, _ = newTestServer(t, Config{})
	if r := call1(t, s, &localPeer{sid: sidA}, proto.Request{Op: proto.OpCapabilities}); r.Capabilities != 0 {
		t.Fatalf("no policy source: capabilities reply %+v", r)
	}
}

// A start with the broker's own hash boots with it on the VM and in the status; every
// refusal comes before the backend is asked to start anything.
func TestStartPolicy(t *testing.T) {
	src := &fakePolicy{pol: allowList("ghcr.io"), roots: policy.Roots{Trusted: [][]byte{{1}}}}
	want := docHash(t, src)
	start := proto.Request{Op: proto.OpStart, Features: proto.FeaturePolicy | proto.FeatureDaemonConfig, PolicyHash: want}

	s, be := newTestServer(t, Config{validateDataDir: acceptAll, Policy: src})
	ss := openSession(t, s, &localPeer{sid: sidA})
	wantOK(t, ss.do(proto.Request{Op: proto.OpSetDataLocation, Handle: tempDirHandle(t)}), proto.OpSetDataLocation)

	other := start
	other.PolicyHash = policy.Hash{1}
	wantCode(t, ss.do(other), proto.CodePolicyChanged)
	none := start
	none.PolicyHash = policy.Hash{}
	wantCode(t, ss.do(none), proto.CodePolicyChanged)
	// A client without FeaturePolicy predates the policy codes: protocol 1's code.
	wantCode(t, ss.do(proto.Request{Op: proto.OpStart}), proto.CodeAccessDenied)
	wantCode(t, ss.do(proto.Request{Op: proto.OpStart, Features: proto.FeaturePolicy}), proto.CodePolicyChanged)
	if be.Starts[sidA] != 0 {
		t.Fatal("a refused start booted a VM")
	}

	r := ss.do(start)
	wantOK(t, r, proto.OpStart)
	if r.PolicyHash != want {
		t.Fatalf("start reply hash %x, want %x", r.PolicyHash, want)
	}
	if st := ss.do(proto.Request{Op: proto.OpStatus}); st.PolicyHash != want {
		t.Fatalf("status hash %x", st.PolicyHash)
	}
	ss.close()
}

func TestStartPolicyRefusals(t *testing.T) {
	big := make([][]byte, 1000)
	for i := range big {
		big[i] = append([]byte{byte(i >> 8), byte(i)}, make([]byte, 1200)...)
	}
	for name, c := range map[string]struct {
		src  *fakePolicy
		req  proto.Request
		code proto.Code
	}{
		"invalid": {&fakePolicy{pol: &policy.Policy{Errors: []policy.KeyError{{Name: policy.NameRegistryAllowList, Err: "bad"}}}},
			proto.Request{Op: proto.OpStart, Features: proto.FeaturePolicy}, proto.CodePolicyInvalid},
		"too large": {&fakePolicy{pol: allowList("ghcr.io"), roots: policy.Roots{Trusted: big}},
			proto.Request{Op: proto.OpStart, Features: proto.FeaturePolicy}, proto.CodePolicyTooLarge},
		"store error": {&fakePolicy{pol: allowList("ghcr.io"), err: errors.New("denied")},
			proto.Request{Op: proto.OpStart, Features: proto.FeaturePolicy}, proto.CodeInternal},
		"sandbox off": {&fakePolicy{pol: &policy.Policy{Mandatory: policy.Values{DisableSandbox: policy.Bool{Set: true, V: true}}}},
			proto.Request{Op: proto.OpStart, Slot: 1, Features: proto.FeaturePolicy}, proto.CodePolicyDenied},
		"sandbox, invalid policy": {&fakePolicy{pol: &policy.Policy{Errors: []policy.KeyError{{Name: policy.NameDisableSandbox, Err: "bad"}}}},
			proto.Request{Op: proto.OpStart, Slot: 1, Features: proto.FeaturePolicy}, proto.CodePolicyInvalid},
		// Without FeaturePolicy every refusal uses a code protocol 1 has.
		"old client, sandbox off": {&fakePolicy{pol: &policy.Policy{Mandatory: policy.Values{DisableSandbox: policy.Bool{Set: true, V: true}}}},
			proto.Request{Op: proto.OpStart, Slot: 1}, proto.CodeAccessDenied},
		"old client, invalid": {&fakePolicy{pol: &policy.Policy{Errors: []policy.KeyError{{Name: policy.NameRegistryAllowList, Err: "bad"}}}},
			proto.Request{Op: proto.OpStart}, proto.CodeAccessDenied},
		"old client, too large": {&fakePolicy{pol: allowList("ghcr.io"), roots: policy.Roots{Trusted: big}},
			proto.Request{Op: proto.OpStart}, proto.CodeAccessDenied},
		"old client, hash": {&fakePolicy{pol: allowList("ghcr.io")},
			proto.Request{Op: proto.OpStart}, proto.CodeAccessDenied},
	} {
		t.Run(name, func(t *testing.T) {
			s, be := newTestServer(t, Config{validateDataDir: acceptAll, Policy: c.src})
			ss := openSession(t, s, &localPeer{sid: sidA})
			wantOK(t, ss.do(proto.Request{Op: proto.OpSetDataLocation, Handle: tempDirHandle(t)}), proto.OpSetDataLocation)
			wantCode(t, ss.do(c.req), c.code)
			if be.Starts[sidA] != 0 {
				t.Fatal("a refused start booted a VM")
			}
			ss.close()
		})
	}
}

// Without a policy document a start works with or without FeaturePolicy, the VM gets
// no hash, and the policy is read again at every start.
func TestStartNoPolicy(t *testing.T) {
	src := &fakePolicy{pol: &policy.Policy{Mandatory: policy.Values{DisableUpdateCheck: policy.Bool{Set: true, V: true}}}}
	s, _ := newTestServer(t, Config{validateDataDir: acceptAll, Policy: src})
	for _, req := range []proto.Request{{Op: proto.OpStart}, {Op: proto.OpStart, Features: proto.FeaturePolicy}} {
		ss := openSession(t, s, &localPeer{sid: sidA})
		wantOK(t, ss.do(proto.Request{Op: proto.OpSetDataLocation, Handle: tempDirHandle(t)}), proto.OpSetDataLocation)
		r := ss.do(req)
		wantOK(t, r, proto.OpStart)
		if !r.PolicyHash.IsZero() {
			t.Fatalf("hash %x without a document", r.PolicyHash)
		}
		wantOK(t, ss.do(proto.Request{Op: proto.OpStop, Force: true}), proto.OpStop)
		ss.close()
	}
	if src.reads != 2 {
		t.Fatalf("policy read %d times for 2 starts", src.reads)
	}
	// A broker without a policy source refuses a client that brings a hash.
	s, _ = newTestServer(t, Config{validateDataDir: acceptAll})
	ss := openSession(t, s, &localPeer{sid: sidA})
	wantOK(t, ss.do(proto.Request{Op: proto.OpSetDataLocation, Handle: tempDirHandle(t)}), proto.OpSetDataLocation)
	wantCode(t, ss.do(proto.Request{Op: proto.OpStart, Features: proto.FeaturePolicy, PolicyHash: policy.Hash{1}}), proto.CodePolicyChanged)
	ss.close()
}
