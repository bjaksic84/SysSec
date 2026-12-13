package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/bjaksic84/glas/internal/config"
)

// healthcheckTimeout stays inside the 2 s timeout of the image's Docker
// HEALTHCHECK (spec section 11).
const healthcheckTimeout = time.Second

// runHealthcheck calls /livez on the ops port and returns the exit code. It
// reads only GLAS_OPS_ADDR, so it never touches a secret and never fails
// because of an unrelated variable.
func runHealthcheck(stderr io.Writer, lookup config.LookupFunc) int {
	opsAddr, err := config.OpsAddr(lookup)
	if err != nil {
		fmt.Fprintf(stderr, "glas healthcheck: %v\n", err)
		return exitFail
	}
	u, err := livezURL(opsAddr)
	if err != nil {
		fmt.Fprintf(stderr, "glas healthcheck: %v\n", err)
		return exitFail
	}
	ctx, cancel := context.WithTimeout(context.Background(), healthcheckTimeout)
	defer cancel()
	if err := probe(ctx, u); err != nil {
		fmt.Fprintf(stderr, "glas healthcheck: %v\n", err)
		return exitFail
	}
	return exitOK
}

// livezURL turns the ops listen address into the URL to probe. A wildcard or
// empty host means the server listens everywhere, so the probe uses loopback.
func livezURL(opsAddr string) (string, error) {
	host, port, err := net.SplitHostPort(opsAddr)
	if err != nil {
		return "", fmt.Errorf("GLAS_OPS_ADDR: %w", err)
	}
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/livez", nil
}

// probeClient ignores proxy settings and doesn't follow redirects: only a
// direct 200 from /livez counts as healthy.
var probeClient = &http.Client{
	Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func probe(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := probeClient.Do(req)
	if err != nil {
		return err // a *url.Error, which already names the method and URL
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	return nil
}
