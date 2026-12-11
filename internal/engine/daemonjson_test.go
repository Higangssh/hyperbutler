package engine

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/daemoncfg"
	"github.com/Higangssh/hyperbutler/internal/guestctl"
)

// wire is what the guest is sent for the user's file s ("" for none): s with the
// build cache default (daemoncfg.WithDefaults).
func wire(s string) string {
	if s == "" {
		return string(daemoncfg.WithDefaults(nil))
	}
	return string(daemoncfg.WithDefaults([]byte(s)))
}

// fakeGuest accepts any daemon.json that does not contain "dockerd-refuses" and records
// what it got.
type fakeGuest struct {
	features guestctl.Features
	got      [][]byte
	restarts []bool
	rollback bool   // the next restart rolls back
	refuse   string // refuse any file that contains this too (a dockerd that refuses the default)
	err      error

	// The environment side (DockerdEnv).
	order      []string
	env        []byte
	envSet     bool
	envs       [][]byte
	running    bool // dockerd runs (after the first daemon.json delivery)
	dockerdPID int
}

func (g *fakeGuest) Hello() guestctl.HelloReply { return guestctl.HelloReply{Features: g.features} }

func (g *fakeGuest) DaemonConfig(_ context.Context, data []byte, restart bool) (guestctl.DaemonResult, error) {
	if g.err != nil {
		return guestctl.DaemonResult{}, g.err
	}
	g.got = append(g.got, bytes.Clone(data))
	g.restarts = append(g.restarts, restart)
	g.order = append(g.order, "daemon")
	if restart && g.running {
		g.dockerdPID++
	}
	g.running = true
	if !restart && bytes.Contains(data, []byte("dockerd-exits")) {
		// At boot: dockerd exits with the file, so the guest starts it without one.
		return guestctl.DaemonResult{Code: guestctl.DaemonRolledBack, Flags: guestctl.DaemonChanged | guestctl.DaemonRestarted, Message: "dockerd did not start"}, nil
	}
	if bytes.Contains(data, []byte("dockerd-refuses")) || g.refuse != "" && bytes.Contains(data, []byte(g.refuse)) {
		return guestctl.DaemonResult{Code: guestctl.DaemonRejected, Message: "unknown key \x1b[31m"}, nil
	}
	if restart && g.rollback {
		g.rollback = false
		return guestctl.DaemonResult{Code: guestctl.DaemonRolledBack, Flags: guestctl.DaemonChanged | guestctl.DaemonRestarted, Message: "dockerd did not start"}, nil
	}
	r := guestctl.DaemonResult{Flags: guestctl.DaemonChanged}
	if restart {
		r.Flags |= guestctl.DaemonRestarted
	}
	return r, nil
}

// DockerdEnv plays a guest whose dockerd restarts when the environment changes (the
// guest forces that while dockerd runs). It records the order of calls in g.order.
func (g *fakeGuest) DockerdEnv(_ context.Context, data []byte, restart bool) (guestctl.EnvResult, error) {
	if g.err != nil {
		return guestctl.EnvResult{}, g.err
	}
	g.order = append(g.order, "env")
	var r guestctl.EnvResult
	if !bytes.Equal(data, g.env) || g.envSet != (data != nil) {
		r.Flags |= guestctl.DaemonChanged
		if g.running {
			restart = true
		}
	}
	g.env, g.envSet = bytes.Clone(data), data != nil
	g.envs = append(g.envs, bytes.Clone(data))
	if restart && g.running {
		g.dockerdPID++
		r.Flags |= guestctl.DaemonRestarted
	}
	return r, nil
}

func newDaemonTest(t *testing.T) (*DaemonConfig, *fakeGuest, *[]DaemonState) {
	l := Layout{Home: testDir(t)}
	l.Data = l.Home
	var states []DaemonState
	dc := &DaemonConfig{Layout: l, GuestSubnet: netip.MustParsePrefix("192.168.127.0/24"), OnState: func(s DaemonState) {
		if err := s.Validate(); err != nil {
			t.Errorf("invalid state %+v: %v", s, err)
		}
		states = append(states, s)
	}}
	return dc, &fakeGuest{features: guestctl.FeatureDaemonConfig}, &states
}

