// Package metrics holds Glas's Prometheus collectors (spec section 8). Each
// process builds one Metrics with its own registry, served on the ops port.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bjaksic84/glas/internal/version"
)

// Metrics is the set of collectors for one glas process.
type Metrics struct {
	registry *prometheus.Registry

	// Draining is 1 from SIGTERM until the process exits.
	Draining prometheus.Gauge
	// HTTPRequests counts responses by route pattern, method and status code.
	HTTPRequests *prometheus.CounterVec
	// HTTPDuration observes request durations by route pattern and method.
	HTTPDuration *prometheus.HistogramVec
	// RateLimitRejections counts requests a rate limit refused, by scope,
	// such as login_email or login_ip.
	RateLimitRejections *prometheus.CounterVec
	// Votes counts ballots by result: ok (counted), duplicate
	// (already_voted), rejected (409 or 422).
	Votes *prometheus.CounterVec
}

// New registers every collector, plus the Go runtime and process collectors,
// in a fresh registry. glas_build_info is set from info.
func New(info version.Info) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		Draining: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "glas_draining",
			Help: "1 while the process drains after SIGTERM, otherwise 0.",
		}),
		HTTPRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "glas_http_requests_total",
			Help: "HTTP responses by route pattern, method and status code.",
		}, []string{"route", "method", "code"}),
		HTTPDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "glas_http_request_duration_seconds",
			Help:    "HTTP request duration by route pattern and method.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route", "method"}),
		RateLimitRejections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "glas_ratelimit_rejections_total",
			Help: "Requests refused by a rate limit, by scope.",
		}, []string{"scope"}),
		Votes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "glas_votes_total",
			Help: "Ballots by result: ok, duplicate or rejected.",
		}, []string{"result"}),
	}
	buildInfo := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "glas_build_info",
		Help: "Always 1; the labels describe the running build.",
	}, []string{"version", "commit", "accent"})
	buildInfo.WithLabelValues(info.Version, info.Commit, info.Accent).Set(1)

	m.registry.MustRegister(
		buildInfo, m.Draining, m.HTTPRequests, m.HTTPDuration, m.RateLimitRejections, m.Votes,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Handler serves the registry in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
