//go:build integration && windows

package broker

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/guestctl"
	"github.com/Higangssh/hyperbutler/internal/guid"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/spaceguard"
	"github.com/Higangssh/hyperbutler/internal/transport"
	"github.com/Higangssh/hyperbutler/internal/vm"
	"github.com/Higangssh/hyperbutler/internal/vmtemplate"
)

// TestHCSPolicyGate boots a real VM with a guest policy hash on its command line (ADR
// 0013, phase 2) and checks the guest's side of the gate:
//   - with daemon.json delivered but no policy document, dockerd does not answer
//     /_ping for 60 s (the init has no timeout fallback with a hash);
//   - a document with another hash is refused (PolicyMismatch);
//   - once the document with the command line's hash is sent, dockerd starts.
//
// It needs a guest image built from this tree (HYPERBUTLER_TEST_IMAGE_DIR), HCS access
// and HYPERBUTLER_TEST_BROKER_HCS=1, as TestHCSBackendBoots does.
func TestHCSPolicyGate(t *testing.T) {
	imageDir := os.Getenv("HYPERBUTLER_TEST_IMAGE_DIR")
	if os.Getenv("HYPERBUTLER_TEST_BROKER_HCS") != "1" || imageDir == "" {
		t.Skip("set HYPERBUTLER_TEST_BROKER_HCS=1 and HYPERBUTLER_TEST_IMAGE_DIR to boot a VM")
	}
	doc, err := (&policy.GuestDoc{BlockImageLoad: true}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	other, err := (&policy.GuestDoc{Mirrors: &[]string{}}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	sid := currentSID(t)
	dir := goodDir(t)
	if err := vm.CreateSparseVHDX(filepath.Join(dir, DataDiskName), 64<<30); err != nil {
		t.Fatal(err)
	}
	be, err := NewHCSBackend(HCSConfig{StateDir: t.TempDir(), AllowUnpinned: true, Logf: t.Logf, imageDir: imageDir})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	ctx := context.Background()
	st, err := be.Start(ctx, VMSpec{Owner: sid, CPUs: 2, MemoryMB: 2048, DataDir: &DataDir{h: dataDirHandle(t, dir)},
		BlankDisk: true, DaemonConfig: true, PolicyHash: policy.HashOf(doc)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = be.Stop(ctx, VMKey{Owner: sid}, true) }()
	if st.PolicyHash != policy.HashOf(doc) {
		t.Fatalf("status %+v", st)
	}
	vmid := guid.FromArray(st.ID)

	// The control channel: a budget (or hyperbutlerd reserves the disk), daemon.json
	// ("none"), and no policy document yet. latest is the newest connection: the
	// supervisor reconnects if one drops during the wait.
	var latest atomic.Pointer[guestctl.Client]
	connected := make(chan struct{}, 1)
	sup := &guestctl.Supervisor{
		Dial: guestctl.HvsockDialer(vmid, st.Secret), DialTimeout: 400 * time.Millisecond, MaxBackoff: 2 * time.Second,
		Logf: t.Logf,
		OnConnect: func(ctx context.Context, c *guestctl.Client) {
			if c.Hello().Features&guestctl.FeaturePolicy == 0 {
				t.Error("the guest image does not advertise FeaturePolicy; build it from this tree")
			}
			if r, err := c.DaemonConfig(ctx, nil, false); err != nil || r.Code != guestctl.DaemonOK {
				t.Errorf("daemon.json: %+v, %v", r, err)
			}
			latest.Store(c)
			select {
			case connected <- struct{}{}:
			default:
			}
		},
	}
	sup.SetBudget(spaceguard.Budget{Unlimited: true})
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = sup.Run(sctx); close(done) }()
	defer func() { cancel(); <-done }()

	select {
	case <-connected:
	case <-time.After(60 * time.Second):
		t.Fatal("no control connection within 60 s")
	}
	target := transport.HvsockTarget{VMID: vmid, ServiceID: transport.VsockServiceID(vmtemplate.DockerPort), Secret: st.Secret}
	if up := pingWithin(t, target, 60*time.Second); up {
		t.Fatal("dockerd answered without the policy document")
	}
	c := latest.Load()
	if r, err := c.Policy(ctx, other); err != nil || r.Code != guestctl.PolicyMismatch {
		t.Fatalf("another document: %+v, %v", r, err)
	}
	if r, err := c.Policy(ctx, doc); err != nil || r.Code != guestctl.PolicyOK {
		t.Fatalf("the document: %+v, %v", r, err)
	}
	if !pingWithin(t, target, 90*time.Second) {
		t.Fatal("dockerd did not start after the policy document")
	}
	if r, err := latest.Load().Policy(ctx, doc); err != nil || r.Code != guestctl.PolicyOK {
		t.Fatalf("the document again: %+v, %v", r, err)
	}
}

// pingWithin reports whether dockerd answers /_ping through the guest agent within d.
func pingWithin(t *testing.T, target transport.HvsockTarget, d time.Duration) bool {
	t.Helper()
	dl := &transport.HvsockDialer{Target: target}
	for start := time.Now(); time.Since(start) < d; time.Sleep(500 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		conn, err := dl.DialContext(ctx)
		cancel()
		if err != nil {
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, err = conn.Write([]byte("GET /_ping HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n"))
		if err == nil {
			if resp, err := http.ReadResponse(bufio.NewReader(conn), nil); err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					_ = conn.Close()
					t.Logf("dockerd answered after %v", time.Since(start))
					return true
				}
			}
		}
		_ = conn.Close()
	}
	return false
}
