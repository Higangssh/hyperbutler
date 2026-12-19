package main

import (
	"fmt"
	"net/http"
	"time"
)

// authzSocket is where dockerd finds a plugin of that name.
const authzSocket = "/run/docker/plugins/" + authzName + ".sock"

// startAuthz serves dockerd's authorization plugin on the Unix socket sock. dockerd asks
// it before it handles any API request, whoever sent it: the host, or a container that
// has the Docker socket. failed is called if it stops serving. While a hyperbutlerd that
// died is being restarted, dockerd's requests wait, and fail after about 30 s.
func startAuthz(sock string, failed func(error)) error {
	ln, err := listenAuthz(sock)
	if err != nil {
		return fmt.Errorf("image load check: %w", err)
	}
	srv := &http.Server{Handler: authzHandler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { failed(fmt.Errorf("image load check: %w", srv.Serve(ln))) }()
	logf("image load check: dockerd refuses docker load and docker import")
	return nil
}
