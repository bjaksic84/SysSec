package main

import (
	"runtime"
	"slices"
	"strings"
	"testing"
)

// appMetrics is every glas_ metric family the app exposes on port 8081
// (spec section 8, less what D-150 and D-151 removed).
var appMetrics = []string{
	"glas_build_info",
	"glas_http_requests_total",
	"glas_http_request_duration_seconds",
	"glas_votes_total",
	"glas_ratelimit_rejections_total",
	"glas_draining",
}

// families returns the metric families a /metrics page declares.
func families(page string) []string {
	var out []string
	for line := range strings.Lines(page) {
		if f := strings.Fields(line); len(f) == 4 && f[0] == "#" && f[1] == "TYPE" {
			out = append(out, f[2])
		}
	}
	return out
}

// Plan S5c, check 2 (spec section 8, "Every section 8 metric is exposed"),
// without Postgres or Valkey: right after start, serve's /metrics (after one
// request, for the HTTP families) shows every family, and the vote series
// exist at 0.
func TestEveryMetricIsExposed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM")
	}
	t.Parallel()
	serve := startServe(t, 0)
	_ = status(t, serve.app+"/")
	page := body(t, serve.ops+"/metrics")
	got := families(page)
	for _, name := range appMetrics {
		if !slices.Contains(got, name) {
			t.Errorf("serve's /metrics has no %s", name)
		}
	}
	if line := `glas_votes_total{result="ok"} 0`; !strings.Contains(page, line+"\n") {
		t.Errorf("/metrics lacks %q", line)
	}
}
