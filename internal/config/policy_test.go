package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

func TestPolicyKeys(t *testing.T) {
	p := &policy.Policy{
		Mandatory: policy.Values{
			ProxyHTTPS:         policy.Str{Set: true, V: "http://user:secret@corp:3128"},
			DisableUpdateCheck: policy.Bool{Set: true, V: true},
		},
		Recommended: policy.Values{
			ImportWindowsCA: policy.Bool{Set: true, V: false},
			ProxyNoProxy:    policy.Str{Set: true, V: ".corp"},
		},
	}
	e := Env{Home: t.TempDir(), HostCPUs: 4, Policy: p}
	s := &engine.Settings{Version: engine.SettingsVersion, DataDir: e.Home, DiskSize: engine.DefaultDiskSize, NoProxy: ".mine"}
	get := func(name string) Item {
		k, err := Lookup(name)
		if err != nil {
			t.Fatal(err)
		}
		return k.Get(s, e)
	}
	if it := get("proxy.https"); it.Source != SourcePolicy || strings.Contains(it.Value, "secret") || !strings.Contains(it.Policy, "ProxyHttps") {
		t.Errorf("mandatory proxy: %+v (secret must stay redacted)", it)
	}
	if it := get("updateCheck"); it.Source != SourcePolicy || it.Value != "false" {
		t.Errorf("DisableUpdateCheck=1 is updateCheck false: %+v", it)
	}
	if it := get("ca.import"); it.Source != SourceRecommended || it.Value != "false" {
		t.Errorf("recommended with no user value: %+v", it)
	}
	if it := get("proxy.noProxy"); it.Source != SourceFile || it.Value != ".mine" {
		t.Errorf("the user's own value beats a recommended one: %+v", it)
	}
	if it := get("memory"); it.Policy != "" {
		t.Errorf("a key no policy covers: %+v", it)
	}

	for _, name := range []string{"proxy.https", "updateCheck"} {
		k, _ := Lookup(name)
		if !k.Locked(e) {
			t.Errorf("%s not locked", name)
		}
		if _, err := k.Set(s, "true", e); !errors.Is(err, ErrPolicy) || !strings.Contains(err.Error(), `HKLM\SOFTWARE\Policies\hyperbutler`) {
			t.Errorf("set %s: %v", name, err)
		}
		if _, err := k.Unset(s, e); !errors.Is(err, ErrPolicy) {
			t.Errorf("unset %s: %v", name, err)
		}
	}
	// A recommended key stays the user's to change.
	k, _ := Lookup("ca.import")
	if k.Locked(e) {
		t.Error("recommended is not locked")
	}
	if _, err := k.Set(s, "true", e); err != nil {
		t.Errorf("set a recommended key: %v", err)
	}
}
