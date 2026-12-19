package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/Higangssh/hyperbutler/internal/policy"
)

// authzName is the name hyperbutlerd has as dockerd's authorization plugin under the
// BlockImageLoad policy. dockerd looks a name up among the plugins of "docker plugin"
// first, so it must be one those cannot have: their names are image references, which
// have no upper-case letters.
const authzName = "HyperbutlerPolicy"

// maxAuthzBody bounds what dockerd sends for one request: a JSON body of up to 4 MiB,
// in base64, with the headers.
const maxAuthzBody = 8 << 20

// listenAuthz listens on sock, in place of an earlier hyperbutlerd that died.
func listenAuthz(sock string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		return nil, err
	}
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return net.Listen("unix", sock)
}

// authzRequest is the part of dockerd's question that decides the answer. RequestURI is
// the request line's, as dockerd's HTTP server got it.
type authzRequest struct {
	RequestMethod  string            `json:"RequestMethod"`
	RequestURI     string            `json:"RequestUri"`
	RequestHeaders map[string]string `json:"RequestHeaders"`
}

type authzResponse struct {
	Allow bool
	Msg   string `json:",omitempty"`
	Err   string `json:",omitempty"`
}

// authzHandler speaks dockerd's plugin protocol.
func authzHandler() http.Handler {
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/vnd.docker.plugins.v1.1+json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /Plugin.Activate", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string][]string{"Implements": {"authz"}})
	})
	mux.HandleFunc("POST /AuthZPlugin.AuthZReq", func(w http.ResponseWriter, r *http.Request) {
		var q authzRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthzBody)).Decode(&q); err != nil {
			reply(w, authzResponse{Msg: "hyperbutler could not read the request to check it against your organization's policy: " + err.Error()})
			return
		}
		if err := admitAPI(q.RequestMethod, q.RequestURI, q.RequestHeaders); err != nil {
			reply(w, authzResponse{Msg: err.Error()})
			return
		}
		reply(w, authzResponse{Allow: true})
	})
	// What dockerd answers is not limited. The answer comes with it, so it is read to its
	// end: the connection stays usable.
	mux.HandleFunc("POST /AuthZPlugin.AuthZRes", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		reply(w, authzResponse{Allow: true})
	})
	return mux
}

// admitAPI refuses the Docker API requests behind docker load and docker import. A
// request it cannot follow is refused.
//
// dockerd asks after it has routed the request, so only requests with a route come here.
// The path is compared by its end, whatever version prefix it has: no other POST route
// ends in these two.
func admitAPI(method, uri string, headers map[string]string) error {
	if method != http.MethodPost {
		return nil
	}
	refuse := func(what string) error {
		return fmt.Errorf(`%s is turned off by your organization's policy (%s under HKLM\%s)`, what, policy.NameBlockImageLoad, policy.KeyPath)
	}
	u, err := url.ParseRequestURI(uri) // as net/http's server does
	if err != nil {
		return refuse("a request hyperbutler cannot read")
	}
	switch p := path.Clean("/" + u.Path); {
	case strings.HasSuffix(p, "/images/load"):
		return refuse("docker load")
	case strings.HasSuffix(p, "/images/create"):
		// dockerd pulls if the form has a fromImage and imports otherwise. A form in the
		// body goes before the query. No client sends one, and dockerd does not show it
		// to a plugin. (It shows the last of several Content-Type headers but reads the
		// first, so a client made for it can hide a form and import from a URL. That
		// gives no more than "FROM scratch" with "ADD rootfs.tar /" does. ADR 0013 and
		// docs/policy.md say so.)
		for k, v := range headers {
			if !strings.EqualFold(k, "Content-Type") {
				continue
			}
			if t, _, err := mime.ParseMediaType(v); err != nil && v != "" || t == "application/x-www-form-urlencoded" {
				return refuse("an image pull or import with a form in its body")
			}
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || q.Get("fromImage") == "" {
			return refuse("docker import")
		}
	}
	return nil
}
