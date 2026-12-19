//go:build integration && windows

package engine

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Higangssh/hyperbutler/internal/dockerenv"
	"github.com/Higangssh/hyperbutler/internal/netstack"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// TestHCSRegistryGate boots a VM whose policy has a registry allow-list and runs the
// docker CLI against it (REQ-POL-002, ADR 0013 phase 2): pulls from the allowed
// registries work, every other way dockerd has to a registry is refused, and what is
// not dockerd's own traffic (containers, published ports, container DNS) is not
// touched. The engine's own checks (PolicyAdmit) are off, as with a client of the
// user's: only the guest enforces.
//
// It needs a guest image built from this tree (HYPERBUTLER_TEST_IMAGE_DIR), HCS access,
// a docker CLI on PATH and the internet. Last run on Windows 11 Home 26300.
func TestHCSRegistryGate(t *testing.T) {
	image := policyTestImage(t)
	allow := []string{"docker.io", "ghcr.io", "quay.io", "mcr.microsoft.com", "public.ecr.aws", spoofed, "localhost:5001"}
	// Any insecure registry makes dockerd look every registry's name up (see spoofed).
	insecure := []string{"10.99.0.0/16"}
	doc, err := (&policy.GuestDoc{Allow: &allow, Insecure: &insecure}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	cert, key := selfSigned(t, spoofed)
	b, err := base64.StdEncoding.DecodeString(cert)
	if err != nil {
		t.Fatal(err)
	}
	userCA := string(b)
	if err := (&dockerenv.Doc{CACerts: userCA}).Validate(); err != nil {
		t.Fatal(err)
	}
	p := &policy.Policy{}
	p.Mandatory.RegistryAllowList = policy.List{Set: true, V: allow}
	p.Mandatory.InsecureRegistries = policy.List{Set: true, V: insecure}
	// The guest must give dockerd neither: NO_PROXY=*, and a CA of the user's, here the
	// spoofed registry's certificate itself.
	vm := bootPolicyVM(t, image, doc, p, &dockerenv.Doc{NoProxy: "*", CACerts: userCA})
	ok, refused := vm.ok, vm.refused
	const named = "is not allowed by your organization's policy (RegistryAllowList"

	for _, ref := range []string{"alpine:3.20", "nginx:alpine", "ghcr.io/linuxcontainers/alpine:latest", "quay.io/podman/hello:latest",
		"mcr.microsoft.com/cbl-mariner/distroless/minimal:2.0", "public.ecr.aws/docker/library/busybox:latest"} {
		ok("pull "+ref, "", "pull", "-q", ref)
	}
	refused("pull", "gcr.io:443 "+named, "", "pull", "gcr.io/distroless/static:latest")
	refused("run's pull", named, "", "run", "--rm", "registry.k8s.io/pause:3.10")
	refused("FROM", named, "FROM gcr.io/distroless/static\n", "build", "--no-cache", "-")
	refused("ADD url", named, "FROM alpine:3.20\nADD https://example.com/ /x\n", "build", "--no-cache", "-")

	// Containers are not dockerd.
	ok("RUN in a build", "FROM alpine:3.20\nRUN wget -qO- https://example.com >/dev/null\n", "build", "--no-cache", "-")
	ok("RUN on the host network", "FROM alpine:3.20\nRUN wget -qO- https://example.com >/dev/null\n", "build", "--no-cache", "--network=host", "-")
	ok("a container", "", "run", "--rm", "alpine:3.20", "wget", "-qO-", "https://example.com")
	ok("a container on the host network", "", "run", "--rm", "--network=host", "alpine:3.20", "wget", "-qO-", "https://example.com")
	ok("network", "", "network", "create", "n1")
	ok("published port", "", "run", "-d", "--name", "web", "--network", "n1", "-p", "18080:80", "nginx:alpine")
	ok("container DNS", "", "run", "--rm", "--network", "n1", "alpine:3.20", "sh", "-c", "wget -qO- http://web >/dev/null && nslookup example.com >/dev/null")
	if err := getOK("http://127.0.0.1:18080/"); err != nil {
		t.Errorf("published port from Windows: %v", err)
	}

	// Registries inside the guest: through docker-proxy on localhost, which Go's HTTP
	// clients never proxy, and on a container's own address.
	ok("registry", "", "run", "-d", "--name", "reg", "-p", "5000:5000", "-p", "5001:5000", "registry:2")
	ip := ok("registry address", "", "inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}", "reg")
	ok("the registry answers", "", "run", "--rm", "--network=host", "alpine:3.20", "wget", "-qO-", "http://127.0.0.1:5000/v2/")
	refused("localhost registry", "connection refused", "", "pull", "localhost:5000/x")
	ok("tag", "", "tag", "alpine:3.20", "localhost:5001/x")
	ok("push to an allowed localhost registry", "", "push", "-q", "localhost:5001/x")
	ok("pull from an allowed localhost registry", "", "pull", "-q", "localhost:5001/x")
	refused("container registry", named, "", "pull", ip+":5000/x")

	// An allowed name whose DNS answer is 127.0.0.1, and a registry there with a
	// certificate only the user trusts: dockerd must check it, and not trust it.
	ok("TLS registry", "", "run", "-d", "--name", "tls", "-p", "443:5000", "-e", "C="+cert, "-e", "K="+key,
		"-e", "REGISTRY_HTTP_TLS_CERTIFICATE=/c.pem", "-e", "REGISTRY_HTTP_TLS_KEY=/k.pem", "--entrypoint", "sh", "registry:2",
		"-c", `echo "$C" | base64 -d >/c.pem; echo "$K" | base64 -d >/k.pem; exec registry serve /etc/docker/registry/config.yml`)
	ok("the TLS registry answers", "", "run", "--rm", "--network=host", "alpine:3.20", "sh", "-c",
		"for i in 1 2 3 4 5 6 7 8 9 10; do wget -qO- --no-check-certificate https://"+spoofed+"/v2/ && exit 0; sleep 1; done; exit 1")
	refused("a spoofed registry", "certificate signed by unknown authority", "", "pull", spoofed+"/x")

	// A hyperbutlerd that died: the gate comes back on the same port, and dockerd is held
	// to it as before.
	ok("kill hyperbutlerd", "", "run", "--rm", "--privileged", "--pid=host", "alpine:3.20", "sh", "-c", "kill -9 $(pidof hyperbutlerd)")
	time.Sleep(5 * time.Second)
	ok("pull after a restart", "", "pull", "-q", "alpine:3.19")
	refused("pull after a restart", named, "", "pull", "gcr.io/distroless/static:latest")
	t.Log(ok("rules", "", "run", "--rm", "--privileged", "--pid=host", "alpine:3.20", "nsenter", "-t", "1", "-m", "-n", "sh", "-c",
		"iptables-save -c; ip6tables-save -c; cat /proc/$(pidof dockerd)/cgroup; ls /sys/fs/cgroup; grep VmRSS /proc/$(pidof hyperbutlerd)/status"))
}

// spoofed is a public name that resolves to 127.0.0.1, standing in for what the user's
// own DNS server could answer for any allowed registry.
const spoofed = "localtest.me"

// selfSigned returns a certificate for host and its key, as base64 of PEM.
func selfSigned(t *testing.T, host string) (cert, key string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	enc := func(typ string, b []byte) string {
		return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b}))
	}
	return enc("CERTIFICATE", der), enc("PRIVATE KEY", kb)
}