func writeUser(t *testing.T, dc *DaemonConfig, s string) {
	t.Helper()
	if err := os.WriteFile(dc.Layout.DaemonConfigPath(), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonConfigBoot(t *testing.T) {
	ctx := context.Background()
	t.Run("none", func(t *testing.T) {
		dc, g, _ := newDaemonTest(t)
		dc.Connected(ctx, g)
		if len(g.got) != 1 || string(g.got[0]) != wire("") || g.restarts[0] {
			t.Fatalf("pushed %q %v", g.got, g.restarts)
		}
		if st := dc.State(); st.Source != DaemonNone || st.Error != "" || st.Generation != 1 {
			t.Fatalf("state %+v", st)
		}
	})
	t.Run("user file, byte for byte plus the build cache limit", func(t *testing.T) {
		dc, g, _ := newDaemonTest(t)
		user := "{\r\n  \"insecure-registries\" : [\"192.168.1.5:5000\"]\r\n}\r\n"
		writeUser(t, dc, user)
		dc.Connected(ctx, g)
		if len(g.got) != 1 || string(g.got[0]) != wire(user) {
			t.Fatalf("pushed %q", g.got)
		}
		st := dc.State()
		if st.Source != DaemonFile || st.Bytes != len(user) || st.SHA256 != digest([]byte(user)) {
			t.Fatalf("state %+v", st)
		}
		if b, _ := os.ReadFile(dc.Layout.DaemonAppliedPath()); string(b) != user {
			t.Fatalf("applied copy %q", b)
		}
		// A reconnect sends what is in effect, even if the user file changed meanwhile.
		writeUser(t, dc, `{"debug":true}`)
		dc.Connected(ctx, g)
		if len(g.got) != 2 || string(g.got[1]) != wire(user) || g.restarts[1] {
			t.Fatalf("reconnect pushed %q", g.got)
		}
	})
	t.Run("invalid user file keeps the previous one", func(t *testing.T) {
		dc, g, _ := newDaemonTest(t)
		prev := `{"debug":true}`
		if err := WriteFileAtomic(dc.Layout.DaemonAppliedPath(), []byte(prev)); err != nil {
			t.Fatal(err)
		}
		writeUser(t, dc, `{"hosts":["tcp://0.0.0.0:2375"]}`)
		dc.Connected(ctx, g)
		if len(g.got) != 1 || string(g.got[0]) != wire(prev) {
			t.Fatalf("pushed %q", g.got)
		}
		st := dc.State()
		if st.Source != DaemonPrevious || !strings.Contains(st.Error, "hyperbutler owns") || !strings.Contains(st.Error, "previous") {
			t.Fatalf("state %+v", st)
		}
		// The user's file is untouched.
		if b, _ := os.ReadFile(dc.Layout.DaemonConfigPath()); string(b) != `{"hosts":["tcp://0.0.0.0:2375"]}` {
			t.Fatalf("user file rewritten: %q", b)
		}
		if b, _ := os.ReadFile(dc.Layout.DaemonAppliedPath()); string(b) != prev {
			t.Fatalf("applied copy changed: %q", b)
		}
	})
	t.Run("dockerd refuses the user file", func(t *testing.T) {
		dc, g, _ := newDaemonTest(t)
		writeUser(t, dc, `{"dockerd-refuses":1}`)
		dc.Connected(ctx, g)
		if len(g.got) != 2 || string(g.got[1]) != wire("") {
			t.Fatalf("pushed %q", g.got)
		}
		st := dc.State()
		if st.Source != DaemonNone || !strings.Contains(st.Error, "unknown key") || strings.Contains(st.Error, "\x1b") {
			t.Fatalf("state %+v", st)
		}
	})
	t.Run("dockerd exits at boot", func(t *testing.T) {
		dc, g, _ := newDaemonTest(t)
		prev := `{"debug":true}`
		if err := WriteFileAtomic(dc.Layout.DaemonAppliedPath(), []byte(prev)); err != nil {
			t.Fatal(err)
		}
		writeUser(t, dc, `{"dockerd-exits":1}`)
		dc.Connected(ctx, g)
		// The user's file, then the previous one with a dockerd restart.
		if len(g.got) != 2 || string(g.got[1]) != wire(prev) || g.restarts[0] || !g.restarts[1] {
			t.Fatalf("pushed %q %v", g.got, g.restarts)
		}
		if st := dc.State(); st.Source != DaemonPrevious || !strings.Contains(st.Error, "did not start") {
			t.Fatalf("state %+v", st)
		}
		// Without a previous one, dockerd gets hyperbutler's defaults alone (a restart).
		dc2, g2, _ := newDaemonTest(t)
		writeUser(t, dc2, `{"dockerd-exits":1}`)
		dc2.Connected(ctx, g2)
		if len(g2.got) != 2 || string(g2.got[1]) != wire("") || !g2.restarts[1] {
			t.Fatalf("pushed %q %v", g2.got, g2.restarts)
		}
		if st := dc2.State(); st.Source != DaemonNone || st.Error == "" {
			t.Fatalf("state %+v", st)
		}
	})
	t.Run("old guest", func(t *testing.T) {
		dc, g, _ := newDaemonTest(t)
		g.features = 0
		writeUser(t, dc, `{"debug":true}`)
		dc.Connected(ctx, g)
		if len(g.got) != 0 || !strings.Contains(dc.State().Error, "does not support") {
			t.Fatalf("pushed %q, state %+v", g.got, dc.State())
		}
		if err := dc.Apply(ctx); err == nil || !strings.Contains(err.Error(), "does not support") {
			t.Fatalf("apply: %v", err)
		}
	})
}

func TestDaemonConfigApply(t *testing.T) {
	ctx := context.Background()
	dc, g, _ := newDaemonTest(t)
	if err := dc.Apply(ctx); !errors.Is(err, ErrNoGuest) {
		t.Fatalf("apply before a connection: %v", err)
	}
	dc.Connected(ctx, g)
	writeUser(t, dc, `{"insecure-registries":["10.1.2.3:5000"]}`)
	if err := dc.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	st := dc.State()
	if st.Source != DaemonFile || !st.Restarted || st.Error != "" || st.Applies != 2 || !g.restarts[len(g.restarts)-1] {
		t.Fatalf("state %+v", st)
	}
	// An owned key: nothing is sent, the previous file stays.
	n := len(g.got)
	writeUser(t, dc, `{"Data-Root":"/x"}`)
	if err := dc.Apply(ctx); err == nil || !strings.Contains(err.Error(), "hyperbutler owns") {
		t.Fatalf("owned key: %v", err)
	}
	if len(g.got) != n || dc.State().Source != DaemonFile || dc.State().SHA256 != st.SHA256 {
		t.Fatalf("an owned key was sent or changed the state: %+v", dc.State())
	}
	// Invalid JSON: the same.
	writeUser(t, dc, `{"debug": tru`)
	if err := dc.Apply(ctx); err == nil || !strings.Contains(err.Error(), "previous daemon.json stays") {
		t.Fatalf("bad JSON: %v", err)
	}
	// dockerd refuses it.
	writeUser(t, dc, `{"dockerd-refuses":true}`)
	if err := dc.Apply(ctx); err == nil || dc.State().SHA256 != st.SHA256 {
		t.Fatalf("refused: %v %+v", err, dc.State())
	}
	// dockerd does not come up with it: the guest rolled back.
	g.rollback = true
	writeUser(t, dc, `{"debug":true}`)
	if err := dc.Apply(ctx); err == nil || !strings.Contains(err.Error(), "did not start") || dc.State().SHA256 != st.SHA256 {
		t.Fatalf("rollback: %v %+v", err, dc.State())
	}
	if b, _ := os.ReadFile(dc.Layout.DaemonAppliedPath()); string(b) != `{"insecure-registries":["10.1.2.3:5000"]}` {
		t.Fatalf("applied copy %q", b)
	}
	// Removing the file applies "none" and forgets the copy.
	if err := os.Remove(dc.Layout.DaemonConfigPath()); err != nil {
		t.Fatal(err)
	}
	if err := dc.Apply(ctx); err != nil || dc.State().Source != DaemonNone {
		t.Fatalf("removal: %v %+v", err, dc.State())
	}
	if _, err := os.Stat(dc.Layout.DaemonAppliedPath()); !os.IsNotExist(err) {
		t.Fatal("applied copy kept")
	}
	// A transport error is reported, the state kept.
	g.err = errors.New("connection closed")
	writeUser(t, dc, `{}`)
	if err := dc.Apply(ctx); err == nil || dc.State().Source != DaemonNone {
		t.Fatalf("transport error: %v", err)
	}
}

func TestGuestText(t *testing.T) {
	if got := guestText("a\x1b[2Jb\u202ec\u200bd\ufeff"); got != `a\u001b[2Jb\u202ec\u200bd\ufeff` {
		t.Fatalf("%q", got)
	}
}

func TestDaemonStateValidate(t *testing.T) {
	ok := DaemonState{Source: DaemonFile, SHA256: digest([]byte("{}")), Bytes: 2}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*DaemonState){
		"source":       func(d *DaemonState) { d.Source = "x" },
		"none w/ hash": func(d *DaemonState) { d.Source = DaemonNone },
		"hash case":    func(d *DaemonState) { d.SHA256 = strings.ToUpper(d.SHA256) },
		"hash short":   func(d *DaemonState) { d.SHA256 = d.SHA256[:62] },
		"no bytes":     func(d *DaemonState) { d.Bytes = 0 },
		"bytes":        func(d *DaemonState) { d.Bytes = 1 << 20 },
		"error utf8":   func(d *DaemonState) { d.Error = "\xff" },
	} {
		c := ok
		mut(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted %+v", name, c)
		}
	}
}

// TestDaemonConfigDefaults: the build cache default (REQ-DISK-006) goes with every
// file, a user "builder" replaces it, and a dockerd that refuses it still starts.
func TestDaemonConfigDefaults(t *testing.T) {
	ctx := context.Background()
	t.Run("user builder wins", func(t *testing.T) {
		dc, g, _ := newDaemonTest(t)
		user := `{"builder":{"gc":{"enabled":false}}}`
		writeUser(t, dc, user)
		dc.Connected(ctx, g)
		if len(g.got) != 1 || string(g.got[0]) != user {
			t.Fatalf("pushed %q", g.got)
		}
	})
	t.Run("dockerd refuses the default", func(t *testing.T) {
		dc, g, _ := newDaemonTest(t)
		g.refuse = "defaultMaxUsedSpace"
		dc.Connected(ctx, g)
		if len(g.got) != 2 || string(g.got[0]) != wire("") || g.got[1] != nil {
			t.Fatalf("pushed %q", g.got)
		}
		if st := dc.State(); st.Source != DaemonNone || !strings.Contains(st.Error, "build cache limit") {
			t.Fatalf("state %+v", st)
		}
		// A reconnect sends what is in effect: no file.
		dc.Connected(ctx, g)
		if len(g.got) != 3 || g.got[2] != nil || g.restarts[2] {
			t.Fatalf("reconnect pushed %q %v", g.got, g.restarts)
		}
	})
	t.Run("apply compares what was sent", func(t *testing.T) {
		dc, g, _ := newDaemonTest(t)
		dc.Connected(ctx, g)
		writeUser(t, dc, `{"debug":true}`)
		if err := dc.Apply(ctx); err != nil {
			t.Fatal(err)
		}
		if n := len(g.got); string(g.got[n-1]) != wire(`{"debug":true}`) || !g.restarts[n-1] {
			t.Fatalf("apply pushed %q %v", g.got, g.restarts)
		}
	})
}

// TestDaemonConfigPolicy: every file sent has the policy's keys, and the state says so
// when the guest refused them all and dockerd runs without them.
func TestDaemonConfigPolicy(t *testing.T) {
	ctx := context.Background()
	keys := []daemoncfg.PolicyKey{{Key: "registry-mirrors", Policy: "RegistryMirrors", Value: []byte(`["https://m.corp"]`)}}

	dc, g, states := newDaemonTest(t)
	dc.Policy = keys
	writeUser(t, dc, `{"debug":true}`)
	dc.Connected(ctx, g)
	if last := g.got[len(g.got)-1]; !bytes.Contains(last, []byte("https://m.corp")) || !bytes.Contains(last, []byte(`"debug"`)) {
		t.Errorf("sent %s", last)
	}
	if st := (*states)[len(*states)-1]; st.PolicyMissing || st.Source != DaemonFile {
		t.Errorf("%+v", st)
	}

	// A user file that sets a held key is set aside; the policy's keys still go.
	dc, g, states = newDaemonTest(t)
	dc.Policy = keys
	writeUser(t, dc, `{"registry-mirrors":["https://mine"]}`)
	dc.Connected(ctx, g)
	last := g.got[len(g.got)-1]
	if bytes.Contains(last, []byte("mine")) || !bytes.Contains(last, []byte("https://m.corp")) {
		t.Errorf("sent %s", last)
	}
	if st := (*states)[len(*states)-1]; !strings.Contains(st.Error, "policy") || st.PolicyMissing {
		t.Errorf("%+v", st)
	}

	// dockerd refuses everything with the policy's keys: it runs without them, and says so.
	dc, g, states = newDaemonTest(t)
	dc.Policy = keys
	g.refuse = "m.corp"
	dc.Connected(ctx, g)
	if st := (*states)[len(*states)-1]; !st.PolicyMissing {
		t.Errorf("policy keys not in effect, state %+v", st)
	}
}
