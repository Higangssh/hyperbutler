//go:build windows

package policy

import (
	"fmt"
	"reflect"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// testKey writes a policy the way Group Policy does, under HKCU (writable without
// admin), and removes it afterwards.
func testKey(t *testing.T) string {
	t.Helper()
	base := fmt.Sprintf(`Software\hyperbutler-policy-test-%d`, registry.CURRENT_USER)
	base += `\` + t.Name()
	t.Cleanup(func() {
		deleteTree(registry.CURRENT_USER, `Software\hyperbutler-policy-test-`+fmt.Sprint(registry.CURRENT_USER))
	})
	return base
}

func deleteTree(root registry.Key, path string) {
	k, err := registry.OpenKey(root, path, registry.ENUMERATE_SUB_KEYS)
	if err == nil {
		subs, _ := k.ReadSubKeyNames(-1)
		_ = k.Close()
		for _, s := range subs {
			deleteTree(root, path+`\`+s)
		}
	}
	_ = registry.DeleteKey(root, path)
}

func create(t *testing.T, path string) registry.Key {
	t.Helper()
	k, _, err := registry.CreateKey(registry.CURRENT_USER, path, registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k.Close() })
	return k
}

func TestLoadFromRegistry(t *testing.T) {
	base := testKey(t)
	if p := load(registry.CURRENT_USER, base); p.Any() {
		t.Fatalf("a missing key is no policy: %+v", p)
	}
	k := create(t, base)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(k.SetDWordValue(NameBlockImageLoad, 1))
	must(k.SetStringValue(NameProxyHTTPS, "http://proxy.corp:3128"))
	// A list as the ADMX list element writes it, out of order to check the sort.
	must(k.SetDWordValue(NameRegistryAllowList, 1))
	must(k.SetDWordValue(NameInsecureRegistries, 1))
	l := create(t, base+`\`+NameRegistryAllowList)
	must(l.SetStringValue("2", "ghcr.io"))
	must(l.SetStringValue("1", "docker.io"))
	must(l.SetStringValue("10", "*.corp.example"))
	create(t, base+`\`+NameInsecureRegistries) // enabled, empty
	r := create(t, base+`\Recommended`)
	must(r.SetDWordValue(NameDisableUpdateCheck, 1))

	p := load(registry.CURRENT_USER, base)
	if len(p.Errors) != 0 {
		t.Fatalf("errors: %v", p.Errors)
	}
	if want := []string{"docker.io", "ghcr.io", "*.corp.example"}; !reflect.DeepEqual(p.Mandatory.RegistryAllowList.V, want) {
		t.Errorf("allow list %v, want %v", p.Mandatory.RegistryAllowList.V, want)
	}
	if !p.Mandatory.InsecureRegistries.Set || len(p.Mandatory.InsecureRegistries.V) != 0 {
		t.Errorf("empty list subkey: %+v", p.Mandatory.InsecureRegistries)
	}
	if !p.Mandatory.BlockImageLoad.V || p.Mandatory.ProxyHTTPS.V != "http://proxy.corp:3128" || !p.Recommended.DisableUpdateCheck.V {
		t.Errorf("values: %+v / %+v", p.Mandatory, p.Recommended)
	}

	// Wrong types are errors on that value only.
	must(k.SetStringValue(NameDisableSandbox, "1"))
	must(k.SetDWordValue(NameProxyHTTP, 1))
	must(l.SetStringValue("x", "a.example"))
	p = load(registry.CURRENT_USER, base)
	got := map[string]bool{}
	for _, e := range p.Blocking() {
		got[e.Name] = true
	}
	if !reflect.DeepEqual(got, map[string]bool{NameDisableSandbox: true, NameProxyHTTP: true, NameRegistryAllowList: true}) {
		t.Errorf("errors on %v; want DisableSandbox, ProxyHttp, RegistryAllowList: %v", got, p.Errors)
	}
	if !p.Mandatory.BlockImageLoad.V {
		t.Error("a good value next to a bad one must still be read")
	}
}

func TestLoadMachineDoesNotFail(t *testing.T) {
	// The real machine key: usually absent; never an error to read.
	p := Load()
	for _, e := range p.Errors {
		if e.Name == "(key)" {
			t.Errorf("reading HKLM policy: %v", e)
		}
	}
}