func getOK(u string) error {
	var err error
	for range 20 {
		var resp *http.Response
		if resp, err = http.Get(u); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("status %s", resp.Status)
		}
		time.Sleep(500 * time.Millisecond)
	}
	return err
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

var _ io.Writer = (*syncBuffer)(nil)

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// policyTestImage is the folder of the guest image the policy tests boot.
func policyTestImage(t *testing.T) string {
	t.Helper()
	image := os.Getenv("HYPERBUTLER_TEST_IMAGE_DIR")
	if os.Getenv("HYPERBUTLER_TEST_HCS") != "1" || image == "" {
		t.Skip("set HYPERBUTLER_TEST_HCS=1 and HYPERBUTLER_TEST_IMAGE_DIR to boot a VM")
	}
	return image
}

// policyVM is a running engine whose VM has a policy document.
type policyVM struct {
	t      *testing.T
	pipe   string
	docker func(stdin string, args ...string) (string, error)
}

// bootPolicyVM runs an engine on image until the test ends. The VM has the policy
// document doc; the engine gives dockerd p's daemon.json keys and the environment env,
// and checks no request itself.
func bootPolicyVM(t *testing.T, image string, doc []byte, p *policy.Policy, env *dockerenv.Doc) *policyVM {
	t.Helper()
	dir := t.TempDir()
	l := Layout{Home: dir, Data: filepath.Join(dir, "data")}
	if err := os.MkdirAll(l.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	pipe := fmt.Sprintf(`\\.\pipe\hyperbutler-regate-test-%d`, os.Getpid())
	con := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(con, nil))
	dc := &DaemonConfig{Layout: l, GuestSubnet: netstack.DefaultSubnet, Log: log, Policy: DaemonPolicy(p),
		Env: func() (*dockerenv.Doc, EnvState) { return env, EnvState{} }}
	ctx, cancel := context.WithCancel(context.Background())
	ready, ended := make(chan struct{}), make(chan error, 1)
	go func() {
		ended <- Run(ctx, Config{Image: filepath.Join(image, "image.json"), Pipe: pipe, MemoryMB: 3072, Disk: l, DiskSize: 64 << 30,
			Net: NetConfig{AutoPublish: true, NoDiag: true, HostGateway: &netstack.HostGateway{Enabled: true}}, DaemonConfig: dc,
			ConsoleLog: con, Logger: log, testPolicyDoc: doc,
			OnReady: func(context.Context, *Running) error { close(ready); return nil }})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-ended; err != nil {
			t.Errorf("engine: %v", err)
		}
		if t.Failed() {
			t.Logf("engine and guest console:\n%s", con.String())
		}
	})
	select {
	case <-ready:
	case err := <-ended:
		ended <- nil
		t.Fatalf("engine: %v", err)
	case <-time.After(2 * time.Minute):
		t.Fatal("not ready")
	}

	cfg := t.TempDir()
	vm := &policyVM{t: t, pipe: pipe}
	vm.docker = func(stdin string, args ...string) (string, error) {
		c, cancel := context.WithTimeout(ctx, 4*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(c, "docker", args...)
		cmd.Env = append(os.Environ(), "DOCKER_HOST=npipe:////./pipe/"+strings.TrimPrefix(pipe, `\\.\pipe\`), "DOCKER_CONTEXT=", "DOCKER_CONFIG="+cfg, "DOCKER_BUILDKIT=1")
		cmd.Stdin = strings.NewReader(stdin)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	// Some Windows setups keep buildx outside the CLI's default folders.
	if pl := os.Getenv("HYPERBUTLER_TEST_CLI_PLUGINS"); pl != "" {
		if err := os.WriteFile(filepath.Join(cfg, "config.json"), fmt.Appendf(nil, `{"cliPluginsExtraDirs":[%q]}`, pl), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return vm
}

// ok runs a docker command that must succeed and returns its output.
func (vm *policyVM) ok(name, stdin string, args ...string) string {
	vm.t.Helper()
	out, err := vm.docker(stdin, args...)
	if err != nil {
		vm.t.Errorf("%s: %v\n%s", name, err, out)
	}
	return strings.TrimSpace(out)
}

// refused runs a docker command that must fail with want in its output.
func (vm *policyVM) refused(name, want, stdin string, args ...string) {
	vm.t.Helper()
	out, err := vm.docker(stdin, args...)
	if err == nil || !strings.Contains(out, want) {
		vm.t.Errorf("%s: err=%v, want %q in:\n%s", name, err, want, out)
	}
}
