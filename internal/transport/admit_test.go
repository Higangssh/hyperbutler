package transport

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestFilterAdmits(t *testing.T) {
	var asked []string
	admit := func(req *http.Request) error {
		asked = append(asked, req.Method+" "+req.URL.Path+"?"+req.URL.RawQuery)
		if req.URL.Query().Get("fromImage") == "evil.example/x" {
			return errors.New("pulls from evil.example are not allowed by policy")
		}
		return nil
	}
	ok := "POST /v1.47/images/create?fromImage=alpine HTTP/1.1\r\nHost: docker\r\nContent-Length: 2\r\n\r\n{}" +
		"GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n"
	in := ok + "POST /v1.47/images/create?fromImage=evil.example/x HTTP/1.1\r\nHost: docker\r\nContent-Length: 4\r\n\r\nbody" +
		"GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n"
	var out bytes.Buffer
	f := newReqFilter(strings.NewReader(in), &out, nil)
	f.admit = admit
	err := f.run()
	var rej *rejection
	if !errors.As(err, &rej) {
		t.Fatalf("run: %v, want a rejection", err)
	}
	if rej.status != http.StatusForbidden || rej.plain {
		t.Errorf("rejection %+v", rej)
	}
	// Admitted requests went on unchanged; nothing of the refused one, or after it, did.
	mustEqual(t, out.String(), ok)
	if len(asked) != 3 {
		t.Errorf("asked %q", asked)
	}
	_, body, _ := strings.Cut(string(rej.response()), "\r\n\r\n")
	if m := dockerMessage(t, []byte(body)); m != "hyperbutler: pulls from evil.example are not allowed by policy" {
		t.Errorf("message %q", m)
	}
}
