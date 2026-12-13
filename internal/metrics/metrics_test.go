package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bjaksic84/glas/internal/version"
)

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status %d", rec.Code)
	}
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestMetricsExposition(t *testing.T) {
	t.Parallel()
	m := New(version.Info{Version: "1.2.3", Commit: "abc123", Accent: "#2563eb"})
	m.HTTPRequests.WithLabelValues("/version", "GET", "200").Inc()
	m.HTTPDuration.WithLabelValues("/version", "GET").Observe(0.01)
	m.Draining.Set(1)

	out := scrape(t, m)
	for _, want := range []string{
		`glas_build_info{accent="#2563eb",commit="abc123",version="1.2.3"} 1`,
		`glas_draining 1`,
		`glas_http_requests_total{code="200",method="GET",route="/version"} 1`,
		`glas_http_request_duration_seconds_count{method="GET",route="/version"} 1`,
	} {
		if !hasLine(out, want) {
			t.Errorf("/metrics has no line %q", want)
		}
	}
	if !strings.Contains(out, "\ngo_goroutines ") {
		t.Error("/metrics has no Go runtime metrics")
	}
}

func TestEachProcessHasItsOwnRegistry(t *testing.T) {
	t.Parallel()
	// Two New calls in one process must not collide, as they would on the
	// global default registry.
	a, b := New(version.Info{}), New(version.Info{})
	a.Draining.Set(1)
	if !hasLine(scrape(t, a), "glas_draining 1") || !hasLine(scrape(t, b), "glas_draining 0") {
		t.Error("metrics leak between registries")
	}
}

// hasLine reports whether the exposition has this exact sample line; a
// substring match would also hit the HELP text.
func hasLine(exposition, line string) bool {
	for _, l := range strings.Split(exposition, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

// Spec section 8: glas_ratelimit_rejections_total, by scope.
func TestRateLimitRejections(t *testing.T) {
	t.Parallel()
	m := New(version.Info{Version: "1.2.3", Commit: "abc123", Accent: "#2563eb"})
	m.RateLimitRejections.WithLabelValues("login_email").Inc()
	if !hasLine(scrape(t, m), `glas_ratelimit_rejections_total{scope="login_email"} 1`) {
		t.Error("/metrics has no glas_ratelimit_rejections_total line for login_email")
	}
}

// Spec section 8: glas_votes_total, by result: ok, duplicate, rejected.
func TestVotes(t *testing.T) {
	t.Parallel()
	m := New(version.Info{})
	m.Votes.WithLabelValues("duplicate").Inc()
	if !hasLine(scrape(t, m), `glas_votes_total{result="duplicate"} 1`) {
		t.Error("/metrics has no glas_votes_total line for duplicate")
	}
}
