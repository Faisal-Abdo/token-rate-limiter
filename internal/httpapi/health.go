package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/metrics"
)

// healthz answers 200 if Redis responds to PING within the timeout, else 503.
// The same handler serves both ports (NFR-6).
func healthz(ping PingFunc, m *metrics.Metrics) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := ping(r.Context()); err != nil {
			noteErr(r, err)
			if errors.Is(err, context.Canceled) {
				return
			}
			m.RedisErrors.WithLabelValues("ping").Inc()
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}
