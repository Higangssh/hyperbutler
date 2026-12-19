//go:build integration && windows

package engine

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/dockerenv"
	"github.com/Higangssh/hyperbutler/internal/policy"
	"github.com/Higangssh/hyperbutler/internal/winipc"
)

// TestHCSBlockImageLoad boots a VM whose policy has BlockImageLoad and nothing else
// (REQ-POL-004, ADR 0013 phase 2): docker load and docker import are refused in the
// guest, also from a container that has the Docker socket, and what else streams
// through dockerd's API works. The engine's own check (PolicyAdmit) is off.
//
// It needs what TestHCSRegistryGate needs. Last run on Windows 11 Home 26300.
func TestHCSBlockImageLoad(t *testing.T) {
	image := policyTestImage(t)
	doc, err := (&policy.GuestDoc{BlockImageLoad: true}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	vm := bootPolicyVM(t, image, doc, &policy.Policy{}, &dockerenv.Doc{})
	ok, refused := vm.ok, vm.refused
	const named = "is turned off by your organization's policy (BlockImageLoad"

	ok("pull", "", "pull", "-q", "alpine:3.20")
	ok("pull", "", "pull", "-q", "docker:29-cli")
	tar := filepath.Join(t.TempDir(), "a.tar")
	ok("save", "", "save", "-o", tar, "alpine:3.20")
	if fi, err := os.Stat(tar); err != nil || fi.Size() < 1<<20 {
		t.Errorf("saved image: %v %v", fi, err)
	}
	refused("load", "docker load "+named, "", "load", "-i", tar)
	refused("import", "docker import "+named, "", "import", tar, "x")
	refused("import of a URL", "docker import "+named, "", "import", "http://example.com/x.tar", "x")
	sock := []string{"run", "--rm", "-v", "/var/run/docker.sock:/var/run/docker.sock", "docker:29-cli", "sh", "-c"}
	refused("load in a container", "docker load "+named, "", append(sock, "docker save alpine:3.20 | docker load")...)
	refused("a plugin with the check's name", "must be lowercase", "", append(sock, "mkdir -p /p/rootfs && echo '{}' >/p/config.json && docker plugin create HyperbutlerPolicy /p")...)

	// Requests no docker CLI sends.
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return winipc.DialPipe(ctx, vm.pipe)
	}}}
	defer hc.CloseIdleConnections()
	for _, r := range []struct{ uri, ctype, body string }{
		{"/images/lo%61d", "application/x-tar", "x"},
		{"/v1.56/images/create?fromImage=alpine", "application/x-www-form-urlencoded", "fromImage=&fromSrc=http://example.com/x.tar"},
	} {
		resp, err := hc.Post("http://docker"+r.uri, r.ctype, strings.NewReader(r.body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), named) {
			t.Errorf("%s: %s %s", r.uri, resp.Status, b)
		}
	}

	// dockerd passes every answer through the check's plumbing: streams and hijacked
	// connections still work.
	if out := ok("stdin", "hello", "run", "--rm", "-i", "alpine:3.20", "sh", "-c", "cat; echo , bye"); out != "hello, bye" {
		t.Errorf("run -i: %q", out)
	}
	ok("run -d", "", "run", "-d", "--name", "c1", "alpine:3.20", "sh", "-c", "for i in 1 2 3; do echo l$i; sleep 1; done; sleep 600")
	if out := ok("exec", "in", "exec", "-i", "c1", "cat"); out != "in" {
		t.Errorf("exec -i: %q", out)
	}
	ok("cp", "", "cp", "c1:/etc/passwd", filepath.Join(t.TempDir(), "passwd"))
	ok("stats", "", "stats", "--no-stream", "c1")
	ok("build", "FROM alpine:3.20\nRUN seq 100000 >/x\n", "build", "-q", "--no-cache", "-t", "b", "-")
	ok("buildx --load", "FROM alpine:3.20\nRUN true\n", "buildx", "build", "-q", "--load", "-t", "b2", "-")
	ok("the loaded image", "", "run", "--rm", "b2", "true")
	// More than the 64 KiB dockerd keeps of an answer, and a request near its 4 MiB limit.
	envs := filepath.Join(t.TempDir(), "env")
	var env strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&env, "K%d=%s\n", i, strings.Repeat("x", 1000))
	}
	if err := os.WriteFile(envs, []byte(env.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	ok("a large request", "", "create", "--name", "big", "--env-file", envs, "alpine:3.20")
	if out := ok("a large answer", "", "inspect", "big"); len(out) < 3_000_000 {
		t.Errorf("inspect: %d bytes", len(out))
	}
	if err := firstLogLine(hc, 5*time.Second); err != nil {
		t.Errorf("logs -f: %v", err)
	}

	// A hyperbutlerd that died: the check comes back on the same socket.
	ok("kill hyperbutlerd", "", "run", "--rm", "--privileged", "--pid=host", "alpine:3.20", "sh", "-c", "kill -9 $(pidof hyperbutlerd)")
	refused("load during a restart", "docker load "+named, "", "load", "-i", tar)
	time.Sleep(5 * time.Second) // the disk guard holds all space until the host reconnects
	ok("after a restart", "", "run", "--rm", "alpine:3.20", "true")
	refused("load after a restart", "docker load "+named, "", "load", "-i", tar)

	t0 := time.Now()
	const n = 200
	for range n {
		resp, err := hc.Get("http://docker/_ping")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	t.Logf("GET /_ping with the check: %v each", time.Since(t0)/n)
}

// firstLogLine follows the logs of the container c1, which keeps running: its first line
// must arrive, not wait for the stream's end.
func firstLogLine(hc *http.Client, within time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/containers/c1/logs?follow=1&stdout=1", nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, err = io.ReadFull(resp.Body, make([]byte, 11)) // a frame's 8-byte header and "l1\n"
	return err
}
