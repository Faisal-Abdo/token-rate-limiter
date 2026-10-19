// Package metrics defines the Prometheus collectors and the /metrics handler (NFR-6).
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics owns its own registry instead of the global one, so each test can
// create a fresh set without "duplicate metrics collector" panics.
//
// There is deliberately no client-key label: keys are unbounded, and one time
// series per key would grow memory without limit.
type Metrics struct {
	registry *prometheus.Registry

	Checks        *prometheus.CounterVec // decision = allow | deny
	HTTPErrors    *prometheus.CounterVec // server = public | admin, code = 400 | 404 | 500 | 503
	RedisErrors   *prometheus.CounterVec // op = config_get | check | admin | ping
	CheckDuration prometheus.Histogram
}

func New() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		Checks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ratelimiter_checks_total",
			Help: "Rate limit decisions, by decision.",
		}, []string{"decision"}),
		HTTPErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ratelimiter_http_errors_total",
			Help: "HTTP error responses, by server and status code.",
		}, []string{"server", "code"}),
		RedisErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ratelimiter_redis_errors_total",
			Help: "Failed Redis operations, by operation.",
		}, []string{"op"}),
		CheckDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "ratelimiter_check_duration_seconds",
			Help: "Time to handle POST /v1/check.",
			// 0.25 ms to 100 ms: the NFR-3 budget is 10 ms at p99.
			Buckets: []float64{0.00025, 0.0005, 0.001, 0.002, 0.005, 0.01, 0.025, 0.05, 0.1},
		}),
	}
	m.registry.MustRegister(m.Checks, m.HTTPErrors, m.RedisErrors, m.CheckDuration)
	return m
}

// Handler serves the registry in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
