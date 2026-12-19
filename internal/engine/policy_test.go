package engine

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/policy"
)

func boolp(b bool) *bool { return &b }

func TestSettingsWithPolicy(t *testing.T) {
	user := &Settings{HTTPProxy: "http://mine:1", NoProxy: ".mine", CAImport: boolp(false)}
	if got := user.WithPolicy(nil); got != user {
		t.Fatal("no policy: the same settings")
	}
	var none *Settings
	if none.WithPolicy(&policy.Policy{Mandatory: policy.Values{ProxyHTTP: policy.Str{Set: true}}}) != nil {
		t.Fatal("nil settings stay nil")
	}
	p := &policy.Policy{
		Mandatory: policy.Values{
			ProxyHTTP:          policy.Str{Set: true, V: "http://corp:3128"},
			ImportWindowsCA:    policy.Bool{Set: true, V: true},
			DisableUpdateCheck: policy.Bool{Set: true, V: true},
		},
		Recommended: policy.Values{
			ProxyHTTPS:   policy.Str{Set: true, V: "http://corp:3128"},
			ProxyNoProxy: policy.Str{Set: true, V: ".corp"},
		},
	}
	got := user.WithPolicy(p)
	if got.HTTPProxy != "http://corp:3128" {
		t.Errorf("mandatory proxy: %q", got.HTTPProxy)
	}
	if got.HTTPSProxy != "http://corp:3128" {
		t.Errorf("recommended proxy where the user set none: %q", got.HTTPSProxy)
	}
	if got.NoProxy != ".mine" {
		t.Errorf("the user's own value beats a recommended one: %q", got.NoProxy)
	}
	if !got.CAImported() || got.UpdateChecked() {
		t.Errorf("CA %v update %v", got.CAImported(), got.UpdateChecked())
	}
	// The user's settings are untouched.
	if user.HTTPProxy != "http://mine:1" || *user.CAImport || user.UpdateCheck != nil {
		t.Errorf("WithPolicy changed its receiver: %+v", user)
	}
	// A mandatory empty proxy means none, whatever the user set.
	p2 := &policy.Policy{Mandatory: policy.Values{ProxyHTTP: policy.Str{Set: true, V: ""}}}
	if got := user.WithPolicy(p2); got.HTTPProxy != "" {
		t.Errorf("mandatory empty: %q", got.HTTPProxy)
	}
}

func TestDaemonPolicy(t *testing.T) {
	p := &policy.Policy{Mandatory: policy.Values{
		RegistryMirrors:    policy.List{Set: true, V: []string{"https://m.corp"}},
		InsecureRegistries: policy.List{Set: true},
	}}
	keys := DaemonPolicy(p)
	if len(keys) != 2 || string(keys[0].Value) != `["https://m.corp"]` || string(keys[1].Value) != `[]` {
		t.Fatalf("%+v", keys)
	}
	if !strings.Contains(keys[0].Policy, `RegistryMirrors under HKLM\SOFTWARE\Policies\hyperbutler`) {
		t.Errorf("policy name %q", keys[0].Policy)
	}
	// An allow-list holds what the policy leaves out, as the guest does, and says so.
	p = &policy.Policy{Mandatory: policy.Values{
		RegistryAllowList: policy.List{Set: true, V: []string{"docker.io"}},
		RegistryMirrors:   policy.List{Set: true, V: []string{"https://m.corp"}},
	}}
	keys = DaemonPolicy(p)
	if len(keys) != 2 || string(keys[0].Value) != `["https://m.corp"]` || string(keys[1].Value) != `[]` ||
		!strings.HasPrefix(keys[0].Policy, "RegistryMirrors ") || !strings.HasPrefix(keys[1].Policy, "RegistryAllowList ") {
		t.Errorf("allow-list: %+v", keys)
	}
	if DaemonPolicy(&policy.Policy{}) != nil {
		t.Error("no policy, no keys")
	}
}

func TestPolicyAdmit(t *testing.T) {
	if PolicyAdmit(&policy.Policy{}) != nil {
		t.Fatal("nothing to check: no checker")
	}
	p := &policy.Policy{Mandatory: policy.Values{
		RegistryAllowList: policy.List{Set: true, V: []string{"docker.io", "registry.corp:5000"}},
		BlockImageLoad:    policy.Bool{Set: true, V: true},
	}}
	admit := PolicyAdmit(p)
	for _, tc := range []struct {
		method, target string
		refuse         string // substring of the refusal, "" to admit
	}{
		{"POST", "/v1.47/images/create?fromImage=alpine&tag=3.20", ""},
		{"POST", "/images/create?fromImage=docker.io%2Flibrary%2Falpine", ""},
		{"POST", "/v1.47/images/create?fromImage=registry.corp:5000/team/app", ""},
		{"POST", "/v1.47/images/create?fromImage=ghcr.io/o/r&tag=1", "registry ghcr.io is not allowed"},
		{"POST", "/v1.47/images/create?fromImage=ghcr.io%2Fo%2Fr", "registry ghcr.io is not allowed"},
		{"POST", "/v1.47/images/create?fromSrc=-&repo=x", "docker import is turned off"},
		// dockerd pulls when fromImage is set, whatever else the query has, and imports
		// otherwise.
		{"POST", "/v1.47/images/create?fromImage=ghcr.io/o/r&fromSrc=-", "registry ghcr.io is not allowed"},
		{"POST", "/v1.47/images/create?repo=x", "docker import is turned off"},
		{"POST", "/v1.47/images/load?quiet=1", "docker load is turned off"},
		{"POST", "/v1.47/images/ghcr.io/o/r/push?tag=1", "registry ghcr.io is not allowed"},
		{"POST", "/v1.47/images/registry.corp:5000/app/push", ""},
		{"POST", "/v1.47/plugins/pull?remote=evil.example/p", "registry evil.example is not allowed"},
		{"POST", "/v1.47/plugins/x/upgrade?remote=evil.example/p", "registry evil.example is not allowed"},
		{"GET", "/v1.47/images/create?fromImage=ghcr.io/o/r", ""},
		{"POST", "/v1.47/images/create", "docker import is turned off"}, // no fromImage: an import
		{"POST", "/v1.47/containers/create", ""},
	} {
		req, err := http.NewRequest(tc.method, "http://docker"+tc.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		err = admit(req)
		switch {
		case tc.refuse == "" && err != nil:
			t.Errorf("%s %s refused: %v", tc.method, tc.target, err)
		case tc.refuse != "" && (err == nil || !strings.Contains(err.Error(), tc.refuse)):
			t.Errorf("%s %s: %v, want %q", tc.method, tc.target, err, tc.refuse)
		case err != nil && !strings.Contains(err.Error(), `HKLM\SOFTWARE\Policies\hyperbutler`):
			t.Errorf("the refusal does not name the policy: %v", err)
		}
	}
	// Only an allow list, no load block: load goes through.
	only := PolicyAdmit(&policy.Policy{Mandatory: policy.Values{RegistryAllowList: policy.List{Set: true, V: []string{"docker.io"}}}})
	req, _ := http.NewRequest(http.MethodPost, "http://docker/images/load", nil)
	if err := only(req); err != nil {
		t.Errorf("load without BlockImageLoad: %v", err)
	}
}
