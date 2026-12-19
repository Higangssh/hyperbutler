package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const form = "application/x-www-form-urlencoded"

func TestAdmitAPI(t *testing.T) {
	for _, tt := range []struct {
		method, uri, ctype string
		ok                 bool
	}{
		{"POST", "/v1.56/images/load?quiet=1", "application/x-tar", false},
		{"POST", "/images/load", "", false},
		{"POST", "/v1.56/images/lo%61d", "", false},
		{"POST", "/v1.56//images/./load", "", false},
		{"POST", "http://docker/v1.56/images/load", "", false},
		{"POST", "/v9.9.9/images/load", "", false},
		{"POST", "/v1.56/images/create?fromSrc=-&repo=x", "", false},
		{"POST", "/images/create?fromSrc=http%3A%2F%2Fx%2Fy.tar", "", false},
		{"POST", "/images/create", "", false},
		{"POST", "/images/create?fromImage=&fromSrc=-", "", false},
		{"POST", "/images/create?fromImage=&fromImage=alpine", "", false}, // dockerd takes the first
		{"POST", "/images/create?fromimage=alpine", "", false},
		{"POST", "/images/create?fromImage=alpine;x", "", false}, // dockerd refuses it too
		{"POST", "/images/create?fromImage=alpine", form, false}, // the body's fromImage= wins
		{"POST", "/images/create?fromImage=alpine", "Application/X-WWW-Form-Urlencoded; charset=x", false},
		{"POST", "/images/create?fromImage=alpine", ";", false},
		{"POST", "::", "", false},
		{"POST", "", "", false},

		{"POST", "/v1.56/images/create?fromImage=alpine&tag=3.20", "", true},
		{"POST", "/v1.56/images/create?fromImage=alpine&fromSrc=-", "", true}, // a pull
		{"POST", "/v1.56/images/create?fromImage=alpine", "text/plain", true},
		{"POST", "/v1.56/images/create?fromImage=alpine", "application/json", true},
		{"POST", "/v1.56/images/load/push", "", true}, // an image named load
		{"POST", "/v1.56/images/prune", "", true},
		{"POST", "/v1.56/containers/create?name=load", "application/json", true},
		{"POST", "/v1.56/build?remote=x", "application/x-tar", true},
		{"POST", "/session", "", true},
		{"GET", "/v1.56/images/json", "", true},
		{"GET", "/v1.56/images/load/json", "", true},
	} {
		h := map[string]string{}
		if tt.ctype != "" {
			h["Content-Type"] = tt.ctype
		}
		if err := admitAPI(tt.method, tt.uri, h); (err == nil) != tt.ok {
			t.Errorf("%s %s (%s): %v, want ok=%v", tt.method, tt.uri, tt.ctype, err, tt.ok)
		}
	}
}

// The protocol, as dockerd's plugin client speaks it.
func TestAuthzHandler(t *testing.T) {
	h := authzHandler()
	call := func(p, body string) (code int, out string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, p, strings.NewReader(body)))
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	if code, out := call("/Plugin.Activate", ""); code != 200 || out != `{"Implements":["authz"]}` {
		t.Errorf("activate: %d %s", code, out)
	}
	if code, out := call("/AuthZPlugin.AuthZReq", `{"RequestMethod":"GET","RequestUri":"/_ping","RequestBody":"AAAA"}`); code != 200 || out != `{"Allow":true}` {
		t.Errorf("ping: %d %s", code, out)
	}
	code, out := call("/AuthZPlugin.AuthZReq", `{"RequestMethod":"POST","RequestUri":"/v1.56/images/load"}`)
	if code != 200 || !strings.Contains(out, `"Allow":false`) || !strings.Contains(out, "docker load is turned off by your organization's policy (BlockImageLoad") {
		t.Errorf("load: %d %s", code, out)
	}
	// What cannot be read is refused: dockerd sends an empty body when it retries a call.
	for _, body := range []string{"", "{", "[]", `{"RequestMethod":1}`, `{"RequestBody":"` + strings.Repeat("A", maxAuthzBody) + `"}`} {
		if _, out := call("/AuthZPlugin.AuthZReq", body); !strings.Contains(out, `"Allow":false`) {
			t.Errorf("a body of %d bytes: %s", len(body), out)
		}
	}
	if code, out := call("/AuthZPlugin.AuthZRes", ""); code != 200 || out != `{"Allow":true}` {
		t.Errorf("response: %d %s", code, out)
	}
}

// A socket left by a hyperbutlerd that was killed is taken over.
func TestListenAuthz(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "plugins", "x.sock")
	for range 2 {
		ln, err := listenAuthz(sock)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()
		if _, err := os.Lstat(sock); err != nil {
			t.Fatalf("the test needs a stale socket: %v", err)
		}
	}
}

// Not a name "docker plugin create" accepts (distribution/reference): nothing the user
// installs can take its place.
func TestAuthzName(t *testing.T) {
	if regexp.MustCompile(`^[a-z0-9._/:@-]+$`).MatchString(authzName) {
		t.Errorf("%s is a valid image reference", authzName)
	}
}

// FuzzAdmitAPI compares admitAPI with dockerd's route and handler for what an HTTP
// server makes of the request: nothing that loads or imports is let through.
func FuzzAdmitAPI(f *testing.F) {
	for _, s := range [][3]string{
		{"/v1.56/images/load", "", ""},
		{"/v1.56/images/lo%61d?x", "", ""},
		{"http://a/images/create?fromSrc=-", "text/plain", ""},
		{"/images/create?fromImage=alpine", form, "fromImage=&fromSrc=http://x"},
		{"/images/create?fromImage=alpine&tag=1", "application/json", ""},
		{"/images/create?fromImage=a%zz", "", ""},
	} {
		f.Add(s[0], s[1], s[2])
	}
	load := regexp.MustCompile(`^(?:/v[0-9.]+)?/images/load$`)
	create := regexp.MustCompile(`^(?:/v[0-9.]+)?/images/create$`)
	f.Fuzz(func(t *testing.T, uri, ctype, body string) {
		if admitAPI("POST", uri, map[string]string{"Content-Type": ctype}) != nil {
			return
		}
		u, err := url.ParseRequestURI(uri)
		if err != nil {
			t.Fatalf("%q let through, which no server parses", uri)
		}
		if load.MatchString(u.Path) {
			t.Fatalf("load %q let through", uri)
		}
		if !create.MatchString(u.Path) {
			return
		}
		r := &http.Request{Method: http.MethodPost, URL: u, Header: http.Header{"Content-Type": {ctype}}, Body: io.NopCloser(bytes.NewBufferString(body))}
		// httputils.ParseForm: an error ends the request, except one about the media type.
		if err := r.ParseForm(); err != nil && !strings.HasPrefix(err.Error(), "mime:") {
			return
		}
		if r.Form.Get("fromImage") == "" {
			t.Fatalf("import %q (%q, %q) let through", uri, ctype, body)
		}
	})
}
