package daemoncfg

import (
	"encoding/json"
	"strings"
	"testing"
)

var mirrors = []PolicyKey{{Key: "registry-mirrors", Policy: "RegistryMirrors", Value: json.RawMessage(`["https://mirror.corp"]`)}}

func TestCheckRefusesPolicyKeys(t *testing.T) {
	for _, f := range []string{`{"registry-mirrors":[]}`, `{"Registry-Mirrors":["https://mine"]}`} {
		err := Check([]byte(f), Options{Policy: mirrors})
		if err == nil || !strings.Contains(err.Error(), "your organization's policy sets it (RegistryMirrors)") {
			t.Errorf("%s: %v", f, err)
		}
		if err := Check([]byte(f), Options{}); err != nil {
			t.Errorf("without the policy %s is fine: %v", f, err)
		}
	}
}

func TestCheckLeavesRoomForPolicy(t *testing.T) {
	big := []PolicyKey{{Key: "insecure-registries", Policy: "InsecureRegistries", Value: json.RawMessage(`["` + strings.Repeat("a", 1000) + `"]`)}}
	f := `{"debug":true,"labels":["` + strings.Repeat("x", MaxSize-DefaultsRoom-40) + `"]}`
	if err := Check([]byte(f), Options{}); err != nil {
		t.Fatalf("fits without a policy: %v", err)
	}
	if err := Check([]byte(f), Options{Policy: big}); err == nil {
		t.Fatal("a file that leaves no room for the policy was accepted")
	}
}

func TestWithPolicy(t *testing.T) {
	keys := append(mirrors, PolicyKey{Key: "insecure-registries", Value: json.RawMessage(`[]`)})
	for in, want := range map[string]string{
		"":                  "{\"registry-mirrors\":[\"https://mirror.corp\"],\"insecure-registries\":[]}\n",
		"{}":                `{"registry-mirrors":["https://mirror.corp"],"insecure-registries":[]}`,
		`{"debug": true }`:  `{"debug": true ,"registry-mirrors":["https://mirror.corp"],"insecure-registries":[]}`,
		"{\n \"a\": 1\n}\n": "{\n \"a\": 1\n,\"registry-mirrors\":[\"https://mirror.corp\"],\"insecure-registries\":[]}\n",
	} {
		var b []byte
		if in != "" {
			b = []byte(in)
		}
		got := WithPolicy(b, keys)
		if string(got) != want {
			t.Errorf("WithPolicy(%q) = %q, want %q", in, got, want)
		}
		if err := Check(got, Options{}); err != nil {
			t.Errorf("the result is not a valid daemon.json: %v", err)
		}
		// The build cache default still goes in after the policy.
		if d := WithDefaults(got); !strings.Contains(string(d), `"gc"`) {
			t.Errorf("defaults after policy: %s", d)
		}
	}
	if WithPolicy(nil, nil) != nil {
		t.Error("no file and no policy must stay no file")
	}
}

// FuzzWithPolicy: a file Check accepts with the policy keys becomes, with them and the
// defaults, a file that fits the guest's limit, has exactly the policy's values for
// those keys, and keeps every key of its own.
func FuzzWithPolicy(f *testing.F) {
	for _, s := range []string{`{}`, `{"debug":true}`, "{\n \"a\": {\"b\": \"}\"}\n}\n", `{"Registry-Mirrors":[]}`, `{"builder":{}}`} {
		f.Add([]byte(s))
	}
	keys := []PolicyKey{
		{Key: "registry-mirrors", Policy: "RegistryMirrors", Value: json.RawMessage(`["https://mirror.corp"]`)},
		{Key: "insecure-registries", Policy: "InsecureRegistries", Value: json.RawMessage(`["10.0.0.0/8"]`)},
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		opts := Options{GuestSubnet: testOpts.GuestSubnet, Policy: keys}
		if Check(b, opts) != nil {
			return
		}
		out := WithDefaults(WithPolicy(b, keys))
		if len(out) > MaxSize {
			t.Fatalf("%d bytes", len(out))
		}
		var in, got map[string]json.RawMessage
		if err := json.Unmarshal(b, &in); err != nil {
			t.Fatalf("Check accepted %q: %v", b, err)
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("output %q of %q: %v", out, b, err)
		}
		for k, v := range in {
			if fold(k) == fold("builder") {
				continue // WithDefaults may add its gc policy inside (FuzzWithDefaults checks it)
			}
			if string(got[k]) != string(v) {
				t.Fatalf("key %q changed: %s -> %s", k, v, got[k])
			}
		}
		for _, k := range keys {
			if string(got[k.Key]) != string(k.Value) {
				t.Fatalf("policy key %s = %s", k.Key, got[k.Key])
			}
		}
	})
}
