package engine

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/policy"
)

// FuzzPolicyAdmit feeds the proxy's policy check request paths and queries: it never
// panics, and a pull it lets through names an allowed registry.
func FuzzPolicyAdmit(f *testing.F) {
	for _, s := range [][2]string{
		{"/v1.47/images/create", "fromImage=evil.example/x&tag=1"},
		{"/images/create", "fromImage=docker.io/library/alpine"},
		{"/v1.47/images/evil.example%2Fx/push", ""},
		{"/plugins/pull", "remote=evil.example/p"},
		{"/images/load", ""},
		{"/images/create", "fromSrc=-"},
		{"/images/create", "fromImage=evil.example/x&fromSrc=-"},
		{"/images/create", "repo=x"},
	} {
		f.Add(s[0], s[1])
	}
	p := &policy.Policy{Mandatory: policy.Values{
		RegistryAllowList: policy.List{Set: true, V: []string{"docker.io", "*.corp.example"}},
		BlockImageLoad:    policy.Bool{Set: true, V: true},
	}}
	admit := PolicyAdmit(p)
	f.Fuzz(func(t *testing.T, path, query string) {
		u := &url.URL{Path: path, RawQuery: query}
		req := &http.Request{Method: http.MethodPost, URL: u}
		err := admit(req)
		if err == nil && pullPath.MatchString(path) {
			// dockerd pulls for any fromImage and imports otherwise (postImagesCreate).
			ref := u.Query().Get("fromImage")
			if ref == "" {
				t.Fatalf("import %q admitted under BlockImageLoad", query)
			}
			if !p.AllowsRegistry(policy.RefDomain(ref)) {
				t.Fatalf("pull of %q (registry %q) admitted", ref, policy.RefDomain(ref))
			}
		}
	})
}
