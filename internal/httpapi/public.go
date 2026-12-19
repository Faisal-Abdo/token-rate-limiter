package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/metrics"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/stats"
)

type checkRequest struct {
	Key string `json:"key"`
}

type checkResponse struct {
	Decision     string `json:"decision"`
	Key          string `json:"key"`
	Limit        int64  `json:"limit"`
	Remaining    int64  `json:"remaining"`
	ResetSeconds int64  `json:"reset_seconds"`
}

type publicAPI struct {
	checker *ratelimit.Checker
	m       *metrics.Metrics
	rec     *stats.Recorder // nil = dashboard stats off
}

// PublicOption customises NewPublicHandler.
type PublicOption func(*publicAPI)

// WithRecorder counts every ALLOW/DENY decision for the dashboard.
func WithRecorder(r *stats.Recorder) PublicOption {
	return func(api *publicAPI) { api.rec = r }
}

// NewPublicHandler serves POST /v1/check and GET /healthz. Every other path,
// including /admin/..., gets the ServeMux default 404 (AC-3.4).
func NewPublicHandler(c *ratelimit.Checker, ping PingFunc, m *metrics.Metrics, log *slog.Logger, opts ...PublicOption) http.Handler {
	api := &publicAPI{checker: c, m: m}
	for _, o := range opts {
		o(api)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/check", api.check)
	mux.HandleFunc("GET /healthz", healthz(ping, m))
	return withMiddleware("public", log, m, mux)
}

func (api *publicAPI) check(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	defer func() { api.m.CheckDuration.Observe(time.Since(start).Seconds()) }()

	var req checkRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	// Validate here so a bad key never reaches Redis (AC-1.5).
	if err := ratelimit.ValidateKey(req.Key); err != nil {
		writeError(w, r, err)
		return
	}
	noteKey(r, req.Key)

	res, err := api.checker.Check(r.Context(), req.Key)
	if err != nil {
		if writeError(w, r, err) == http.StatusServiceUnavailable {
			api.m.RedisErrors.WithLabelValues(opOf(err)).Inc()
		}
		return
	}

	h := w.Header()
	setRateLimitHeaders(h, res)
	h.Set("Cache-Control", "no-store")
	status, decision, label := http.StatusOK, "ALLOW", "allow"
	if !res.Allowed {
		status, decision, label = http.StatusTooManyRequests, "DENY", "deny"
	}
	api.m.Checks.WithLabelValues(label).Inc()
	api.rec.Record(req.Key, res.Allowed) // in-memory only; see package stats
	writeJSON(w, status, checkResponse{
		Decision:     decision,
		Key:          req.Key,
		Limit:        res.Limit,
		Remaining:    res.Remaining,
		ResetSeconds: res.ResetSeconds,
	})
}

// opOf names the failed store operation for the redis_errors_total label.
func opOf(err error) string {
	var oe *ratelimit.OpError
	if errors.As(err, &oe) {
		return oe.Op
	}
	return "check"
}
