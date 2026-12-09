// Command healthcheck is the Docker HEALTHCHECK for images that ship without a
// shell, busybox, wget or curl (hardened after the 2026-12-09 incident).
//
// Usage: healthcheck [port] [path]        (defaults: 8000 /healthz)
//
// It only ever connects to 127.0.0.1, ignores proxy settings, does not follow
// redirects and discards the response body, so it cannot be abused as a
// download tool if the container is compromised.
package main

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func main() {
	port, path := 8000, "/healthz"
	if len(os.Args) > 1 {
		p, err := strconv.Atoi(os.Args[1])
		if err != nil || p < 1 || p > 65535 {
			os.Exit(2)
		}
		port = p
	}
	if len(os.Args) > 2 {
		path = os.Args[2]
		if !strings.HasPrefix(path, "/") {
			os.Exit(2)
		}
	}

	client := &http.Client{
		Timeout:   2500 * time.Millisecond,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(port) + path)
	if err != nil {
		os.Exit(1)
	}
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		os.Exit(0)
	}
	os.Exit(1)
}
