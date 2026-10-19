package metrics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerExposesCollectors(t *testing.T) {
	m := New()
	m.Checks.WithLabelValues("allow").Inc()
	m.HTTPErrors.WithLabelValues("public", "503").Inc()
	m.RedisErrors.WithLabelValues("check").Inc()
	m.CheckDuration.Observe(0.0007)

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Body)

	for _, want := range []string{
		`ratelimiter_checks_total{decision="allow"} 1`,
		`ratelimiter_http_errors_total{code="503",server="public"} 1`,
		`ratelimiter_redis_errors_total{op="check"} 1`,
		`ratelimiter_check_duration_seconds_bucket{le="0.001"} 1`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("/metrics output lacks %q", want)
		}
	}
}

func TestNewTwiceDoesNotPanic(t *testing.T) {
	New()
	New() // own registry per instance: no duplicate-registration panic
}
